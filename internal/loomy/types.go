// Package loomy implements the iFlytek Loomy (讯飞星火订阅服务) upstream natively
// inside the gateway. The protocol is a self-contained port of the WorkBuddy
// "Loomy 模型助手" skill: signed account-service login (SMS / password), session
// import (session string or the Loomy desktop client's auth-session.json),
// the OpenAI-compatible model gateway and the points ledger. It has no runtime
// dependency on the WorkBuddy app or its skill scripts.
package loomy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/logx"
)

const (
	// Kind is the provider kind in gateway.json.
	Kind = "loomy"

	// Region is the pool region label used by the credits result.
	Region = "loomy"

	DefaultAccountBase = "https://account.xfinfr.com"
	DefaultModelBase   = "https://loomyad.xunfei.cn/api/v1"

	// 客户端自带的账号服务签名常量（来自官方 Loomy 客户端 .env.prod，公开常量）
	DefaultAKID     = "2thryby66wxi53sk"
	DefaultAKSecret = "zsak6eadrbawz683wf5r3m2snrwj868r"
	AppID           = "GM3LOOMY"
	// LoomyVersion 是客户端版本号；上游只检查该头存在
	LoomyVersion = "0.9.39"
	// SessionExpire 是登录时申请的会话有效期（14 天，无续期接口）
	SessionExpire = 14 * 24 * 3600
	// ClientUA 是账号服务信封里的客户端标识
	ClientUA = "Loomy|Desktop|Electron|macOS"
)

// Endpoints 允许测试指向 httptest 服务。
type Endpoints struct {
	AccountBase string
	ModelBase   string
	PointsURLs  []string
}

// DefaultEndpoints 返回生产环境端点。
func DefaultEndpoints() Endpoints {
	return Endpoints{
		AccountBase: DefaultAccountBase,
		ModelBase:   DefaultModelBase,
		PointsURLs: []string{
			DefaultModelBase + "/points/records",
			"https://loomyad.xunfei.cn/api/v2/points/records",
		},
	}
}

// Account 是一个 Loomy 登录会话。
type Account struct {
	ID            string `json:"id"`
	Label         string `json:"label,omitempty"`
	Phone         string `json:"phone,omitempty"`
	UserID        string `json:"userId,omitempty"`
	Session       string `json:"session"`
	Source        string `json:"source,omitempty"`
	ObtainedAt    int64  `json:"obtainedAt,omitempty"`
	ExpireAt      int64  `json:"expireAt,omitempty"`
	Status        string `json:"status,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	CooldownUntil int64  `json:"cooldownUntil,omitempty"`
	UpdatedAt     int64  `json:"updatedAt,omitempty"`
	LastUsedAt    int64  `json:"lastUsedAt,omitempty"`
}

// AccountView 是管理页看到的不带 session 的账号视图。
type AccountView struct {
	ID            string `json:"id"`
	Label         string `json:"label,omitempty"`
	Phone         string `json:"phone,omitempty"`
	UserID        string `json:"userId,omitempty"`
	Source        string `json:"source,omitempty"`
	ExpiresAt     int64  `json:"expiresAt,omitempty"`
	Status        string `json:"status,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	CooldownUntil int64  `json:"cooldownUntil,omitempty"`
	UpdatedAt     int64  `json:"updatedAt,omitempty"`
	LastUsedAt    int64  `json:"lastUsedAt,omitempty"`
}

// viewOf 把账号转成脱敏视图。
func viewOf(a Account) AccountView {
	return AccountView{
		ID: a.ID, Label: a.Label, Phone: a.Phone, UserID: a.UserID, Source: a.Source,
		ExpiresAt: a.ExpireAt, Status: a.Status, LastError: a.LastError,
		CooldownUntil: a.CooldownUntil, UpdatedAt: a.UpdatedAt, LastUsedAt: a.LastUsedAt,
	}
}

// Store 是 loomy.json 的持久化结构。
type Store struct {
	Version  int       `json:"version"`
	Accounts []Account `json:"accounts"`
}

// ModelInfo 是上游 /models 返回的一个模型。
type ModelInfo struct {
	ID                     string         `json:"id"`
	Name                   string         `json:"name,omitempty"`
	Type                   string         `json:"type,omitempty"`
	ContextLength          int64          `json:"contextLength,omitempty"`
	MaxOutputTokens        int64          `json:"maxOutputTokens,omitempty"`
	Capabilities           map[string]any `json:"capabilities,omitempty"`
	InputModalities        []string       `json:"inputModalities,omitempty"`
	OutputModalities       []string       `json:"outputModalities,omitempty"`
	ReasoningEfforts       []string       `json:"reasoningEfforts,omitempty"`
	DefaultReasoningEffort string         `json:"defaultReasoningEffort,omitempty"`
}

// PointsInfo 是积分台账摘要。
type PointsInfo struct {
	Balance          *float64 `json:"balance,omitempty"`          // 永久积分
	DailyBalance     *float64 `json:"dailyBalance,omitempty"`     // 每日赠送剩余
	AvailableBalance *float64 `json:"availableBalance,omitempty"` // 可用合计
}

// CreditAccount 是某个 Loomy 账号的积分视图。
type CreditAccount struct {
	ID      string   `json:"id"`
	Label   string   `json:"label,omitempty"`
	Phone   string   `json:"phone,omitempty"`
	Region  string   `json:"region"`
	Credits *float64 `json:"credits,omitempty"`
	Balance *float64 `json:"balance,omitempty"`
	Daily   *float64 `json:"dailyBalance,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// CreditsResult 是 /p/loomy/v1/credits 与管理页使用的汇总结果。
type CreditsResult struct {
	Region    string          `json:"region"`
	Accounts  []CreditAccount `json:"accounts"`
	Total     *float64        `json:"total,omitempty"`
	Unlimited bool            `json:"unlimited,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// ImportResult 汇报一次本机会话导入的结果。
type ImportResult struct {
	Files    []string      `json:"files"`
	Imported int           `json:"imported"`
	Skipped  int           `json:"skipped"`
	Errors   []string      `json:"errors,omitempty"`
	Accounts []AccountView `json:"accounts"`
}

// Error 区分鉴权失效与普通错误。
type Error struct {
	Message     string
	Code        string
	Status      int
	AuthExpired bool
}

// Error 实现 error 接口。
func (e *Error) Error() string { return e.Message }

// IsAuthExpired 判断错误是否为会话失效。
func IsAuthExpired(err error) bool {
	if le, ok := err.(*Error); ok {
		return le.AuthExpired
	}
	return false
}

// isStatus 判断错误是否带某个 HTTP 状态码。
func isStatus(err error, codes ...int) bool {
	le, ok := err.(*Error)
	if !ok {
		return false
	}
	for _, c := range codes {
		if le.Status == c {
			return true
		}
	}
	return false
}

// IsKind 判断 provider kind 是否为 Loomy。
func IsKind(kind string) bool { return kind == Kind }

type smsPending struct {
	Phone  string
	MsgID  string
	SentAt time.Time
}

type modelsCacheEntry struct {
	At     time.Time
	Models []ModelInfo
}

type pointsCacheEntry struct {
	At     time.Time
	Points PointsInfo
}

// Manager 管理 Loomy 账号池、登录会话与上游请求。
type Manager struct {
	mu    sync.RWMutex
	path  string
	store Store
	log   *logx.Logger

	client *http.Client
	ep     Endpoints

	rr int

	smsMu sync.Mutex
	sms   map[string]smsPending

	modelsMu    sync.Mutex
	modelsCache map[string]modelsCacheEntry

	pointsMu    sync.Mutex
	pointsCache map[string]pointsCacheEntry
}

// NewManager 加载状态文件；文件不存在时以空账号池启动。
func NewManager(stateFile string, log *logx.Logger) *Manager {
	m := &Manager{
		path:        stateFile,
		log:         log,
		ep:          DefaultEndpoints(),
		sms:         map[string]smsPending{},
		modelsCache: map[string]modelsCacheEntry{},
		pointsCache: map[string]pointsCacheEntry{},
	}
	tr := &http.Transport{
		Proxy:                 nil, // 默认直连；管理页开启代理后由 SetProxy 覆盖
		ResponseHeaderTimeout: 5 * time.Minute,
		MaxIdleConns:          30,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
	}
	m.client = &http.Client{Transport: tr}
	m.load()
	return m
}

// SetEndpoints 覆盖默认端点（测试用）。
func (m *Manager) SetEndpoints(ep Endpoints) {
	m.ep = ep
}

// SetProxy 为 Loomy 账号/模型/积分请求设置代理路由。
func (m *Manager) SetProxy(fn func(*http.Request) (*url.URL, error)) {
	if t, ok := m.client.Transport.(*http.Transport); ok {
		t.Proxy = fn
	}
}

// logInfo 写信息日志。
func (m *Manager) logInfo(msg string, kv map[string]any) {
	if m.log != nil {
		m.log.Info(msg, kv)
	}
}

// logWarn 写告警日志。
func (m *Manager) logWarn(msg string, kv map[string]any) {
	if m.log != nil {
		m.log.Warn(msg, kv)
	}
}

// load 从磁盘读取账号池。
func (m *Manager) load() {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := os.ReadFile(m.path)
	if err != nil {
		if !os.IsNotExist(err) {
			m.logWarn("loomy_state_read_failed", map[string]any{"error": logx.Redact(err.Error(), 300)})
		}
		m.store.Version = 1
		return
	}
	var st Store
	if err := json.Unmarshal(raw, &st); err != nil {
		m.logWarn("loomy_state_parse_failed", map[string]any{"error": logx.Redact(err.Error(), 300)})
		m.store.Version = 1
		return
	}
	if st.Version == 0 {
		st.Version = 1
	}
	m.store = st
}

// saveLocked 原子写回账号池文件。
func (m *Manager) saveLocked() error {
	if m.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m.store, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.Remove(m.path)
		if err2 := os.Rename(tmp, m.path); err2 != nil {
			return err
		}
	}
	return nil
}

// RandomHex 返回 n 字节随机数的 2n 位十六进制串。
func RandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// randomUUID 生成带连字符的随机 UUID 形字符串。
func randomUUID() string {
	h := RandomHex(16)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// accountID 按 userid / phone / session 哈希派生稳定账号 ID。
func accountID(userID, phone, session string) string {
	if userID != "" {
		return "user:" + userID
	}
	if phone != "" {
		return "phone:" + phone
	}
	sum := sha256.Sum256([]byte(session))
	return "session:" + hex.EncodeToString(sum[:8])
}

// Mask 打码敏感字符串，仅展示首尾少量字符。
func Mask(value string) string {
	if len(value) <= 12 {
		if value == "" {
			return ""
		}
		return value[:4] + "***"
	}
	return value[:8] + "***" + value[len(value)-4:]
}

// Upsert 新增或替换一个账号并标记为可用。
func (m *Manager) Upsert(acc Account) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	acc.UpdatedAt = now
	acc.Status = "ok"
	acc.LastError = ""
	acc.CooldownUntil = 0
	for i := range m.store.Accounts {
		if m.store.Accounts[i].ID == acc.ID {
			if acc.LastUsedAt == 0 {
				acc.LastUsedAt = m.store.Accounts[i].LastUsedAt
			}
			m.store.Accounts[i] = acc
			m.clearCacheLocked()
			return false, m.saveLocked()
		}
	}
	m.store.Accounts = append(m.store.Accounts, acc)
	m.clearCacheLocked()
	return true, m.saveLocked()
}

// clearCacheLocked 清空模型与积分缓存（调用方需持有 m.mu）。
func (m *Manager) clearCacheLocked() {
	m.modelsMu.Lock()
	m.modelsCache = map[string]modelsCacheEntry{}
	m.modelsMu.Unlock()
	m.pointsMu.Lock()
	m.pointsCache = map[string]pointsCacheEntry{}
	m.pointsMu.Unlock()
}

// Remove 删除一个账号。
func (m *Manager) Remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.store.Accounts[:0]
	for _, a := range m.store.Accounts {
		if a.ID != id {
			out = append(out, a)
		}
	}
	m.store.Accounts = out
	m.clearCacheLocked()
	return m.saveLocked()
}

// Reset 清除账号的失效/冷却状态，让它重新参与轮换。
func (m *Manager) Reset(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.store.Accounts {
		if m.store.Accounts[i].ID == id {
			m.store.Accounts[i].Status = "ok"
			m.store.Accounts[i].LastError = ""
			m.store.Accounts[i].CooldownUntil = 0
			m.store.Accounts[i].UpdatedAt = time.Now().UnixMilli()
			return m.saveLocked()
		}
	}
	return fmt.Errorf("账号不存在")
}

// Find 按 ID 查找账号。
func (m *Manager) Find(id string) (Account, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.store.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// Accounts 返回全部账号副本。
func (m *Manager) Accounts() []Account {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Account, 0, len(m.store.Accounts))
	out = append(out, m.store.Accounts...)
	return out
}

// Count 返回账号数量。
func (m *Manager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.store.Accounts)
}

// Pick 轮询选出一个可用账号；跳过 invalid 与冷却中的 exhausted。
func (m *Manager) Pick(exclude map[string]bool) *Account {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	idx := make([]int, 0, len(m.store.Accounts))
	for i, a := range m.store.Accounts {
		if exclude != nil && exclude[a.ID] {
			continue
		}
		if a.Status == "invalid" {
			continue
		}
		if a.Status == "exhausted" && (a.CooldownUntil == 0 || a.CooldownUntil > now) {
			continue
		}
		idx = append(idx, i)
	}
	if len(idx) == 0 {
		return nil
	}
	start := m.rr % len(idx)
	pick := idx[start]
	m.rr = (start + 1) % len(idx)
	m.store.Accounts[pick].LastUsedAt = now
	a := m.store.Accounts[pick]
	return &a
}

// Report 记录账号级结果；cooldownMS 仅对 exhausted 生效。
func (m *Manager) Report(id, status, message string, cooldownMS int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.store.Accounts {
		if m.store.Accounts[i].ID != id {
			continue
		}
		if status != "" {
			m.store.Accounts[i].Status = status
		}
		m.store.Accounts[i].LastError = message
		m.store.Accounts[i].UpdatedAt = time.Now().UnixMilli()
		if cooldownMS > 0 {
			m.store.Accounts[i].CooldownUntil = time.Now().Add(time.Duration(cooldownMS) * time.Millisecond).UnixMilli()
		} else if status != "" {
			m.store.Accounts[i].CooldownUntil = 0
		}
		_ = m.saveLocked()
		return
	}
}

// Snapshot 返回按标签排序的脱敏账号列表。
func (m *Manager) Snapshot() []AccountView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountView, 0, len(m.store.Accounts))
	for _, a := range m.store.Accounts {
		out = append(out, viewOf(a))
	}
	sort.Slice(out, func(i, j int) bool {
		li, lj := out[i].Label, out[j].Label
		if li == lj {
			return out[i].ID < out[j].ID
		}
		return li < lj
	})
	return out
}

// nowUnix 返回当前 Unix 秒时间戳。
func nowUnix() int64 { return time.Now().Unix() }
