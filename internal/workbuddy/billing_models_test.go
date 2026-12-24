package workbuddy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestModelCatalogHeadersRegionalUA 验证国内区使用 CLI UA，国际区必须使用桌面 WorkBuddy UA。
func TestModelCatalogHeadersRegionalUA(t *testing.T) {
	cn := modelCatalogHeaders(Account{Region: RegionCN, Domain: "www.codebuddy.cn"}, "tok-cn")
	if cn["user-agent"] != UserAgent || !strings.HasPrefix(cn["user-agent"], "CLI/") {
		t.Fatalf("CN user-agent = %q, want CLI UserAgent", cn["user-agent"])
	}
	gb := modelCatalogHeaders(Account{Region: RegionGlobal, Domain: "www.workbuddy.ai"}, "tok-gb")
	if gb["user-agent"] != GlobalChatUserAgent || !strings.HasPrefix(gb["user-agent"], "WorkBuddy/") {
		t.Fatalf("Global user-agent = %q, want %q", gb["user-agent"], GlobalChatUserAgent)
	}
	if gb["authorization"] != "Bearer tok-gb" || gb["accept"] != "application/json" {
		t.Fatalf("unexpected global auth/accept headers: %#v", gb)
	}
}

// TestApplyModelBillingInfoCases 覆盖 Pro 专享付费墙、免费/付费配对线、限时免费活动窗口和普通付费倍率。
func TestApplyModelBillingInfoCases(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	tiers := []modelTierRule{{
		ID: "gpt-pro-only", AccessMode: "paywall", Tier: "standard", Enabled: boolPtr(true),
		ModelIDs: []string{"gpt-6.3-astra"},
	}}
	var k32Promo modelPromotionRule
	_ = json.Unmarshal([]byte(`{
		"id":"kimi-k3.2-flash-free-trial-202612","kind":"discount","enabled":true,
		"modelIds":["kimi-k3.2-flash"],
		"schedule":{"timezone":"Asia/Shanghai","validFrom":"2026-12-23T20:00:00+08:00","validUntil":"2026-12-26T20:00:00+08:00"}
	}`), &k32Promo)
	promos := []modelPromotionRule{k32Promo}
	lines := []paidLineRule{
		{DisplayName: "Kimi-K3.2-Flash", FreeID: "kimi-k3.2-flash", PaidID: "kimi-k3.2-flash-paid", AllowPaidSwitch: true},
		{DisplayName: "Hy4 flash", FreeID: "hy4flash-free", PaidID: "hy4flash", AllowPaidSwitch: true},
	}
	allCredits := map[string]string{
		"kimi-k3.2-flash": "x0.00", "kimi-k3.2-flash-paid": "x0.10",
		"hy4flash-free": "x0.00", "hy4flash": "x0.03",
		"gpt-6.3-astra": "x4.34", "glm-5.4": "x0.69",
	}

	// 1. Pro 专享付费墙（即使免费线字段存在也以 Pro Only 优先）
	p := ModelInfo{ID: "gpt-6.3-astra", Credits: "x4.34"}
	applyModelBillingInfo(&p, now, tiers, promos, lines, allCredits)
	if p.FreeTier != FreeTierProOnly || p.Credits != "x4.34" {
		t.Fatalf("pro-only model got: %+v", p)
	}

	// 2. 限时免费中的免费线：kimi-k3.2-flash 应带限免截止时间 + 付费线 x0.10
	k := ModelInfo{ID: "kimi-k3.2-flash", Credits: "x0.00"}
	applyModelBillingInfo(&k, now, tiers, promos, lines, allCredits)
	if k.FreeTier != FreeTierFreeLine || k.PaidLineID != "kimi-k3.2-flash-paid" || k.PaidLineCredits != "x0.10" ||
		!strings.Contains(k.CreditsNote, "12-26 20:00") {
		t.Fatalf("free-line active promo got: %+v", k)
	}

	// 3. 限免到期后（12-26 20:00 之后）：同模型不再显示限免截止，显示每日免费额度说明
	after := time.Date(2026, 12, 27, 0, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	k2 := ModelInfo{ID: "kimi-k3.2-flash", Credits: "x0.00"}
	applyModelBillingInfo(&k2, after, tiers, promos, lines, allCredits)
	if k2.FreeTier != FreeTierFreeLine || strings.Contains(k2.CreditsNote, "限免至") ||
		!strings.Contains(k2.CreditsNote, "x0.10") {
		t.Fatalf("free-line expired promo got: %+v", k2)
	}

	// 4. 付费切换线本身：PaidLine=true，CreditsNote 指出可用但扣积分
	kp := ModelInfo{ID: "kimi-k3.2-flash-paid", Credits: "x0.10"}
	applyModelBillingInfo(&kp, now, tiers, promos, lines, allCredits)
	if !kp.PaidLine || kp.FreeTier != FreeTierPaid || kp.PaidLineID != "kimi-k3.2-flash" {
		t.Fatalf("paid line model got: %+v", kp)
	}

	// 5. 普通非 Pro 专享付费模型
	g := ModelInfo{ID: "glm-5.4", Credits: "x0.69"}
	applyModelBillingInfo(&g, now, tiers, promos, lines, allCredits)
	if g.FreeTier != FreeTierPaid || g.PaidLine {
		t.Fatalf("normal paid model got: %+v", g)
	}
}

// TestFetchModelsGlobalUsesDesktopUAAndBilling 端到端验证 FetchModels 对国际区发送桌面 UA 并解析计费/套餐字段。
func TestFetchModelsGlobalUsesDesktopUAAndBilling(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/config" {
			http.NotFound(w, r)
			return
		}
		gotUA = r.Header.Get("User-Agent")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"agents": []map[string]any{{"name": "cli", "models": []string{"kimi-k3.2-flash", "kimi-k3.2-flash-paid", "gpt-6.3-astra"}}},
				"models": []map[string]any{
					{"id": "kimi-k3.2-flash", "name": "Kimi-K3.2-Flash", "maxInputTokens": 1000000, "maxOutputTokens": 128000, "credits": "x0.00", "reasoning": map[string]any{"supportedEfforts": []string{"low", "medium", "high", "xhigh", "max"}}},
					{"id": "kimi-k3.2-flash-paid", "name": "Kimi-K3.2-Flash", "maxInputTokens": 1000000, "maxOutputTokens": 128000, "credits": "x0.10"},
					{"id": "gpt-6.3-astra", "name": "GPT-6.3-Astra", "maxInputTokens": 400000, "maxOutputTokens": 128000, "credits": "x4.34"},
				},
				"modelTiers": []map[string]any{{"id": "gpt-pro-only", "accessMode": "paywall", "tier": "standard", "enabled": true, "modelIds": []string{"gpt-6.3-astra"}}},
				"productFeaturesConfig": map[string]any{
					"ModelRateLimitCap": map[string]any{"lines": []map[string]any{{"freeId": "kimi-k3.2-flash", "paidId": "kimi-k3.2-flash-paid", "allowPaidSwitch": true}}},
				},
			},
		})
	}))
	defer srv.Close()

	m := NewManager(t.TempDir()+"/wb.json", nil)
	m.SetEndpoints(Endpoints{GlobalChatBase: srv.URL})
	_, err := m.Upsert(Account{
		ID: "user:g1", Region: RegionGlobal, Domain: "www.workbuddy.ai",
		AccessToken: "access-token", RefreshToken: "refresh-token",
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Status: "ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	acc, ok := m.Find("user:g1")
	if !ok {
		t.Fatal("account not found after Upsert")
	}

	models, err := m.FetchModels(context.Background(), acc.ID)
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if gotUA != GlobalChatUserAgent {
		t.Fatalf("global FetchModels UA = %q, want %q", gotUA, GlobalChatUserAgent)
	}
	if len(models) != 3 {
		t.Fatalf("models len = %d, want 3", len(models))
	}
	if models[0].ID != "kimi-k3.2-flash" || models[0].FreeTier != FreeTierFreeLine ||
		models[0].PaidLineCredits != "x0.10" || models[0].CreditsNote == "" {
		t.Fatalf("kimi free-line billing not applied: %+v", models[0])
	}
	if !models[1].PaidLine || models[1].Credits != "x0.10" {
		t.Fatalf("paid line billing not applied: %+v", models[1])
	}
	if models[2].FreeTier != FreeTierProOnly || models[2].Credits != "x4.34" {
		t.Fatalf("pro-only billing not applied: %+v", models[2])
	}
}
