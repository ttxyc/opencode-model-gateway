package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/config"
	"github.com/ttxyc/opencode-model-gateway/internal/logx"
	"github.com/ttxyc/opencode-model-gateway/internal/loomy"
	"github.com/ttxyc/opencode-model-gateway/internal/modelscope"
	"github.com/ttxyc/opencode-model-gateway/internal/proxy"
	"github.com/ttxyc/opencode-model-gateway/internal/router"
	"github.com/ttxyc/opencode-model-gateway/internal/workbuddy"
)

//go:embed web/admin.html web/tools.html
var webFS embed.FS

type UpdateStatus struct {
	Current   string `json:"current"`
	Latest    string `json:"latest,omitempty"`
	Available bool   `json:"available"`
	URL       string `json:"url,omitempty"`
	Notes     string `json:"notes,omitempty"`
	Error     string `json:"error,omitempty"`
}

// UpdateProgress is the live phase of an update. It is polled by the admin
// page so a slow download or a service restart does not look like a hang.
type UpdateProgress struct {
	Running         bool       `json:"running"`
	Phase           string     `json:"phase"`
	Version         string     `json:"version,omitempty"`
	TotalBytes      int64      `json:"totalBytes,omitempty"`
	DownloadedBytes int64      `json:"downloadedBytes,omitempty"`
	Percent         float64    `json:"percent,omitempty"`
	Message         string     `json:"message,omitempty"`
	Error           string     `json:"error,omitempty"`
	StartedAt       *time.Time `json:"startedAt,omitempty"`
	UpdatedAt       *time.Time `json:"updatedAt,omitempty"`
}

type UpdateManager interface {
	Check(ctx context.Context) (UpdateStatus, error)
	ForceCheck(ctx context.Context) (UpdateStatus, error)
	Apply(ctx context.Context) (UpdateStatus, error)
	Enabled() bool
	Cached() UpdateStatus
	Progress() UpdateProgress
}

type Options struct {
	Version       string
	StartedAt     time.Time
	Update        UpdateManager
	ApplyUpdate   func(path string) error
	DisableWatch  bool
	AdminToken    string
	ClientToken   string
	MaxConcurrent int
}

type Server struct {
	cfg       *config.Config
	router    *router.Router
	log       *logx.Logger
	version   string
	started   time.Time
	update    UpdateManager
	apply     func(path string) error
	adminTok  string
	clientTok string

	active    atomic.Int64
	requests  atomic.Int64
	chatReqs  atomic.Int64
	errors    atomic.Int64
	retries   atomic.Int64
	startedAt string

	client    *http.Client
	transport *http.Transport
	proxy     *proxy.Manager

	wb    *workbuddy.Manager
	loomy *loomy.Manager
	ms    *modelscope.Manager

	modelsMu       sync.RWMutex
	catalogWriteMu sync.Mutex
	mdMu           sync.Mutex
	mdIndex        map[string][]mdHit
	mdAt           time.Time
	mdErr          string
}

func New(cfg *config.Config, r *router.Router, log *logx.Logger, opts Options) *Server {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: time.Duration(cfg.Limits.HeadersTimeoutMS) * time.Millisecond,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    false,
	}
	client := &http.Client{Transport: transport}
	pm := proxy.New(filepath.Dir(cfg.Paths.State), transport, log)
	r.SetProxyResolver(pm)
	max := opts.MaxConcurrent
	if max <= 0 {
		max = cfg.Limits.MaxConcurrent
	}
	s := &Server{
		cfg: cfg, router: r, log: log, version: opts.Version, started: opts.StartedAt,
		update: opts.Update, apply: opts.ApplyUpdate,
		adminTok: opts.AdminToken, clientTok: opts.ClientToken,
		client: client, transport: transport, proxy: pm,
	}
	// WorkBuddy keeps its own credential store. CN traffic stays direct; the
	// global region may opt into the same per-provider proxy as other platforms.
	stateFile := filepath.Join(filepath.Dir(cfg.Paths.State), "workbuddy.json")
	s.wb = workbuddy.NewManager(stateFile, log)
	s.wb.SetProxy(s.workBuddyProxyFunc())
	s.loomy = loomy.NewManager(filepath.Join(filepath.Dir(cfg.Paths.State), "loomy.json"), log)
	s.loomy.SetProxy(s.loomyProxyFunc())
	s.ms = modelscope.NewManager(filepath.Dir(cfg.Paths.State), cfg.Paths.Logs)
	s.setupModelScopeLogin()
	if s.adminTok == "" {
		s.adminTok = cfg.AdminToken
	}
	if s.clientTok == "" {
		s.clientTok = cfg.ClientToken
	}
	s.startedAt = s.started.UTC().Format(time.RFC3339)
	s.loadCatalog()
	_ = max
	return s
}

func (s *Server) providerClient(provider string) *http.Client {
	if s.proxy == nil {
		return s.client
	}
	return &http.Client{Transport: s.proxy.RoundTripper(provider)}
}

func (s *Server) workBuddyProxyFunc() func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if s.proxy == nil || !s.proxy.Enabled(workbuddy.KindGlobal) {
			return nil, nil
		}
		host := strings.ToLower(req.URL.Hostname())
		if host == "workbuddy.ai" || strings.HasSuffix(host, ".workbuddy.ai") ||
			host == "codebuddy.ai" || strings.HasSuffix(host, ".codebuddy.ai") {
			return s.proxy.URLObject(), nil
		}
		return nil, nil
	}
}

// loomyProxyFunc 让 Loomy 请求按 provider 代理开关走（默认直连）。
func (s *Server) loomyProxyFunc() func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if s.proxy == nil || !s.proxy.Enabled(loomy.Kind) {
			return nil, nil
		}
		return s.proxy.URLObject(), nil
	}
}

func (s *Server) proxyURL() string {
	if s.proxy == nil {
		return ""
	}
	return s.proxy.URL()
}

func (s *Server) proxyEnabled(provider string) bool {
	return s.proxy != nil && s.proxy.Enabled(provider)
}

func rid() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) ModelScopeManager() *modelscope.Manager { return s.ms }

// WarmWorkBuddy 后台预热 WorkBuddy 两区账号积分缓存，供“按积分最高”选号直接排序。
func (s *Server) WarmWorkBuddy(ctx context.Context) {
	if s.wb == nil {
		return
	}
	go s.wb.WarmCredits(ctx)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := rid()
	w.Header().Set("x-gateway-request-id", requestID)
	start := time.Now()
	status := 0
	defer func() {
		if v := recover(); v != nil {
			s.errors.Add(1)
			s.log.Crash("panic", map[string]any{"requestId": requestID, "value": fmt.Sprint(v), "stack": string(debug.Stack())})
			if status == 0 {
				writeError(w, http.StatusInternalServerError, "网关内部错误", "gateway_error", "panic", requestID)
			}
		}
		s.log.Info("http_done", map[string]any{
			"requestId": requestID, "method": r.Method, "path": r.URL.Path,
			"status": status, "ms": time.Since(start).Milliseconds(),
		})
	}()
	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	if path == "/healthz" || path == "/health" {
		status = http.StatusOK
		writeJSON(w, status, map[string]any{
			"ok": true, "ready": true, "version": s.version,
			"uptimeSec": int64(time.Since(s.started).Seconds()), "pid": os.Getpid(),
			"active": s.active.Load(), "modelscopeAllExhausted": s.msExhausted(),
		})
		return
	}
	if path == "/admin" || path == "/admin/" {
		status = http.StatusOK
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		b, _ := webFS.ReadFile("web/admin.html")
		_, _ = w.Write(b)
		return
	}
	if path == "/admin/tools" || path == "/admin/tools/" {
		status = http.StatusOK
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.Header().Set("cache-control", "no-store")
		b, _ := webFS.ReadFile("web/tools.html")
		_, _ = w.Write(b)
		return
	}
	if path == "/status" {
		status = s.handleStatus(w, r, requestID)
		return
	}
	if strings.HasPrefix(path, "/admin/api/") {
		status = s.handleAdmin(w, r, requestID, path)
		return
	}
	if strings.HasPrefix(path, "/p/") {
		status = s.handleProvider(w, r, requestID, path)
		return
	}
	if path == "/v1" || strings.HasPrefix(path, "/v1/") {
		status = s.handleUnified(w, r, requestID, path)
		return
	}
	status = http.StatusNotFound
	writeError(w, status, "未知路径: "+path, "invalid_request_error", "not_found", requestID)
}

func (s *Server) msExhausted() bool {
	for _, p := range s.router.Status() {
		if p.ID == router.KindModelScope {
			return p.AllExhausted
		}
	}
	return false
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, requestID string) int {
	if !s.clientAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "网关令牌无效", "invalid_request_error", "invalid_api_key", requestID)
		return http.StatusUnauthorized
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "version": s.version, "startedAt": s.startedAt,
		"uptimeSec": int64(time.Since(s.started).Seconds()), "pid": os.Getpid(),
		"counters": map[string]any{
			"requests": s.requests.Load(), "chatRequests": s.chatReqs.Load(),
			"upstreamErrors": s.errors.Load(), "retries": s.retries.Load(), "active": s.active.Load(),
		},
		"providers": s.router.Status(),
	})
	return http.StatusOK
}

func (s *Server) handleProvider(w http.ResponseWriter, r *http.Request, requestID, path string) int {
	rest := strings.TrimPrefix(path, "/p/")
	slash := strings.Index(rest, "/v1")
	if slash <= 0 {
		writeError(w, http.StatusNotFound, "路径必须为 /p/<provider>/v1/...", "invalid_request_error", "not_found", requestID)
		return http.StatusNotFound
	}
	providerID, _ := url.PathUnescape(rest[:slash])
	if _, ok := s.cfg.Providers[providerID]; !ok {
		writeError(w, http.StatusNotFound, "未知 provider: "+providerID, "invalid_request_error", "provider_not_found", requestID)
		return http.StatusNotFound
	}
	sub := rest[slash+3:]
	if sub == "" {
		sub = "/"
	}
	if !s.providerAuthorized(r, providerID) {
		writeError(w, http.StatusUnauthorized, "网关令牌无效", "invalid_request_error", "invalid_api_key", requestID)
		return http.StatusUnauthorized
	}
	if r.Method == http.MethodGet && sub == "/credits" {
		provider := s.cfg.Providers[providerID]
		if provider != nil && loomy.IsKind(provider.Kind) {
			return s.handleLoomyCredits(w, r, requestID, providerID)
		}
		if provider == nil || !workbuddy.IsKind(provider.Kind) {
			writeError(w, http.StatusNotFound, "该 provider 不支持 credits", "invalid_request_error", "not_found", requestID)
			return http.StatusNotFound
		}
		return s.handleWorkBuddyCredits(w, r, requestID, providerID)
	}
	if r.Method == http.MethodGet && sub == "/models" {
		return s.writeModels(w, providerID, false)
	}
	if r.Method == http.MethodPost && sub == "/chat/completions" {
		return s.handleChat(w, r, requestID, providerID, sub, true)
	}
	writeError(w, http.StatusNotFound, "不支持的接口: "+r.Method+" "+path, "invalid_request_error", "not_found", requestID)
	return http.StatusNotFound
}

func (s *Server) handleUnified(w http.ResponseWriter, r *http.Request, requestID, path string) int {
	if !s.clientAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "网关令牌无效", "invalid_request_error", "invalid_api_key", requestID)
		return http.StatusUnauthorized
	}
	sub := strings.TrimPrefix(path, "/v1")
	if sub == "" {
		sub = "/"
	}
	if r.Method == http.MethodGet && sub == "/models" {
		return s.writeModels(w, "", true)
	}
	if r.Method == http.MethodPost && sub == "/chat/completions" {
		return s.handleChat(w, r, requestID, "", sub, false)
	}
	writeError(w, http.StatusNotFound, "不支持的接口: "+r.Method+" "+path, "invalid_request_error", "not_found", requestID)
	return http.StatusNotFound
}

func (s *Server) writeModels(w http.ResponseWriter, provider string, unified bool) int {
	data := make([]map[string]any, 0)
	if unified {
		for _, p := range s.snapshotProviders() {
			for _, m := range p.Models {
				data = append(data, modelJSON(p.ID+"/"+m, p.ID, p.Meta[m], ""))
			}
		}
		type alias struct{ name, target string }
		aliases := make([]alias, 0, len(s.cfg.Aliases))
		for name, target := range s.cfg.Aliases {
			aliases = append(aliases, alias{name: name, target: target})
		}
		sort.Slice(aliases, func(i, j int) bool { return aliases[i].name < aliases[j].name })
		for _, a := range aliases {
			pid, model := a.target, ""
			if i := strings.Index(a.target, "/"); i > 0 {
				pid, model = a.target[:i], a.target[i+1:]
			}
			var meta *config.ModelMeta
			if p, ok := s.snapshotProvider(pid); ok {
				meta = p.Meta[model]
			}
			data = append(data, modelJSON(a.name, pid, meta, a.target))
		}
	} else {
		p, ok := s.snapshotProvider(provider)
		if !ok {
			writeError(w, http.StatusNotFound, "未知 provider: "+provider, "invalid_request_error", "provider_not_found", "")
			return http.StatusNotFound
		}
		for _, m := range p.Models {
			data = append(data, modelJSON(m, provider, p.Meta[m], ""))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	return http.StatusOK
}

func (s *Server) clientAuthorized(r *http.Request) bool {
	tok := extractToken(r)
	return constantEqual(tok, s.clientTok)
}

func (s *Server) providerAuthorized(r *http.Request, provider string) bool {
	tok := extractToken(r)
	if constantEqual(tok, s.clientTok) {
		return true
	}
	for _, k := range s.router.Keys(provider) {
		if constantEqual(tok, k) {
			return true
		}
	}
	return false
}

func (s *Server) adminAuthorized(r *http.Request) bool {
	// Local admin no longer requires a token: the desktop shortcut opens
	// http://127.0.0.1:8788/admin directly. Keep remote access token-gated
	// (currently denied) so opening the admin port to the LAN cannot expose keys.
	return isLoopback(r.RemoteAddr)
}

func extractToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	for _, name := range []string{"x-api-key", "api-key", "x-gateway-token"} {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func constantEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request, requestID, providerID, sub string, providerPath bool) int {
	if s.active.Load() >= int64(s.cfg.Limits.MaxConcurrent) {
		writeError(w, http.StatusTooManyRequests, "网关并发已满", "rate_limit_error", "gateway_busy", requestID)
		return http.StatusTooManyRequests
	}
	s.active.Add(1)
	defer s.active.Add(-1)
	s.chatReqs.Add(1)
	start := time.Now()

	body, err := readBody(r.Body, s.cfg.Limits.MaxBodyBytes)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, err.Error(), "invalid_request_error", "body_too_large", requestID)
		return http.StatusRequestEntityTooLarge
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "请求体为空", "invalid_request_error", "invalid_json", requestID)
		return http.StatusBadRequest
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON", "invalid_request_error", "invalid_json", requestID)
		return http.StatusBadRequest
	}
	var model string
	_ = json.Unmarshal(payload["model"], &model)
	pid, upstreamModel, err := s.cfg.ResolveModel(providerID, model, !providerPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_model", requestID)
		return http.StatusBadRequest
	}
	if _, ok := s.cfg.Providers[pid]; !ok {
		writeError(w, http.StatusBadRequest, "provider 未接入: "+pid, "invalid_request_error", "provider_not_routed", requestID)
		return http.StatusBadRequest
	}
	payload["model"], _ = json.Marshal(upstreamModel)
	body, _ = json.Marshal(payload)
	provider := s.cfg.Providers[pid]
	if loomy.IsKind(provider.Kind) {
		return s.handleLoomyChat(w, r, requestID, pid, provider, upstreamModel, body, r.URL.RawQuery)
	}
	if workbuddy.IsKind(provider.Kind) {
		return s.handleWorkBuddyChat(w, r, requestID, pid, provider, upstreamModel, body, r.URL.RawQuery)
	}
	upstreamURL := provider.BaseURL + sub + r.URL.RawQuery
	if r.URL.RawQuery != "" {
		upstreamURL = provider.BaseURL + sub + "?" + r.URL.RawQuery
	}
	tried := map[string]bool{}
	var lastStatus int
	var lastBody string
	attempts := 0
	retries := 0
	flakyRetries := 0
	const maxFlakyRetries = 3
	for attempts <= s.cfg.Limits.MaxRetries {
		key, err := s.router.Pick(r.Context(), pid, tried)
		if err != nil {
			if attempts == 0 || s.msExhaustedProvider(pid) {
				writeError(w, http.StatusServiceUnavailable, "provider 没有可用 key: "+err.Error(), "insufficient_quota", "all_keys_exhausted", requestID)
				return http.StatusServiceUnavailable
			}
			break
		}
		tried[key] = true
		attempts++
		ctx := r.Context()
		var cancel context.CancelFunc
		if s.cfg.Limits.TotalTimeoutMS > 0 {
			ctx, cancel = context.WithTimeout(ctx, time.Duration(s.cfg.Limits.TotalTimeoutMS)*time.Millisecond)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(body))
		if err != nil {
			if cancel != nil {
				cancel()
			}
			writeError(w, http.StatusInternalServerError, err.Error(), "gateway_error", "request_build_failed", requestID)
			return http.StatusInternalServerError
		}
		copyRequestHeaders(req, r)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.providerClient(pid).Do(req)
		if err != nil {
			if cancel != nil {
				cancel()
			}
			if r.Context().Err() != nil {
				s.log.Warn("client_aborted", map[string]any{"requestId": requestID, "provider": pid})
				return 499
			}
			lastStatus, lastBody = 0, err.Error()
			s.log.Warn("upstream_error", map[string]any{"requestId": requestID, "provider": pid, "message": logx.Redact(err.Error(), 300)})
			if attempts <= s.cfg.Limits.MaxRetries && len(s.router.Keys(pid)) > len(tried) {
				retries++
				continue
			}
			break
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			status := s.relay(w, r, resp, pid, requestID, attempts, providerPath)
			if cancel != nil {
				cancel()
			}
			s.requests.Add(1)
			s.log.Info("request_done", map[string]any{
				"requestId": requestID, "ok": true, "provider": pid, "model": upstreamModel,
				"keyHash": router.Hash(key), "attempts": attempts, "retries": retries,
				"stream": strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream"),
				"ms":     time.Since(start).Milliseconds(),
			})
			return status
		}
		lastStatus = resp.StatusCode
		lastBody = readLimited(resp.Body, 64*1024)
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		if router.IsKeyFailure(resp.StatusCode, lastBody) {
			_ = s.router.ReportFailure(r.Context(), pid, key, resp.StatusCode, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, lastBody))
			s.log.Warn("key_failure", map[string]any{
				"requestId": requestID, "provider": pid, "keyHash": router.Hash(key),
				"status": resp.StatusCode, "message": logx.Redact(lastBody, 300),
			})
		}
		flaky := router.IsFlakyUpstream(resp.StatusCode, lastBody)
		retryable := flaky || router.IsKeyFailure(resp.StatusCode, lastBody) ||
			(resp.StatusCode >= 500 && resp.StatusCode <= 599)
		if !retryable {
			break
		}
		if flaky {
			// 该错误与 key/请求内容无关（只是这次打到了没加载该模型的节点）：
			// 不占用常规重试预算，先换 key，全部 key 都试过就短暂等待后重来。
			flakyRetries++
			if flakyRetries > maxFlakyRetries {
				break
			}
			attempts--
			if len(tried) >= len(s.router.Keys(pid)) {
				tried = map[string]bool{}
				time.Sleep(200 * time.Millisecond)
			}
		} else if attempts > s.cfg.Limits.MaxRetries || len(tried) >= len(s.router.Keys(pid)) {
			break
		}
		retries++
		s.retries.Add(1)
		s.log.Warn("upstream_retry", map[string]any{"requestId": requestID, "provider": pid, "status": resp.StatusCode, "attempt": attempts + 1})
	}
	if s.msExhaustedProvider(pid) {
		writeError(w, http.StatusServiceUnavailable, "魔搭所有 key 魔粒均不足，已停止调用（充值或打卡到账后会自动恢复）", "insufficient_quota", "all_keys_exhausted", requestID)
		return http.StatusServiceUnavailable
	}
	if lastStatus == 0 {
		writeError(w, http.StatusBadGateway, "上游连接失败: "+lastBody, "upstream_error", "upstream_unreachable", requestID)
		return http.StatusBadGateway
	}
	if lastStatus == http.StatusUnauthorized || lastStatus == http.StatusForbidden {
		writeError(w, http.StatusBadGateway, "上游鉴权失败: "+lastBody, "upstream_error", "upstream_auth_failed", requestID)
		return http.StatusBadGateway
	}
	if lastStatus == http.StatusBadRequest || lastStatus == http.StatusNotFound || lastStatus == http.StatusUnprocessableEntity {
		writeError(w, lastStatus, lastBody, "invalid_request_error", "upstream_request_error", requestID)
		return lastStatus
	}
	writeError(w, lastStatus, lastBody, "upstream_error", "upstream_error", requestID)
	return lastStatus
}

func (s *Server) msExhaustedProvider(provider string) bool {
	if provider != router.KindModelScope {
		return false
	}
	for _, p := range s.router.Status() {
		if p.ID == router.KindModelScope {
			return p.AllExhausted
		}
	}
	return false
}

func copyRequestHeaders(dst, src *http.Request) {
	for _, name := range []string{"Accept", "User-Agent", "X-Title", "HTTP-Referer"} {
		if v := src.Header.Get(name); v != "" {
			dst.Header.Set(name, v)
		}
	}
	if dst.Header.Get("Accept") == "" {
		dst.Header.Set("Accept", "application/json")
	}
}

// scrubSSE reports whether the provider's stream needs empty-delta scrubbing.
// WorkBuddy (CN and global) repeats null/empty members on every chunk, which
// makes downstream clients split one reasoning block into many.
func (s *Server) scrubSSE(providerID string) bool {
	if s.cfg == nil {
		return false
	}
	p := s.cfg.Providers[providerID]
	return p != nil && workbuddy.IsKind(p.Kind)
}

func (s *Server) relay(w http.ResponseWriter, r *http.Request, resp *http.Response, provider, requestID string, attempts int, _ bool) int {
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("content-type", ct)
	w.Header().Set("x-gateway-request-id", requestID)
	w.Header().Set("x-gateway-provider", provider)
	w.Header().Set("x-gateway-attempts", strconv.Itoa(attempts))
	if strings.Contains(strings.ToLower(ct), "text/event-stream") {
		w.Header().Set("cache-control", "no-cache, no-transform")
		w.Header().Set("x-accel-buffering", "no")
		w.WriteHeader(resp.StatusCode)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		var scrub *sseScrubber
		if s.scrubSSE(provider) {
			scrub = newSSEScrubber()
		}
		write := func(b []byte) bool {
			if len(b) == 0 {
				return true
			}
			if _, werr := w.Write(b); werr != nil {
				return false
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return true
		}
		buf := make([]byte, 32*1024)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				frame := buf[:n]
				if scrub != nil {
					frame = scrub.Write(frame)
				}
				if !write(frame) {
					break
				}
			}
			if err != nil {
				if scrub != nil {
					write(scrub.Flush())
				}
				break
			}
		}
		return resp.StatusCode
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if err != nil {
		writeError(w, http.StatusBadGateway, "读取上游响应失败: "+err.Error(), "upstream_error", "upstream_read_failed", requestID)
		return http.StatusBadGateway
	}
	var parsed any
	if json.Unmarshal(raw, &parsed) == nil {
		if obj, ok := parsed.(map[string]any); ok {
			if _, hasChoices := obj["choices"]; !hasChoices {
				if data, ok := obj["data"].(map[string]any); ok {
					if _, ok := data["choices"]; ok {
						parsed = data
					}
				}
			}
			if out, err := json.Marshal(parsed); err == nil {
				raw = out
			}
		}
	}
	w.Header().Set("content-length", strconv.Itoa(len(raw)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
	return resp.StatusCode
}

func readBody(body io.ReadCloser, limit int64) ([]byte, error) {
	defer body.Close()
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, errors.New("请求体超过上限")
	}
	return buf.Bytes(), nil
}

func readLimited(body io.ReadCloser, limit int64) string {
	defer body.Close()
	b, _ := io.ReadAll(io.LimitReader(body, limit))
	return strings.TrimSpace(string(b))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("content-length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, status int, message, typ, code, requestID string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": logx.Redact(message, 1500), "type": typ, "code": code, "request_id": requestID,
	}})
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request, requestID, path string) int {
	if !s.adminAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "管理员令牌无效或非本机访问", "invalid_request_error", "invalid_admin_token", requestID)
		return http.StatusUnauthorized
	}
	if strings.HasPrefix(path, "/admin/api/tools/") {
		return s.handleTools(w, r, requestID, path)
	}
	if strings.HasPrefix(path, "/admin/api/workbuddy/") {
		return s.handleAdminWorkBuddy(w, r, requestID, path)
	}
	if strings.HasPrefix(path, "/admin/api/loomy/") {
		return s.handleAdminLoomy(w, r, requestID, path)
	}
	switch path {
	case "/admin/api/status":
		out := map[string]any{
			"ok": true, "version": s.version, "providers": s.router.AdminStatus(),
			"counters": map[string]any{"requests": s.requests.Load(), "chatRequests": s.chatReqs.Load(), "active": s.active.Load()},
		}
		if s.update != nil {
			out["update"] = s.update.Cached()
		}
		writeJSON(w, http.StatusOK, out)
		return http.StatusOK
	case "/admin/api/keys":
		if r.Method == http.MethodPost {
			var body struct {
				Provider string `json:"provider"`
				Key      string `json:"key"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
				writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
				return http.StatusBadRequest
			}
			body.Provider = strings.TrimSpace(body.Provider)
			body.Key = strings.TrimSpace(body.Key)
			if body.Provider == "" || body.Key == "" {
				writeError(w, http.StatusBadRequest, "provider 和 key 不能为空", "invalid_request_error", "invalid_input", requestID)
				return http.StatusBadRequest
			}
			balance, err := s.router.ValidateKey(r.Context(), body.Provider, body.Key)
			if err != nil {
				writeError(w, http.StatusBadRequest, "key 校验失败: "+err.Error(), "invalid_request_error", "key_invalid", requestID)
				return http.StatusBadRequest
			}
			if err := s.router.AddKey(body.Provider, body.Key); err != nil {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "key_add_failed", requestID)
				return http.StatusBadRequest
			}
			s.router.RefreshProvider(r.Context(), body.Provider, true)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "balance": balance, "providers": s.router.AdminStatus()})
			return http.StatusOK
		}
		if r.Method == http.MethodDelete {
			var body struct {
				Provider string `json:"provider"`
				KeyHash  string `json:"keyHash"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
				writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
				return http.StatusBadRequest
			}
			if err := s.router.DeleteKey(body.Provider, body.KeyHash); err != nil {
				writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "key_delete_failed", requestID)
				return http.StatusBadRequest
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "providers": s.router.AdminStatus()})
			return http.StatusOK
		}
	case "/admin/api/export-keys":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "只支持 GET", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		exported := map[string]any{}
		for provider := range s.cfg.Providers {
			keys := s.router.Keys(provider)
			if len(keys) == 0 {
				continue
			}
			exported[provider] = map[string]any{
				"label": s.cfg.Providers[provider].Label,
				"keys":  keys,
			}
		}
		raw, err := json.MarshalIndent(exported, "", "  ")
		if err != nil {
			writeError(w, http.StatusInternalServerError, "生成 key 配置失败: "+err.Error(), "gateway_error", "export_marshal_failed", requestID)
			return http.StatusInternalServerError
		}
		raw = append(raw, '\n')
		w.Header().Set("content-type", "application/json; charset=utf-8")
		w.Header().Set("content-disposition", `attachment; filename="quota-line.json"`)
		w.Header().Set("cache-control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return http.StatusOK
	case "/admin/api/import-keys":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		return s.handleImportKeys(w, r, requestID)
	case "/admin/api/model-catalog":
		return s.handleCatalogGet(w, r)
	case "/admin/api/model-catalog/check":
		return s.handleCatalogCheck(w, r, requestID)
	case "/admin/api/model-catalog/apply":
		return s.handleCatalogApply(w, r, requestID)
	case "/admin/api/provider-proxy":
		return s.handleProviderProxy(w, r, requestID)
	case "/admin/api/update/check":
		if s.update == nil || !s.update.Enabled() {
			writeError(w, http.StatusBadRequest, "自动更新未启用", "invalid_request_error", "update_disabled", requestID)
			return http.StatusBadRequest
		}
		st, err := s.update.ForceCheck(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error(), "update_error", "update_check_failed", requestID)
			return http.StatusBadGateway
		}
		writeJSON(w, http.StatusOK, st)
		return http.StatusOK
	case "/admin/api/update/progress":
		if s.update == nil || !s.update.Enabled() {
			writeError(w, http.StatusBadRequest, "自动更新未启用", "invalid_request_error", "update_disabled", requestID)
			return http.StatusBadRequest
		}
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "只支持 GET", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		writeJSON(w, http.StatusOK, s.update.Progress())
		return http.StatusOK
	case "/admin/api/update/apply":
		if s.update == nil || !s.update.Enabled() {
			writeError(w, http.StatusBadRequest, "自动更新未启用", "invalid_request_error", "update_disabled", requestID)
			return http.StatusBadRequest
		}
		if p := s.update.Progress(); p.Running {
			writeError(w, http.StatusConflict, "更新已在进行中", "invalid_request_error", "update_in_progress", requestID)
			return http.StatusConflict
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, err := s.update.Apply(ctx)
			if err != nil {
				s.log.Error("update_apply_failed", map[string]any{"error": logx.Redact(err.Error(), 500)})
			}
		}()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "message": "更新已开始，服务可能会短暂重启"})
		return http.StatusAccepted
	}
	writeError(w, http.StatusNotFound, "未知管理接口", "invalid_request_error", "not_found", requestID)
	return http.StatusNotFound
}

func (s *Server) handleProviderProxy(w http.ResponseWriter, r *http.Request, requestID string) int {
	if s.proxy == nil {
		writeError(w, http.StatusInternalServerError, "代理管理器未初始化", "gateway_error", "proxy_unavailable", requestID)
		return http.StatusInternalServerError
	}
	if r.Method == http.MethodPost {
		var body struct {
			Provider string `json:"provider"`
			UseProxy bool   `json:"useProxy"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		provider := strings.TrimSpace(body.Provider)
		if provider == "" {
			writeError(w, http.StatusBadRequest, "provider 不能为空", "invalid_request_error", "invalid_input", requestID)
			return http.StatusBadRequest
		}
		p, ok := s.cfg.Providers[provider]
		if !ok {
			writeError(w, http.StatusNotFound, "未知服务商: "+provider, "invalid_request_error", "provider_not_found", requestID)
			return http.StatusNotFound
		}
		if p.Kind == workbuddy.KindCN || provider == workbuddy.KindCN {
			writeError(w, http.StatusBadRequest, "WorkBuddy 国内区使用独立直连通道，不支持代理开关", "invalid_request_error", "proxy_unsupported", requestID)
			return http.StatusBadRequest
		}
		if err := s.proxy.SetEnabled(provider, body.UseProxy); err != nil {
			writeError(w, http.StatusBadRequest, "保存代理开关失败: "+err.Error(), "gateway_error", "proxy_toggle_failed", requestID)
			return http.StatusBadRequest
		}
	} else if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "只支持 GET/POST", "invalid_request_error", "method_not_allowed", requestID)
		return http.StatusMethodNotAllowed
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "proxyURL": s.proxyURL(), "available": s.proxy.Available(),
		"providers": s.proxy.Snapshot(),
	})
	return http.StatusOK
}
