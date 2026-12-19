package workbuddy

import (
	"strings"
	"testing"
)

// headerValue reads a header map case-insensitively.
func headerValue(h map[string]string, key string) string {
	for k, v := range h {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// TestChatHeadersCNKeepsCLIIdentity verifies the CN chat keeps the CodeBuddy
// CLI identity and its enterprise/domain headers unchanged.
func TestChatHeadersCNKeepsCLIIdentity(t *testing.T) {
	acc := Account{ID: "user:u1", Region: RegionCN, Domain: "www.codebuddy.cn", UserID: "u1", EnterpriseID: "ent1"}
	h := ChatHeaders(acc, "tok")
	if got := headerValue(h, "user-agent"); got != UserAgent {
		t.Fatalf("cn user-agent = %q, want %q", got, UserAgent)
	}
	if got := headerValue(h, "x-ide-name"); got != "CodeBuddy" {
		t.Fatalf("cn x-ide-name = %q", got)
	}
	if got := headerValue(h, "x-enterprise-id"); got != "ent1" {
		t.Fatalf("cn enterprise header = %q", got)
	}
	if got := headerValue(h, "x-domain"); got != "www.codebuddy.cn" {
		t.Fatalf("cn x-domain = %q", got)
	}
	if got := headerValue(h, "x-codebuddy-request"); got != "" {
		t.Fatalf("cn must not gain the global gate header, got %q", got)
	}
}

// TestChatHeadersGlobalUsesDesktopIdentity verifies the international chat
// presents the WorkBuddy AI desktop identity that clears the 11128 UA gate.
func TestChatHeadersGlobalUsesDesktopIdentity(t *testing.T) {
	acc := Account{ID: "user:u2", Region: RegionGlobal, Domain: "www.workbuddy.ai", UserID: "u2", EnterpriseID: "ent2"}
	h := ChatHeaders(acc, "tok")
	if got := headerValue(h, "user-agent"); got != GlobalChatUserAgent {
		t.Fatalf("global user-agent = %q, want %q", got, GlobalChatUserAgent)
	}
	if got := headerValue(h, "x-ide-name"); got != "WorkBuddy" {
		t.Fatalf("global x-ide-name = %q", got)
	}
	if got := headerValue(h, "x-ide-type"); got != "WorkBuddy" {
		t.Fatalf("global x-ide-type = %q", got)
	}
	if got := headerValue(h, "x-domain"); got != "www.workbuddy.ai" {
		t.Fatalf("global x-domain = %q", got)
	}
	if got := headerValue(h, "x-no-enterprise-id"); got != "1" {
		t.Fatalf("global x-no-enterprise-id = %q", got)
	}
	if got := headerValue(h, "x-enterprise-id"); got != "" {
		t.Fatalf("global must not send enterprise id, got %q", got)
	}
	if got := headerValue(h, "x-tenant-id"); got != "" {
		t.Fatalf("global must not send tenant id, got %q", got)
	}
	if got := headerValue(h, "origin"); got != "https://www.workbuddy.ai" {
		t.Fatalf("global origin = %q", got)
	}
	if got := headerValue(h, "x-codebuddy-request"); got != "1" {
		t.Fatalf("global gate header = %q", got)
	}
	if headerValue(h, "x-machine-id") == "" || headerValue(h, "x-session-id") == "" {
		t.Fatalf("global device headers missing: %+v", h)
	}
	if got := headerValue(h, "x-agent-type"); got != "main" {
		t.Fatalf("global x-agent-type = %q", got)
	}
	msgID := headerValue(h, "x-conversation-message-id")
	if len(msgID) != 32 {
		t.Fatalf("global x-conversation-message-id = %q, want 32 hex", msgID)
	}
	if got := headerValue(h, "x-request-id"); got != msgID {
		t.Fatalf("global x-request-id = %q, want message id %q", got, msgID)
	}
	reqID := headerValue(h, "x-conversation-request-id")
	if len(reqID) != 32 {
		t.Fatalf("global x-conversation-request-id = %q, want 32 hex", reqID)
	}
	if got := headerValue(h, "x-root-request-id"); got != reqID {
		t.Fatalf("global x-root-request-id = %q, want request id %q", got, reqID)
	}
	if got := headerValue(h, "x-conversation-id"); len(got) != 36 || strings.Count(got, "-") != 4 {
		t.Fatalf("global x-conversation-id = %q, want UUID", got)
	}
}

// TestChatHeadersGlobalDefaultsDomain verifies an account without a domain
// declares the international domain rather than dropping X-Domain.
func TestChatHeadersGlobalDefaultsDomain(t *testing.T) {
	h := ChatHeaders(Account{Region: RegionGlobal, UserID: "u3"}, "tok")
	if got := headerValue(h, "x-domain"); got != GlobalDomain {
		t.Fatalf("global default x-domain = %q", got)
	}
	if got := headerValue(h, "origin"); got != "https://"+GlobalDomain {
		t.Fatalf("global default origin = %q", got)
	}
}

// TestStableIDIsUUIDShape verifies the derived device ids keep a deterministic
// UUID shape and differ per purpose.
func TestStableIDIsUUIDShape(t *testing.T) {
	id := stableID("u1", "machine")
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		t.Fatalf("stableID = %q, want UUID shape", id)
	}
	if stableID("u1", "machine") != id {
		t.Fatal("stableID must be deterministic")
	}
	if stableID("u1", "session") == id {
		t.Fatal("purposes must produce distinct ids")
	}
}
