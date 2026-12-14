package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/logx"
)

const (
	stateFileVersion = 1
	stateFileName    = "provider-proxy.json"
	defaultProxyURL  = "http://127.0.0.1:10808"
)

type state struct {
	Version   int             `json:"version"`
	UpdatedAt string          `json:"updatedAt,omitempty"`
	Providers map[string]bool `json:"providers"`
}

type Manager struct {
	path string
	log  *logx.Logger

	mu       sync.RWMutex
	enabled  map[string]bool
	proxyURL *url.URL
	direct   http.RoundTripper
	proxied  http.RoundTripper
}

func New(stateDir string, base *http.Transport, log *logx.Logger) *Manager {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	m := &Manager{
		path:    filepath.Join(stateDir, stateFileName),
		log:     log,
		enabled: map[string]bool{},
		direct:  cloneTransport(base, nil, true),
	}
	u, err := proxyFromEnv()
	if err != nil {
		if log != nil {
			log.Warn("provider_proxy_unavailable", map[string]any{"error": logx.Redact(err.Error(), 300)})
		}
	} else {
		m.proxyURL = u
		m.proxied = cloneTransport(base, http.ProxyURL(u), true)
	}
	m.load()
	return m
}

func cloneTransport(base *http.Transport, proxy func(*http.Request) (*url.URL, error), forceH2 bool) *http.Transport {
	t := base.Clone()
	t.Proxy = proxy
	if forceH2 {
		t.ForceAttemptHTTP2 = true
		t.TLSNextProto = nil
	}
	return t
}

func proxyFromEnv() (*url.URL, error) {
	for _, key := range []string{"GATEWAY_PROXY_URL", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		return parseProxyURL(raw)
	}
	return parseProxyURL(defaultProxyURL)
}

func parseProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("empty proxy url")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse proxy url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	case "socks5", "socks5h":
		u.Scheme = "socks5"
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("proxy url missing host")
	}
	return u, nil
}

func (m *Manager) load() {
	raw, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		if m.log != nil {
			m.log.Warn("provider_proxy_state_load_failed", map[string]any{"error": logx.Redact(err.Error(), 300)})
		}
		return
	}
	enabled := map[string]bool{}
	for pid, on := range st.Providers {
		if on {
			enabled[pid] = true
		}
	}
	m.mu.Lock()
	m.enabled = enabled
	m.mu.Unlock()
}

func (m *Manager) Enabled(provider string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.enabled[provider]
}

func (m *Manager) Snapshot() map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]bool, len(m.enabled))
	for pid, on := range m.enabled {
		out[pid] = on
	}
	return out
}

func (m *Manager) SetEnabled(provider string, on bool) error {
	if on && m.proxied == nil {
		return errors.New("未配置可用代理（GATEWAY_PROXY_URL / HTTPS_PROXY / HTTP_PROXY）")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, had := m.enabled[provider]
	if on {
		m.enabled[provider] = true
	} else {
		delete(m.enabled, provider)
	}
	if err := m.writeStateLocked(); err != nil {
		if had {
			m.enabled[provider] = prev
		} else {
			delete(m.enabled, provider)
		}
		return err
	}
	return nil
}

func (m *Manager) writeStateLocked() error {
	st := state{Version: stateFileVersion, UpdatedAt: time.Now().UTC().Format(time.RFC3339), Providers: map[string]bool{}}
	for pid, on := range m.enabled {
		if on {
			st.Providers[pid] = true
		}
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(m.path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.path), ".provider-proxy-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, m.path)
}

func (m *Manager) RoundTripper(provider string) http.RoundTripper {
	m.mu.RLock()
	on := m.enabled[provider]
	m.mu.RUnlock()
	if on && m.proxied != nil {
		return m.proxied
	}
	return m.direct
}

func (m *Manager) URL() string {
	if m.proxyURL == nil {
		return ""
	}
	return m.proxyURL.Redacted()
}

func (m *Manager) URLObject() *url.URL {
	if m == nil || m.proxyURL == nil {
		return nil
	}
	u := *m.proxyURL
	return &u
}

func (m *Manager) Available() bool {
	return m.proxied != nil
}
