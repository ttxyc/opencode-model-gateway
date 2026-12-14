package proxy

import (
	"net/http"
	"path/filepath"
	"testing"
)

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GATEWAY_PROXY_URL", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
}

func TestManagerDefaultDirectAndToggle(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("GATEWAY_PROXY_URL", "http://127.0.0.1:10808")
	dir := t.TempDir()
	m := New(dir, &http.Transport{}, nil)
	if m.Enabled("tokenharbor") {
		t.Fatal("provider should default to direct")
	}
	if m.RoundTripper("tokenharbor") != m.direct {
		t.Fatal("default transport should be direct")
	}
	if err := m.SetEnabled("tokenharbor", true); err != nil {
		t.Fatal(err)
	}
	if !m.Enabled("tokenharbor") {
		t.Fatal("expected proxy enabled")
	}
	if m.RoundTripper("tokenharbor") != m.proxied {
		t.Fatal("expected proxied transport")
	}
	if m.RoundTripper("modelscope") != m.direct {
		t.Fatal("other providers should stay direct")
	}
	if got := m.URL(); got != "http://127.0.0.1:10808" {
		t.Fatalf("unexpected proxy url %q", got)
	}
	reloaded := New(dir, &http.Transport{}, nil)
	if !reloaded.Enabled("tokenharbor") {
		t.Fatal("expected persisted proxy toggle")
	}
	if reloaded.Snapshot()["tokenharbor"] != true {
		t.Fatal("snapshot missing provider")
	}
	if err := reloaded.SetEnabled("tokenharbor", false); err != nil {
		t.Fatal(err)
	}
	if reloaded.Enabled("tokenharbor") {
		t.Fatal("expected proxy disabled")
	}
	if _, err := filepath.Glob(filepath.Join(dir, "provider-proxy.json")); err != nil {
		t.Fatal(err)
	}
}

func TestManagerInvalidProxyURL(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("GATEWAY_PROXY_URL", "ftp://127.0.0.1:10808")
	m := New(t.TempDir(), &http.Transport{}, nil)
	if m.Available() {
		t.Fatal("invalid proxy should not be available")
	}
	if err := m.SetEnabled("tokenharbor", true); err == nil {
		t.Fatal("expected error when enabling without proxy")
	}
}

func TestManagerBareHostPort(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("GATEWAY_PROXY_URL", "127.0.0.1:10808")
	m := New(t.TempDir(), &http.Transport{}, nil)
	if !m.Available() {
		t.Fatal("bare host:port should be accepted")
	}
	if got := m.URL(); got != "http://127.0.0.1:10808" {
		t.Fatalf("unexpected proxy url %q", got)
	}
}
