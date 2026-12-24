package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ttxyc/opencode-model-gateway/internal/config"
	"github.com/ttxyc/opencode-model-gateway/internal/workbuddy"
)

func TestDetectOpenAIModel(t *testing.T) {
	raw := map[string]any{
		"id":                    "demo",
		"context_length":        float64(1000000),
		"max_completion_tokens": float64(384000),
		"architecture":          map[string]any{"input_modalities": []any{"text", "image"}},
		"supported_parameters":  []any{"reasoning", "reasoning_effort"},
		"reasoning_options":     []any{map[string]any{"type": "effort", "values": []any{"low", "high", "max"}}},
	}
	det := detectOpenAIModel(raw)
	if !det.Fields["context"] || det.Meta.Context != 1000000 {
		t.Fatalf("context %+v", det)
	}
	if !det.Fields["maxOutput"] || det.Meta.MaxOutput != 384000 {
		t.Fatalf("maxOutput %+v", det)
	}
	if !det.Fields["image"] || !det.Meta.Image {
		t.Fatalf("image %+v", det)
	}
	if !det.Fields["reasoning"] || !det.Meta.Reasoning {
		t.Fatalf("reasoning %+v", det)
	}
	if det.Meta.ReasoningParam != "reasoning_effort" || strings.Join(det.Meta.ReasoningLevels, ",") != "low,high,max" {
		t.Fatalf("levels %+v", det.Meta)
	}
	if det.Meta.Sources["context"] != "upstream" {
		t.Fatalf("source %+v", det.Meta.Sources)
	}
}

func TestDetectTopProviderAndModalities(t *testing.T) {
	raw := map[string]any{
		"id": "demo",
		"top_provider": map[string]any{
			"context_length":        float64(200000),
			"max_completion_tokens": float64(64000),
		},
		"modalities": map[string]any{"input": []any{"text"}},
		"reasoning":  false,
	}
	det := detectOpenAIModel(raw)
	if det.Meta.Context != 200000 || det.Meta.MaxOutput != 64000 {
		t.Fatalf("limits %+v", det.Meta)
	}
	if !det.Fields["image"] || det.Meta.Image {
		t.Fatalf("image should be known false: %+v", det)
	}
	if !det.Fields["reasoning"] || det.Meta.Reasoning {
		t.Fatalf("reasoning should be known false: %+v", det)
	}
}

func TestNormalizeAndMatchMarket(t *testing.T) {
	if got := normalizeModelID("cohere/north-mini-code:free"); got != "northminicode" {
		t.Fatalf("normalize target %q", got)
	}
	if got := normalizeModelID("north-mini-code-1-0"); got != "northminicode" {
		t.Fatalf("normalize candidate %q", got)
	}
	idx := map[string][]mdHit{
		"northminicode": {{
			Provider: "cohere",
			ID:       "north-mini-code-1-0",
			Model: mdModel{
				ID:    "north-mini-code-1-0",
				Name:  "North Mini Code",
				Limit: mdLimit{Context: 256000, Output: 64000},
			},
		}},
	}
	det, ok := matchMarket(idx, "cline", "cohere/north-mini-code:free")
	if !ok || det.Meta.Context != 256000 || det.Meta.MaxOutput != 64000 {
		t.Fatalf("match %v %+v", ok, det)
	}
	if det.Meta.Sources["context"] != "models.dev:cohere" {
		t.Fatalf("source %+v", det.Meta.Sources)
	}
}

func TestDetectWorkBuddyReasoning(t *testing.T) {
	det := detectWorkBuddyModel(workbuddy.ModelInfo{
		ID: "deepseek-v4.1-flash", ContextWindow: 1000000, MaxTokens: 128000, SupportsImages: true,
		Reasoning: map[string]any{
			"canDisableThinking": true,
			"defaultEffort":      "high",
			"supportedEfforts":   []any{"low", "high", "max"},
		},
	})
	if !det.Meta.Reasoning || det.Meta.ReasoningParam != "reasoning_effort" {
		t.Fatalf("reasoning %+v", det.Meta)
	}
	if strings.Join(det.Meta.ReasoningLevels, ",") != "low,high,max" {
		t.Fatalf("levels %+v", det.Meta.ReasoningLevels)
	}
	if det.Meta.Sources["reasoning"] != "workbuddy" {
		t.Fatalf("source %+v", det.Meta.Sources)
	}

	fixed := detectWorkBuddyModel(workbuddy.ModelInfo{Reasoning: map[string]any{"effort": "medium"}})
	if strings.Join(fixed.Meta.ReasoningLevels, ",") != "medium" || fixed.Meta.ReasoningParam != "reasoning_effort" {
		t.Fatalf("fixed effort %+v", fixed.Meta)
	}
	off := detectWorkBuddyModel(workbuddy.ModelInfo{Reasoning: false})
	if off.Meta.Reasoning || off.Meta.ReasoningParam != "" {
		t.Fatalf("reasoning false %+v", off.Meta)
	}
}

func TestCleanErrorText(t *testing.T) {
	got := cleanErrorText("<html>\n<head><title>503 Service</title></head><body><h1>Unavailable</h1></body></html>")
	if strings.Contains(got, "<") || strings.Contains(got, "\n") || !strings.Contains(got, "503 Service") {
		t.Fatalf("clean %q", got)
	}
}

func TestMergeDetectedReasoningLevels(t *testing.T) {
	dst := detectedMeta{
		Fields: map[string]bool{"reasoning": true},
		Meta: config.ModelMeta{
			Reasoning: true, ReasoningParam: "reasoning_effort",
			Sources: map[string]string{"reasoning": "upstream"},
		},
	}
	src := detectedMeta{
		Fields: map[string]bool{"reasoning": true},
		Meta: config.ModelMeta{
			Reasoning: true, ReasoningLevels: []string{"low", "high", "max"}, ReasoningParam: "reasoning_effort",
			Sources: map[string]string{"reasoning": "models.dev:amd"},
		},
	}
	mergeDetected(&dst, src)
	if strings.Join(dst.Meta.ReasoningLevels, ",") != "low,high,max" {
		t.Fatalf("levels %+v", dst.Meta.ReasoningLevels)
	}
	if dst.Meta.Sources["reasoning"] != "models.dev:amd" {
		t.Fatalf("source %+v", dst.Meta.Sources)
	}
}

func TestMergeDetectedMetaFillsReasoningLevels(t *testing.T) {
	det := detectedMeta{
		Fields: map[string]bool{"reasoning": true},
		Meta: config.ModelMeta{
			Reasoning: true, ReasoningLevels: []string{"low", "high"}, ReasoningParam: "reasoning_effort",
			Sources: map[string]string{"reasoning": "models.dev:amd"},
		},
	}
	got := mergeDetectedMeta(&config.ModelMeta{
		Reasoning: true, ReasoningParam: "reasoning_effort",
		Sources: map[string]string{"reasoning": "upstream"},
	}, det, false)
	if strings.Join(got.ReasoningLevels, ",") != "low,high" {
		t.Fatalf("levels %+v", got.ReasoningLevels)
	}
	kept := mergeDetectedMeta(&config.ModelMeta{
		Reasoning: true, ReasoningLevels: []string{"low"},
		Sources: map[string]string{"reasoning": "upstream"},
	}, det, false)
	if strings.Join(kept.ReasoningLevels, ",") != "low" {
		t.Fatalf("existing levels overwritten: %+v", kept.ReasoningLevels)
	}
}

func TestMergeManualMetaSources(t *testing.T) {
	in := &config.ModelMeta{
		Context: 1000, MaxOutput: 200, Reasoning: false, Image: false,
		Sources: map[string]string{
			"context": "models.dev:demo", "maxOutput": "models.dev:demo",
			"reasoning": "models.dev:demo", "image": "models.dev:demo",
		},
	}
	got := mergeManualMeta(nil, in)
	for _, field := range []string{"context", "maxOutput", "reasoning", "image"} {
		if got.Sources[field] != "models.dev:demo" {
			t.Fatalf("%s source %+v", field, got.Sources)
		}
	}
	manual := &config.ModelMeta{Context: 1000, Sources: map[string]string{"context": "manual"}}
	got = mergeManualMeta(manual, in)
	if got.Sources["context"] != "manual" {
		t.Fatalf("manual source overwritten: %+v", got.Sources)
	}
	lock := &config.ModelMeta{Image: true, Sources: map[string]string{"image": "upstream"}}
	off := &config.ModelMeta{Image: false, Sources: map[string]string{"image": "upstream"}}
	got = mergeManualMeta(lock, off)
	if got.Image || got.Sources["image"] != "manual" {
		t.Fatalf("manual toggle: %+v", got)
	}
	bad := &config.ModelMeta{Context: 1, Sources: map[string]string{"context": "javascript:alert(1)"}}
	got = mergeManualMeta(nil, bad)
	if got.Sources["context"] != "manual" {
		t.Fatalf("unsanitized source: %+v", got.Sources)
	}
}

func TestCatalogApplyAndModelsMetadata(t *testing.T) {
	ts, _, cfg, _ := newTestServer(t)
	cfg.Aliases = map[string]string{"ms-flash": "modelscope/deepseek-ai/DeepSeek-V4.1-Flash-1017"}

	body := `{"providers":{"modelscope":{"models":["deepseek-ai/DeepSeek-V4.1-Flash-1017","deepseek-ai/DeepSeek-V4-Pro-0813"],"meta":{"deepseek-ai/DeepSeek-V4.1-Flash-1017":{"context":1048576,"maxOutput":384000,"reasoning":true,"reasoningLevels":["low","high","max"],"reasoningParam":"reasoning_effort","image":true}}}}}`
	code, out, _ := do(t, "POST", ts.URL+"/admin/api/model-catalog/apply", cfg.AdminToken, body)
	if code != 200 {
		t.Fatalf("apply %d %s", code, out)
	}
	statePath := filepath.Join(filepath.Dir(cfg.Paths.State), "model-catalog.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if !strings.Contains(string(raw), `"deepseek-ai/DeepSeek-V4.1-Flash-1017"`) || !strings.Contains(string(raw), `"context": 1048576`) {
		t.Fatalf("state content %s", raw)
	}

	code, out, _ = do(t, "GET", ts.URL+"/v1/models", cfg.ClientToken, "")
	if code != 200 {
		t.Fatalf("models %d %s", code, out)
	}
	var doc struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	byID := map[string]map[string]any{}
	for _, m := range doc.Data {
		byID[m["id"].(string)] = m
	}
	m := byID["modelscope/deepseek-ai/DeepSeek-V4.1-Flash-1017"]
	if m == nil {
		t.Fatalf("model missing: %s", out)
	}
	if m["context_length"].(float64) != 1048576 || m["max_completion_tokens"].(float64) != 384000 {
		t.Fatalf("limits %v", m)
	}
	arch := m["architecture"].(map[string]any)
	if !containsFold(toStrings(arch["input_modalities"]), "image") {
		t.Fatalf("architecture %v", arch)
	}
	cap := m["capabilities"].(map[string]any)
	if cap["vision"] != true || cap["reasoning"] != true {
		t.Fatalf("capabilities %v", cap)
	}
	if !containsFold(toStrings(m["supported_parameters"]), "reasoning_effort") {
		t.Fatalf("supported_parameters %v", m["supported_parameters"])
	}
	if !containsFold(toStrings(m["reasoning_levels"]), "max") {
		t.Fatalf("reasoning_levels %v", m["reasoning_levels"])
	}

	alias := byID["ms-flash"]
	if alias == nil || alias["context_length"].(float64) != 1048576 {
		t.Fatalf("alias metadata %v", alias)
	}

	code, out, _ = do(t, "GET", ts.URL+"/p/modelscope/v1/models", cfg.ClientToken, "")
	if code != 200 || !strings.Contains(out, `"context_length":1048576`) || !strings.Contains(out, `"id":"deepseek-ai/DeepSeek-V4.1-Flash-1017"`) {
		t.Fatalf("provider models %d %s", code, out)
	}

	code, out, _ = do(t, "POST", ts.URL+"/admin/api/model-catalog/apply", cfg.AdminToken, `{"providers":{"nope":{"models":["x"]}}}`)
	if code != 400 || !strings.Contains(out, "未知服务商") {
		t.Fatalf("unknown provider %d %s", code, out)
	}
}

func TestCatalogSnapshotUpstreamUnknown(t *testing.T) {
	ts, _, cfg, _ := newTestServer(t)
	code, out, _ := do(t, "GET", ts.URL+"/admin/api/model-catalog", cfg.AdminToken, "")
	if code != 200 {
		t.Fatalf("catalog %d %s", code, out)
	}
	var resp struct {
		Providers []catalogProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	for _, p := range resp.Providers {
		for _, m := range p.Models {
			if m.UpstreamKnown || m.Upstream {
				t.Fatalf("fresh catalog must not claim upstream status: %+v", m)
			}
		}
	}
}

func TestCatalogEmptyModelsPersist(t *testing.T) {
	ts, _, cfg, _ := newTestServer(t)
	code, out, _ := do(t, "POST", ts.URL+"/admin/api/model-catalog/apply", cfg.AdminToken, `{"providers":{"deepseek":{"models":[]}}}`)
	if code != 200 {
		t.Fatalf("apply %d %s", code, out)
	}
	if len(cfg.Providers["deepseek"].Models) != 0 {
		t.Fatalf("models %v", cfg.Providers["deepseek"].Models)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(cfg.Paths.State), "model-catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st catalogState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Providers["deepseek"] == nil || st.Providers["deepseek"].Models == nil {
		t.Fatalf("empty model list became null: %s", raw)
	}
}

func TestCatalogCheckPrunesMissingModels(t *testing.T) {
	old := modelsDevURL
	modelsDevURL = ""
	t.Cleanup(func() { modelsDevURL = old })

	ts, _, cfg, _ := newTestServer(t)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-flash","context_length":1000000,"max_completion_tokens":384000,"modalities":{"input":["text"]},"reasoning":true}]}`))
	}))
	defer mock.Close()
	cfg.Providers["deepseek"].Models = []string{"deepseek-v4-pro", "deepseek-flash"}
	cfg.Providers["deepseek"].BaseURL = mock.URL + "/v1"

	code, out, _ := do(t, "POST", ts.URL+"/admin/api/model-catalog/check", cfg.AdminToken, `{"provider":"deepseek","prune":true}`)
	if code != 200 {
		t.Fatalf("check %d %s", code, out)
	}
	var resp struct {
		Providers []catalogProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Providers) != 1 {
		t.Fatalf("providers %+v", resp.Providers)
	}
	p := resp.Providers[0]
	if strings.Join(p.Removed, ",") != "deepseek-v4-pro" {
		t.Fatalf("removed %v", p.Removed)
	}
	if strings.Join(p.Configured, ",") != "deepseek-flash" {
		t.Fatalf("configured %v", p.Configured)
	}
	for _, m := range p.Models {
		if m.ID == "deepseek-v4-pro" {
			t.Fatalf("removed model still in catalog: %+v", p.Models)
		}
		if m.ID == "deepseek-flash" && (!m.UpstreamKnown || !m.Upstream) {
			t.Fatalf("retained model should be known upstream: %+v", m)
		}
	}
	cfgModels := cfg.Providers["deepseek"].Models
	if len(cfgModels) != 1 || cfgModels[0] != "deepseek-flash" {
		t.Fatalf("config models %v", cfgModels)
	}
	code, out, _ = do(t, "GET", ts.URL+"/v1/models", cfg.ClientToken, "")
	if code != 200 || strings.Contains(out, "deepseek-v4-pro") || !strings.Contains(out, "deepseek-flash") {
		t.Fatalf("models after prune %d %s", code, out)
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(cfg.Paths.State), "model-catalog.json"))
	if err != nil || strings.Contains(string(raw), "deepseek-v4-pro") {
		t.Fatalf("state after prune: %v %s", err, raw)
	}
}

func TestCatalogCheckFallsBackToModelsDev(t *testing.T) {
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"deepseek":{"models":{"deepseek-flash":{"id":"deepseek-flash","name":"DeepSeek Flash","attachment":false,"reasoning":true,"reasoning_options":[{"type":"effort","values":["low","high","max"]}],"modalities":{"input":["text"]},"limit":{"context":1000000,"output":384000}}}}}`))
	}))
	defer md.Close()
	old := modelsDevURL
	modelsDevURL = md.URL
	t.Cleanup(func() { modelsDevURL = old })

	ts, _, cfg, _ := newTestServer(t)
	code, out, _ := do(t, "POST", ts.URL+"/admin/api/model-catalog/check", cfg.AdminToken, `{"provider":"deepseek"}`)
	if code != 200 {
		t.Fatalf("check %d %s", code, out)
	}
	var resp struct {
		Providers []catalogProvider `json:"providers"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Providers) != 1 {
		t.Fatalf("providers %+v", resp.Providers)
	}
	p := resp.Providers[0]
	if p.Fetched {
		t.Fatalf("mock upstream has no /models, expected fetch error: %+v", p)
	}
	var found *catalogModel
	for i := range p.Models {
		if p.Models[i].ID == "deepseek-flash" {
			found = &p.Models[i]
		}
	}
	if found == nil || found.Meta == nil {
		t.Fatalf("model %+v", p.Models)
	}
	if found.UpstreamKnown {
		t.Fatalf("failed upstream fetch must not claim removed: %+v", found)
	}
	if found.Meta.Context != 1000000 || found.Meta.MaxOutput != 384000 || !found.Meta.Reasoning {
		t.Fatalf("meta %+v", found.Meta)
	}
	if found.Meta.Sources["context"] != "models.dev:deepseek" {
		t.Fatalf("sources %+v", found.Meta.Sources)
	}
}

func toStrings(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestWorkBuddyBillingMetaDetectAndRefresh 验证 billing 字段被检测、保存时不丢失、检查时自动刷新最新限免状态。
func TestWorkBuddyBillingMetaDetectAndRefresh(t *testing.T) {
	det := detectWorkBuddyModel(workbuddy.ModelInfo{
		ID: "kimi-k3.2-flash", Name: "Kimi-K3.2-Flash", ContextWindow: 1000000, MaxTokens: 128000,
		Credits: "x0.00", FreeTier: "free-line", CreditsNote: "限免至 12-26 20:00",
		PaidLineID: "kimi-k3.2-flash-paid", PaidLineCredits: "x0.10",
	})
	if !det.Fields["billing"] || det.Meta.Sources["billing"] != "workbuddy" || det.Meta.PaidLineCredits != "x0.10" {
		t.Fatalf("detect billing failed: %+v", det)
	}

	// overwrite=false 时 billing 仍应自动刷新为最新探测值（防止限免到期卡在旧状态）
	base := &config.ModelMeta{
		Context: 1000000, Credits: "x0.00", FreeTier: "free-now", CreditsNote: "旧活动",
		Sources: map[string]string{"context": "workbuddy", "billing": "manual"},
	}
	merged := mergeDetectedMeta(base, det, false)
	if merged.FreeTier != "free-line" || merged.PaidLineCredits != "x0.10" || merged.Sources["billing"] != "workbuddy" {
		t.Fatalf("merge billing should refresh: %+v", merged)
	}
	// context 等基础字段在 overwrite=false 下保持原有
	if merged.Context != 1000000 || merged.Sources["context"] != "workbuddy" {
		t.Fatalf("context must not be overwritten: %+v", merged)
	}

	// 模拟前端 apply 保存：incoming 带回从 state.catalog 透传的 billing 字段
	saved := mergeManualMeta(merged, merged.Clone())
	if saved.Credits != "x0.00" || saved.FreeTier != "free-line" || saved.PaidLineID != "kimi-k3.2-flash-paid" {
		t.Fatalf("manual save lost billing fields: %+v", saved)
	}

	// /v1/models JSON 输出包含计费字段
	j := modelJSON("kimi-k3.2-flash", "workbuddy-global", saved, "")
	if j["credits"] != "x0.00" || j["free_tier"] != "free-line" || j["paid_line_credits"] != "x0.10" {
		t.Fatalf("modelJSON missing billing fields: %+v", j)
	}
}
