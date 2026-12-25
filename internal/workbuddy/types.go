// Package workbuddy implements the WorkBuddy (CodeBuddy) upstream used by the
// gateway. It is deliberately independent from the generic provider key pool:
// WorkBuddy uses an access/refresh token pair instead of a static API key, and
// it needs request shaping that no other provider does.
package workbuddy

import (
	"context"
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
	// KindCN and KindGlobal are the provider `kind` values in gateway.json.
	KindCN     = "workbuddy"
	KindGlobal = "workbuddy-global"

	RegionCN     = "cn"
	RegionGlobal = "global"

	// ClientVersion is the CodeBuddy CLI version reported in the identity
	// headers. Bump it together with the User-Agent when upstream drifts.
	ClientVersion = "2.177.1"
	UserAgent     = "CLI/" + ClientVersion + " CodeBuddy/" + ClientVersion

	// GlobalChatClientVersion is the WorkBuddy AI desktop app version in the
	// international chat User-Agent. The UA gate keys on the shape, not the
	// number, so this is a fallback rather than a currency claim.
	GlobalChatClientVersion = "5.7.6"
	// GlobalChatIdeName is the desktop product the international channel
	// attributes the request to.
	GlobalChatIdeName = "WorkBuddy"
	// GlobalChatUserAgent is the desktop form the international UA gate
	// accepts; the CN CLI form is refused with 11128.
	GlobalChatUserAgent = "WorkBuddy/" + GlobalChatClientVersion + " " + GlobalChatIdeName + " AI/" + GlobalChatClientVersion
	// GlobalDomain is the X-Domain fallback for international accounts.
	GlobalDomain = "www.workbuddy.ai"
)

// Account is one WorkBuddy login session. Tokens never leave the gateway.
type Account struct {
	ID               string `json:"id"`
	Label            string `json:"label,omitempty"`
	Region           string `json:"region"`
	Domain           string `json:"domain,omitempty"`
	UserID           string `json:"userId,omitempty"`
	EnterpriseID     string `json:"enterpriseId,omitempty"`
	Uin              string `json:"uin,omitempty"`
	Email            string `json:"email,omitempty"`
	Type             string `json:"type,omitempty"`
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresAt        int64  `json:"expiresAt,omitempty"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt,omitempty"`
	// Status is ok, invalid (needs re-login) or exhausted (credits/cooldown).
	Status        string `json:"status,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	CooldownUntil int64  `json:"cooldownUntil,omitempty"`
	UpdatedAt     int64  `json:"updatedAt,omitempty"`
	LastUsedAt    int64  `json:"lastUsedAt,omitempty"`
}

func (a Account) clone() Account { return a }

func (a Account) expired(now time.Time, margin time.Duration) bool {
	if a.AccessToken == "" {
		return true
	}
	if a.ExpiresAt <= 0 {
		return false
	}
	return a.ExpiresAt <= now.Add(margin).UnixMilli()
}

// AccountView is the token-free shape exposed by the admin API.
type AccountView struct {
	ID               string `json:"id"`
	Label            string `json:"label,omitempty"`
	Region           string `json:"region"`
	Domain           string `json:"domain,omitempty"`
	UserID           string `json:"userId,omitempty"`
	Uin              string `json:"uin,omitempty"`
	Type             string `json:"type,omitempty"`
	ExpiresAt        int64  `json:"expiresAt,omitempty"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt,omitempty"`
	Status           string `json:"status,omitempty"`
	LastError        string `json:"lastError,omitempty"`
	CooldownUntil    int64  `json:"cooldownUntil,omitempty"`
	UpdatedAt        int64  `json:"updatedAt,omitempty"`
	LastUsedAt       int64  `json:"lastUsedAt,omitempty"`
}

func viewOf(a Account) AccountView {
	return AccountView{
		ID: a.ID, Label: a.Label, Region: a.Region, Domain: a.Domain,
		UserID: a.UserID, Uin: a.Uin, Type: a.Type,
		ExpiresAt: a.ExpiresAt, RefreshExpiresAt: a.RefreshExpiresAt,
		Status: a.Status, LastError: a.LastError, CooldownUntil: a.CooldownUntil,
		UpdatedAt: a.UpdatedAt, LastUsedAt: a.LastUsedAt,
	}
}

type Store struct {
	Version  int       `json:"version"`
	Accounts []Account `json:"accounts"`
	// Current 记录每个区（cn/global）当前粘滞使用的账号ID：
	// 优先消耗该账号，直到它报错或不可用才切换到其他积分最高的账号。
	Current map[string]string `json:"current,omitempty"`
}

// Endpoints is overridable so tests can point at an httptest server. The
// defaults are the production gateways observed working on 2026-11-03.
type Endpoints struct {
	CNPluginBase               string
	CNChatBase                 string
	GlobalPluginBase           string
	GlobalChatBase             string
	GlobalCodeBuddyPluginBase  string
	GlobalCodeBuddyChatBase    string
	PlatformCN                 string
	PlatformGlobal             string
	CNBillingBase              string
	GlobalBillingBase          string
	GlobalCodeBuddyBillingBase string
}

func DefaultEndpoints() Endpoints {
	return Endpoints{
		CNPluginBase:               "https://copilot.tencent.com/v2/plugin",
		CNChatBase:                 "https://copilot.tencent.com",
		GlobalPluginBase:           "https://www.workbuddy.ai/v2/plugin",
		GlobalChatBase:             "https://www.workbuddy.ai",
		GlobalCodeBuddyPluginBase:  "https://www.codebuddy.ai/v2/plugin",
		GlobalCodeBuddyChatBase:    "https://www.codebuddy.ai",
		PlatformCN:                 "CLI",
		PlatformGlobal:             "workbuddy",
		CNBillingBase:              "https://www.codebuddy.cn",
		GlobalBillingBase:          "https://www.workbuddy.ai",
		GlobalCodeBuddyBillingBase: "https://www.codebuddy.ai",
	}
}

type loginSession struct {
	State     string
	Region    string
	AuthURL   string
	Base      string
	Platform  string
	CreatedAt time.Time
}

type refreshCall struct {
	done    chan struct{}
	account Account
	err     error
}

// Manager owns the credential store and the account pool.
type Manager struct {
	mu    sync.RWMutex
	path  string
	store Store
	log   *logx.Logger

	client *http.Client
	ep     Endpoints

	pending map[string]*loginSession

	refreshMu sync.Mutex
	refresh   map[string]*refreshCall

	creditsCache map[string]creditsCacheEntry
	// refreshing 防止并发同时刷新同一区积分（按积分选号用）。
	refreshing map[string]bool
}

type creditsCacheEntry struct {
	at     time.Time
	result CreditsResult
}

// NewManager loads the state file. A missing or corrupt file starts empty; the
// gateway must not fail to boot because WorkBuddy is not configured yet.
func NewManager(stateFile string, log *logx.Logger) *Manager {
	m := &Manager{
		path:         stateFile,
		log:          log,
		ep:           DefaultEndpoints(),
		pending:      map[string]*loginSession{},
		refresh:      map[string]*refreshCall{},
		creditsCache: map[string]creditsCacheEntry{},
		refreshing:   map[string]bool{},
	}
	m.client = &http.Client{Transport: &http.Transport{
		Proxy:                 nil, // WorkBuddy CN/global must go direct; the gateway service has HTTPS_PROXY set.
		ResponseHeaderTimeout: 5 * time.Minute,
		MaxIdleConns:          60,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
	}}
	m.load()
	return m
}

func (m *Manager) SetEndpoints(ep Endpoints) { m.ep = ep }

// SetProxy routes WorkBuddy auth/credits requests through fn. The caller decides
// per host: global regions may use the gateway proxy, CN stays direct.
func (m *Manager) SetProxy(fn func(*http.Request) (*url.URL, error)) {
	if t, ok := m.client.Transport.(*http.Transport); ok {
		t.Proxy = fn
	}
}

func (m *Manager) logInfo(msg string, kv map[string]any) {
	if m.log != nil {
		m.log.Info(msg, kv)
	}
}

func (m *Manager) logWarn(msg string, kv map[string]any) {
	if m.log != nil {
		m.log.Warn(msg, kv)
	}
}

func (m *Manager) load() {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := os.ReadFile(m.path)
	if err != nil {
		if !os.IsNotExist(err) {
			m.logWarn("workbuddy_state_read_failed", map[string]any{"error": logx.Redact(err.Error(), 300)})
		}
		m.store.Version = 1
		return
	}
	var st Store
	if err := json.Unmarshal(raw, &st); err != nil {
		m.logWarn("workbuddy_state_parse_failed", map[string]any{"error": logx.Redact(err.Error(), 300)})
		m.store.Version = 1
		return
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Current == nil {
		st.Current = map[string]string{}
	}
	m.store = st
}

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
		// Windows can refuse a rename over an existing file; retry after removing.
		_ = os.Remove(m.path)
		if err2 := os.Rename(tmp, m.path); err2 != nil {
			return err
		}
	}
	return nil
}

// ClassifyDomain maps a credential domain to a region.
func ClassifyDomain(domain string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "workbuddy.ai" || strings.HasSuffix(d, ".workbuddy.ai") ||
		d == "codebuddy.ai" || strings.HasSuffix(d, ".codebuddy.ai") {
		return RegionGlobal
	}
	return RegionCN
}

func RegionForKind(kind string) string {
	if kind == KindGlobal {
		return RegionGlobal
	}
	return RegionCN
}

func IsKind(kind string) bool { return kind == KindCN || kind == KindGlobal }

func isCodeBuddyDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	return d == "codebuddy.ai" || strings.HasSuffix(d, ".codebuddy.ai")
}

func (m *Manager) pluginBase(region, domain string) string {
	if region == RegionGlobal {
		if isCodeBuddyDomain(domain) {
			return m.ep.GlobalCodeBuddyPluginBase
		}
		return m.ep.GlobalPluginBase
	}
	return m.ep.CNPluginBase
}

func (m *Manager) chatBase(region, domain string) string {
	if region == RegionGlobal {
		if isCodeBuddyDomain(domain) {
			return m.ep.GlobalCodeBuddyChatBase
		}
		return m.ep.GlobalChatBase
	}
	return m.ep.CNChatBase
}

func (m *Manager) loginPlatform(region string) string {
	if region == RegionGlobal {
		return m.ep.PlatformGlobal
	}
	return m.ep.PlatformCN
}

func defaultDomain(region string) string {
	if region == RegionGlobal {
		return "workbuddy.ai"
	}
	return "www.codebuddy.cn"
}

func accountID(userID, email, refreshToken string) string {
	if userID != "" {
		return "user:" + userID
	}
	if email != "" {
		return "email:" + email
	}
	sum := sha256.Sum256([]byte(refreshToken))
	return "token:" + hex.EncodeToString(sum[:8])
}

// stableID derives a stable UUID-shaped device id for one account and purpose
// (machine/session), mirroring the official desktop client's headers so the
// upstream sees one consistent device per account.
func stableID(uid, purpose string) string {
	sum := sha256.Sum256([]byte("wb2a:" + purpose + ":" + uid))
	h := hex.EncodeToString(sum[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// randomHex returns n random bytes as 2n lowercase hex characters, the shape
// of the international gateway's request-tracking id family.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// randomUUID returns a hyphenated UUID-shaped random id (X-Conversation-ID).
func randomUUID() string {
	h := randomHex(16)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Upsert inserts or replaces an account by ID and marks it healthy.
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
			wasHealthy := m.store.Accounts[i].Status == "ok"
			m.creditsCache = map[string]creditsCacheEntry{}
			if acc.LastUsedAt == 0 {
				acc.LastUsedAt = m.store.Accounts[i].LastUsedAt
			}
			m.store.Accounts[i] = acc
			// 重新登录/导入把之前失效的账号恢复为 ok 时，让下一次选号重新按积分排序。
			if !wasHealthy && m.store.Current != nil {
				delete(m.store.Current, acc.Region)
			}
			return false, m.saveLocked()
		}
	}
	m.store.Accounts = append(m.store.Accounts, acc)
	m.creditsCache = map[string]creditsCacheEntry{}
	if m.store.Current != nil {
		delete(m.store.Current, acc.Region)
	}
	return true, m.saveLocked()
}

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
	if m.store.Current != nil {
		for region, cid := range m.store.Current {
			if cid == id {
				delete(m.store.Current, region)
			}
		}
	}
	m.creditsCache = map[string]creditsCacheEntry{}
	return m.saveLocked()
}

// Reset clears invalid/exhausted state so an account becomes a candidate again.
func (m *Manager) Reset(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.store.Accounts {
		if m.store.Accounts[i].ID == id {
			m.creditsCache = map[string]creditsCacheEntry{}
			m.store.Accounts[i].Status = "ok"
			m.store.Accounts[i].LastError = ""
			m.store.Accounts[i].CooldownUntil = 0
			m.store.Accounts[i].UpdatedAt = time.Now().UnixMilli()
			// 手动重置后让下一次选号重新按积分排序（可能回到该账号）。
			if m.store.Current != nil {
				delete(m.store.Current, m.store.Accounts[i].Region)
			}
			return m.saveLocked()
		}
	}
	return fmt.Errorf("账号不存在")
}

func (m *Manager) Find(id string) (Account, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.store.Accounts {
		if a.ID == id {
			return a.clone(), true
		}
	}
	return Account{}, false
}

func (m *Manager) Count(region string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, a := range m.store.Accounts {
		if a.Region == region {
			n++
		}
	}
	return n
}

// Accounts returns copies of every account in one region.
func (m *Manager) Accounts(region string) []Account {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Account, 0, len(m.store.Accounts))
	for _, a := range m.store.Accounts {
		if a.Region == region {
			out = append(out, a.clone())
		}
	}
	return out
}

// Pick 返回本次优先消耗的账号：粘滞沿用当前账号，当前账号不可用
// （invalid/积分耗尽冷却中）或已被本次请求排除时，按积分从高到低重选。
// 返回值为副本，调用方不要依赖后续修改可见。
func (m *Manager) Pick(region string, exclude map[string]bool) *Account {
	if acc := m.pickCurrent(region, exclude); acc != nil {
		return acc
	}
	m.ensureCredits(region)
	return m.pickRanked(region, exclude)
}

// pickCurrent 返回当前粘滞账号（若仍在可用状态且未被排除）；命中时更新 LastUsedAt。
func (m *Manager) pickCurrent(region string, exclude map[string]bool) *Account {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := ""
	if m.store.Current != nil {
		id = m.store.Current[region]
	}
	if id == "" {
		return nil
	}
	if exclude != nil && exclude[id] {
		return nil
	}
	now := time.Now().UnixMilli()
	for i := range m.store.Accounts {
		a := &m.store.Accounts[i]
		if a.ID != id || a.Region != region {
			continue
		}
		if a.Status == "invalid" {
			return nil
		}
		if a.Status == "exhausted" && (a.CooldownUntil == 0 || a.CooldownUntil > now) {
			return nil
		}
		a.LastUsedAt = now
		cp := a.clone()
		return &cp
	}
	return nil
}

// pickRanked 在可用账号里按最新积分缓存从高到低选一个并设为当前账号。
// unlimited（企业无限额度）优先；积分未知的排在有值之后，同档按原顺序。
func (m *Manager) pickRanked(region string, exclude map[string]bool) *Account {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	idx := make([]int, 0, len(m.store.Accounts))
	for i, a := range m.store.Accounts {
		if a.Region != region {
			continue
		}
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
	credits := m.creditMapLocked(region)
	sort.SliceStable(idx, func(i, j int) bool {
		return creditRankAbove(credits[m.store.Accounts[idx[i]].ID], credits[m.store.Accounts[idx[j]].ID])
	})
	pick := idx[0]
	m.store.Accounts[pick].LastUsedAt = now
	if m.store.Current == nil {
		m.store.Current = map[string]string{}
	}
	m.store.Current[region] = m.store.Accounts[pick].ID
	_ = m.saveLocked()
	a := m.store.Accounts[pick].clone()
	return &a
}

// creditRank 是账号积分排序键：unlimited 视为最高，未知排最后。
type creditRank struct {
	unlimited bool
	known     bool
	value     float64
}

// creditRankAbove 判断 a 是否应排在 b 前面（积分更高）。
func creditRankAbove(a, b creditRank) bool {
	if a.unlimited != b.unlimited {
		return a.unlimited
	}
	if a.known != b.known {
		return a.known
	}
	if a.known && a.value != b.value {
		return a.value > b.value
	}
	return false
}

// creditMapLocked 把某区的积分缓存转成 账号ID→排序键。
func (m *Manager) creditMapLocked(region string) map[string]creditRank {
	out := make(map[string]creditRank)
	entry, ok := m.creditsCache[region]
	if !ok {
		return out
	}
	for _, ca := range entry.result.Accounts {
		if ca.Unlimited {
			out[ca.ID] = creditRank{unlimited: true, known: true}
			continue
		}
		if ca.Credits != nil {
			out[ca.ID] = creditRank{known: true, value: *ca.Credits}
		}
	}
	return out
}

// ensureCredits 在积分缓存缺失或过期（60s）时刷新一次，用于按积分选号；
// 并发去重，刷新失败保留旧缓存（按上次已知积分排序）。
func (m *Manager) ensureCredits(region string) {
	m.mu.Lock()
	if entry, ok := m.creditsCache[region]; ok && time.Since(entry.at) < 60*time.Second {
		m.mu.Unlock()
		return
	}
	if m.refreshing[region] {
		m.mu.Unlock()
		return
	}
	m.refreshing[region] = true
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, _ = m.FetchCredits(ctx, region)
	cancel()
	m.mu.Lock()
	delete(m.refreshing, region)
	m.mu.Unlock()
}

// WarmCredits 启动时预热两个区的积分缓存，让首次选号就能按积分排序（尽力而为）。
func (m *Manager) WarmCredits(ctx context.Context) {
	for _, region := range []string{RegionCN, RegionGlobal} {
		if ctx.Err() != nil {
			return
		}
		if m.Count(region) == 0 {
			continue
		}
		_, _ = m.FetchCredits(ctx, region)
	}
}

// MarkFailed 在账号请求报错后把它撤出“当前账号”，并立即切换到其余账号中
// 积分最高的一个（没有可用账号时清空），后续请求继续粘滞在新账号上。
func (m *Manager) MarkFailed(region, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store.Current == nil || m.store.Current[region] != id {
		return
	}
	delete(m.store.Current, region)
	now := time.Now().UnixMilli()
	idx := make([]int, 0, len(m.store.Accounts))
	for i, a := range m.store.Accounts {
		if a.Region != region || a.ID == id {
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
	if len(idx) > 0 {
		credits := m.creditMapLocked(region)
		sort.SliceStable(idx, func(i, j int) bool {
			return creditRankAbove(credits[m.store.Accounts[idx[i]].ID], credits[m.store.Accounts[idx[j]].ID])
		})
		pick := idx[0]
		m.store.Current[region] = m.store.Accounts[pick].ID
	}
	_ = m.saveLocked()
}

// Report records an account-level outcome. CooldownMS applies to exhausted
// accounts (credits/rate reset) and is ignored for other statuses.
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
		}
		if status == "invalid" || status == "exhausted" {
			if m.store.Current != nil && m.store.Current[m.store.Accounts[i].Region] == id {
				delete(m.store.Current, m.store.Accounts[i].Region)
			}
		}
		_ = m.saveLocked()
		return
	}
}

// Snapshot returns every account without tokens, sorted by region then label.
func (m *Manager) Snapshot() []AccountView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountView, 0, len(m.store.Accounts))
	for _, a := range m.store.Accounts {
		out = append(out, viewOf(a))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		return out[i].Label < out[j].Label
	})
	return out
}

type PendingView struct {
	State     string `json:"state"`
	Region    string `json:"region"`
	AuthURL   string `json:"authUrl,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

func (m *Manager) Pending() []PendingView {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	out := make([]PendingView, 0, len(m.pending))
	for state, p := range m.pending {
		if now.Sub(p.CreatedAt) > 15*time.Minute {
			delete(m.pending, state)
			continue
		}
		out = append(out, PendingView{State: state, Region: p.Region, AuthURL: p.AuthURL, CreatedAt: p.CreatedAt.UnixMilli()})
	}
	return out
}
