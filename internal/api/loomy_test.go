package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/config"
	"github.com/ttxyc/opencode-model-gateway/internal/logx"
	"github.com/ttxyc/opencode-model-gateway/internal/loomy"
	"github.com/ttxyc/opencode-model-gateway/internal/router"
)

func newLoomyHarness(t *testing.T, rejectFirst bool) (*httptest.Server, *config.Config, *Server, *int32, *[]string, *int32) {
	t.Helper()
	var calls int32
	var pointsCalls int32
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/points/records" {
			atomic.AddInt32(&pointsCalls, 1)
			if got := r.Header.Get("token"); got != "ly-session-1" {
				t.Errorf("points token = %q", got)
			}
			_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":10990,"dailyBalance":5000,"availableBalance":15990}}`)
			return
		}
		if r.URL.Path == "/api/v1/models" {
			if got := r.Header.Get("token"); got != "ly-session-1" {
				t.Errorf("models token = %q", got)
			}
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"spark-x2.6","name":"Spark X2.6","type":"chat","context_length":1048576,"max_output_tokens":131072,"capabilities":{"reasoning":false,"vision":false,"input_modalities":["text"],"output_modalities":["text"]}},{"id":"qwen3.8-flash","name":"Qwen 3.8 Flash","type":"chat","context_length":1000000,"max_output_tokens":131072,"reasoning_efforts":["none","low","medium","high"],"capabilities":{"reasoning":true,"vision":true,"input_modalities":["text","image"],"output_modalities":["text"]}}]}`)
			return
		}
		if r.URL.Path != "/api/v1/chat/completions" {
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ly-session-1" && got != "Bearer ly-session-2" {
			t.Errorf("authorization = %q", got)
		}
		if got := r.Header.Get("token"); got != "ly-session-1" && got != "ly-session-2" {
			t.Errorf("token = %q", got)
		}
		if r.Header.Get("traceparent") == "" || r.Header.Get("loomy-version") == "" {
			t.Errorf("missing gateway headers: %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		n := atomic.AddInt32(&calls, 1)
		if rejectFirst && n == 1 {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429}}`)
			return
		}
		var payload map[string]any
		_ = json.Unmarshal(b, &payload)
		if payload["stream"] == true {
			w.Header().Set("content-type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"spark-x2.6","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":2,"points_consumed":1}}`)
	}))
	t.Cleanup(up.Close)

	dir := t.TempDir()
	cfg := &config.Config{
		ClientToken: "client-token-123456",
		AdminToken:  "admin-token-123456",
		Providers: map[string]*config.Provider{
			loomy.Kind: {
				Label: "Loomy 讯飞", BaseURL: up.URL + "/api/v1",
				Models: []string{"spark-x2.6"}, Kind: loomy.Kind,
			},
		},
		Limits: config.Limits{
			MaxBodyBytes: 1 << 20, MaxConcurrent: 8,
			HeadersTimeoutMS: 5000, TotalTimeoutMS: 20000, MaxRetries: 1,
		},
		Log:   config.LogConfig{Dir: filepath.Join(dir, "logs"), MaxBytes: 1 << 20, MaxFiles: 2},
		Paths: config.Paths{State: filepath.Join(dir, "state", "key-router.json")},
	}
	cfg.Normalize()
	log, err := logx.New(cfg.Log.Dir, cfg.Log.MaxBytes, cfg.Log.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	rt := router.New(cfg, log)
	s := New(cfg, rt, log, Options{Version: "test", StartedAt: time.Now()})
	s.loomy.SetEndpoints(loomy.Endpoints{
		AccountBase: up.URL,
		ModelBase:   up.URL + "/api/v1",
		PointsURLs:  []string{up.URL + "/api/v1/points/records"},
	})
	if _, err := s.loomy.Upsert(loomy.Account{
		ID: "user:u1", Label: "tester", Phone: "13800000000", UserID: "u1",
		Session: "ly-session-1", Source: "sms",
		ObtainedAt: time.Now().Unix(), ExpireAt: time.Now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return ts, cfg, s, &calls, &bodies, &pointsCalls
}

func TestLoomyChatUsesIsolatedPath(t *testing.T) {
	ts, cfg, _, calls, bodies, _ := newLoomyHarness(t, false)
	body := `{"model":"spark-x2.6","messages":[{"role":"user","content":"hi"}],"stream":true}`
	status, out, _ := do(t, "POST", ts.URL+"/p/loomy/v1/chat/completions", cfg.ClientToken, body)
	if status != 200 {
		t.Fatalf("status = %d body = %s", status, out)
	}
	if !strings.Contains(out, `"content":"ok"`) {
		t.Fatalf("unexpected body: %s", out)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("upstream calls = %d", got)
	}
	if len(*bodies) != 1 || !strings.Contains((*bodies)[0], `"model":"spark-x2.6"`) {
		t.Fatalf("forwarded bodies = %v", *bodies)
	}
}

func TestLoomyNonStreamAggregatesLongRequest(t *testing.T) {
	ts, cfg, _, _, bodies, _ := newLoomyHarness(t, false)
	body := `{"model":"spark-x2.6","messages":[{"role":"user","content":"hi"}],"max_tokens":2000}`
	status, out, _ := do(t, "POST", ts.URL+"/v1/chat/completions", cfg.ClientToken, `{"model":"loomy/spark-x2.6","messages":[{"role":"user","content":"hi"}],"max_tokens":2000}`)
	if status != 200 {
		t.Fatalf("status = %d body = %s", status, out)
	}
	var doc struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Choices) != 1 || doc.Choices[0].Message.Content != "ok" {
		t.Fatalf("aggregated body = %s", out)
	}
	if len(*bodies) != 1 || !strings.Contains((*bodies)[0], `"stream":true`) {
		t.Fatalf("upstream should be called in stream mode, body = %v", *bodies)
	}
	_ = body
}

func TestLoomyRateLimitedTriesNextAccount(t *testing.T) {
	ts, cfg, s, calls, _, _ := newLoomyHarness(t, true)
	if _, err := s.loomy.Upsert(loomy.Account{
		ID: "user:u2", Label: "tester2", UserID: "u2",
		Session: "ly-session-2", Source: "sms",
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"spark-x2.6","messages":[{"role":"user","content":"hi"}],"stream":true}`
	status, out, _ := do(t, "POST", ts.URL+"/p/loomy/v1/chat/completions", cfg.ClientToken, body)
	if status != 200 {
		t.Fatalf("status = %d body = %s", status, out)
	}
	if got := atomic.LoadInt32(calls); got != 2 {
		t.Fatalf("upstream calls = %d", got)
	}
}

func TestLoomyRejectsEmptyMessages(t *testing.T) {
	ts, cfg, _, calls, _, _ := newLoomyHarness(t, false)
	status, out, _ := do(t, "POST", ts.URL+"/p/loomy/v1/chat/completions", cfg.ClientToken, `{"model":"spark-x2.6","messages":[],"stream":true}`)
	if status != 400 || !strings.Contains(out, "invalid_messages") {
		t.Fatalf("status=%d body=%s", status, out)
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("upstream should not be called, got %d", got)
	}
}

func TestLoomyNoAccount(t *testing.T) {
	ts, cfg, s, _, _, _ := newLoomyHarness(t, false)
	if err := s.loomy.Remove("user:u1"); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"spark-x2.6","messages":[{"role":"user","content":"hi"}],"stream":true}`
	status, out, _ := do(t, "POST", ts.URL+"/p/loomy/v1/chat/completions", cfg.ClientToken, body)
	if status != 503 || !strings.Contains(out, "loomy_no_account") {
		t.Fatalf("status = %d body = %s", status, out)
	}
}

func TestLoomyAdminStatusHidesSessions(t *testing.T) {
	ts, cfg, _, _, _, _ := newLoomyHarness(t, false)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/api/loomy/status", nil)
	req.Header.Set("X-Admin-Token", cfg.AdminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d body=%s", resp.StatusCode, raw)
	}
	text := string(raw)
	if strings.Contains(text, "ly-session-1") {
		t.Fatalf("admin response leaked session: %s", text)
	}
	if !strings.Contains(text, "user:u1") {
		t.Fatalf("account missing: %s", text)
	}
}

func TestLoomyCreditsEndpoint(t *testing.T) {
	ts, cfg, _, _, _, pointsCalls := newLoomyHarness(t, false)
	status, out, _ := do(t, "GET", ts.URL+"/p/loomy/v1/credits", cfg.ClientToken, "")
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, out)
	}
	var doc struct {
		Total *float64 `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Total == nil || *doc.Total != 15990 {
		t.Fatalf("total=%v body=%s", doc.Total, out)
	}
	if strings.Contains(out, "ly-session") {
		t.Fatalf("credits response leaked session: %s", out)
	}
	// 第二次应命中缓存，不再打上游
	if _, _, _ = do(t, "GET", ts.URL+"/p/loomy/v1/credits", cfg.ClientToken, ""); atomic.LoadInt32(pointsCalls) != 1 {
		t.Fatalf("points cached call count = %d", atomic.LoadInt32(pointsCalls))
	}
}

func TestLoomyAdminCredits(t *testing.T) {
	ts, _, _, _, _, _ := newLoomyHarness(t, false)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/admin/api/loomy/credits", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	var doc struct {
		Accounts []struct {
			ID      string   `json:"id"`
			Credits *float64 `json:"credits"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Accounts) != 1 || doc.Accounts[0].Credits == nil || *doc.Accounts[0].Credits != 15990 {
		t.Fatalf("accounts=%s", raw)
	}
	if strings.Contains(string(raw), "ly-session") {
		t.Fatalf("credits response leaked session: %s", raw)
	}
}

func TestLoomyCatalogCheckUsesUpstreamModels(t *testing.T) {
	ts, _, _, _, _, _ := newLoomyHarness(t, false)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/api/model-catalog/check", strings.NewReader(`{"provider":"loomy"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
	}
	var doc struct {
		Providers []struct {
			ID      string `json:"id"`
			Fetched bool   `json:"fetched"`
			Models  []struct {
				ID         string `json:"id"`
				Configured bool   `json:"configured"`
				Upstream   bool   `json:"upstream"`
				Meta       struct {
					Context         int64    `json:"context"`
					MaxOutput       int64    `json:"maxOutput"`
					Reasoning       bool     `json:"reasoning"`
					ReasoningLevels []string `json:"reasoningLevels"`
					Image           bool     `json:"image"`
				} `json:"meta"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Providers) != 1 || !doc.Providers[0].Fetched {
		t.Fatalf("catalog check = %s", raw)
	}
	byID := map[string]int{}
	for i, m := range doc.Providers[0].Models {
		byID[m.ID] = i
	}
	q, ok := byID["qwen3.8-flash"]
	if !ok {
		t.Fatalf("qwen model missing: %s", raw)
	}
	qm := doc.Providers[0].Models[q]
	if qm.Configured || !qm.Upstream {
		t.Fatalf("qwen should be upstream-only: %+v", qm)
	}
	if qm.Meta.Context != 1000000 || qm.Meta.MaxOutput != 131072 || !qm.Meta.Reasoning || !qm.Meta.Image {
		t.Fatalf("qwen meta = %+v", qm.Meta)
	}
	if strings.Join(qm.Meta.ReasoningLevels, ",") != "none,low,medium,high" {
		t.Fatalf("qwen levels = %+v", qm.Meta.ReasoningLevels)
	}
	if s, ok := byID["spark-x2.6"]; !ok || !doc.Providers[0].Models[s].Configured {
		t.Fatalf("spark should be configured: %s", raw)
	}
}
