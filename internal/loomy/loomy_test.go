package loomy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/logx"
)

func newTestManager(t *testing.T) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	log, err := logx.New(filepath.Join(dir, "logs"), 1<<20, 2)
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(filepath.Join(dir, "loomy.json"), log)
	return m, dir
}

func TestEscapePathAndSign(t *testing.T) {
	if got := escapedPath("/login/phone/sendMsgCode"); got != "/login/phone/sendMsgCode" {
		t.Fatalf("escapedPath = %q", got)
	}
	body := `{"base":{"appid":"GM3LOOMY"},"param":{"ccode":"86"}}`
	sts := stringToSign("POST", "/login/phone/sendMsgCode", body, "Sat, 26 Sep 2026 12:00:00 GMT", "11111111-2222-3333-4444-555555555555")
	want := "POST\n/login/phone/sendMsgCode\n\nj7AxxcVIlpM0GeJhhkoQ4Q==\napplication/json\nSat, 26 Sep 2026 12:00:00 GMT\n11111111-2222-3333-4444-555555555555\n\n"
	if sts != want {
		t.Fatalf("stringToSign mismatch:\n got=%q\nwant=%q", sts, want)
	}
	headers := accountHeaders("POST", "/login/phone/sendMsgCode", body)
	if !strings.HasPrefix(headers["Authorization"], "account "+DefaultAKID+":") {
		t.Fatalf("authorization header = %q", headers["Authorization"])
	}
	if headers["Content-MD5"] != "j7AxxcVIlpM0GeJhhkoQ4Q==" {
		t.Fatalf("content-md5 = %q", headers["Content-MD5"])
	}
}

func TestEncryptPasswordRoundTrip(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	der := x509.MarshalPKCS1PublicKey(&key.PublicKey)
	b64 := base64.StdEncoding.EncodeToString(der)
	enc, err := encryptPassword(b64, "s3cret-pass")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, key, raw)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != "s3cret-pass" {
		t.Fatalf("decrypted = %q", plain)
	}
	// SubjectPublicKeyInfo 形式也要支持
	pkix, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	enc2, err := encryptPassword(base64.StdEncoding.EncodeToString(pkix), "x")
	if err != nil || enc2 == "" {
		t.Fatalf("pkix encrypt: %v", err)
	}
}

func TestLoginModelsPointsChat(t *testing.T) {
	var smsSent, verified, chatCalls int32
	var lastChatBody map[string]any
	var lastChatHeaders http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "account "+DefaultAKID+":") && r.URL.Path != "/api/v1/chat/completions" && r.URL.Path != "/api/v1/models" && r.URL.Path != "/api/v1/points/records" && r.URL.Path != "/api/v2/points/records" {
			t.Errorf("missing account signature on %s: %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/login/phone/sendMsgCode":
			atomic.AddInt32(&smsSent, 1)
			_, _ = io.WriteString(w, `{"code":"000000","data":{"msgid":"msg-1"}}`)
		case "/login/phone/checkCode":
			atomic.AddInt32(&verified, 1)
			_, _ = io.WriteString(w, `{"code":"000000","data":{"session":"sess-abcdef1234567890abcdef1234567890","userid":"u-42","phone":"13800000000"}}`)
		case "/api/v1/models":
			if r.Header.Get("token") != "sess-abcdef1234567890abcdef1234567890" {
				t.Errorf("token header = %q", r.Header.Get("token"))
			}
			if !strings.HasPrefix(r.Header.Get("traceparent"), "00-") {
				t.Errorf("traceparent = %q", r.Header.Get("traceparent"))
			}
			if r.Header.Get("loomy-version") == "" {
				t.Errorf("missing loomy-version")
			}
			_, _ = io.WriteString(w, `{"object":"list","data":[
				{"id":"spark-x2.6","name":"Spark X2.6","type":"chat","context_length":1048576,"max_output_tokens":131072,"capabilities":{"reasoning":false,"vision":false,"input_modalities":["text"],"output_modalities":["text"]}},
				{"id":"deepseek-v4.1-flash-1214","name":"DeepSeek V4.1 Flash 1214","type":"chat","context_length":1000000,"max_output_tokens":393216,"reasoning_efforts":["none","low","medium","high","xhigh"],"capabilities":{"reasoning":true,"vision":true,"input_modalities":["text","image"],"output_modalities":["text"]}},
				{"id":"doubao-seedream-5.5","name":"doubao-seedream-5.5","type":"image","capabilities":{"reasoning":false,"vision":true,"input_modalities":["text","image"],"output_modalities":["image"]}}
			]}`)
		case "/api/v1/points/records":
			_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":10990,"dailyBalance":5000,"availableBalance":15990}}`)
		case "/api/v1/chat/completions":
			atomic.AddInt32(&chatCalls, 1)
			lastChatHeaders = r.Header.Clone()
			_ = json.NewDecoder(r.Body).Decode(&lastChatBody)
			if lastChatBody["stream"] == true {
				w.Header().Set("content-type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"spark-x2.6","choices":[{"index":0,"message":{"role":"assistant","content":"你好"},"finish_reason":"stop"}],"usage":{"total_tokens":3,"points_consumed":1}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(up.Close)

	m, _ := newTestManager(t)
	m.SetEndpoints(Endpoints{AccountBase: up.URL, ModelBase: up.URL + "/api/v1"})

	ctx := context.Background()
	if _, err := m.SendSMS(ctx, "138 0000 0000"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&smsSent) != 1 {
		t.Fatal("sms not sent")
	}
	acc, err := m.VerifySMS(ctx, "", "", "123456")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&verified) != 1 || acc.ID != "user:u-42" || acc.Phone != "13800000000" {
		t.Fatalf("verify result %+v", acc)
	}
	if m.Count() != 1 {
		t.Fatal("account not saved")
	}
	models, err := m.FetchModels(ctx, "sess-abcdef1234567890abcdef1234567890", true)
	if err != nil || len(models) != 3 {
		t.Fatalf("models=%v err=%v", models, err)
	}
	var chatModels []string
	for _, mi := range models {
		if IsChatModel(mi) {
			chatModels = append(chatModels, mi.ID)
		}
	}
	if strings.Join(chatModels, ",") != "spark-x2.6,deepseek-v4.1-flash-1214" {
		t.Fatalf("chat models = %v", chatModels)
	}
	points, err := m.FetchPoints(ctx, "sess-abcdef1234567890abcdef1234567890", true)
	if err != nil || points.Balance == nil || *points.Balance != 10990 || points.AvailableBalance == nil || *points.AvailableBalance != 15990 {
		t.Fatalf("points = %+v err=%v", points, err)
	}
	credits := m.FetchCredits(ctx)
	if credits.Total == nil || *credits.Total != 15990 || len(credits.Accounts) != 1 {
		t.Fatalf("credits = %+v", credits)
	}
	resp, err := m.PostChat(ctx, "sess-abcdef1234567890abcdef1234567890", []byte(`{"model":"spark-x2.6","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"content":"你"`) {
		t.Fatalf("chat status=%d body=%s", resp.StatusCode, raw)
	}
	if lastChatHeaders.Get("Accept") != "text/event-stream" || lastChatHeaders.Get("X-Loomy-Request-Purpose") != "chat.message" {
		t.Fatalf("chat headers = %v", lastChatHeaders)
	}
	if lastChatBody["model"] != "spark-x2.6" {
		t.Fatalf("chat body = %v", lastChatBody)
	}
}

func TestPoolPickSkipAndCooldown(t *testing.T) {
	m, _ := newTestManager(t)
	for _, id := range []string{"user:a", "user:b"} {
		if _, err := m.Upsert(Account{ID: id, Label: id, Session: "s-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	a1 := m.Pick(nil)
	a2 := m.Pick(nil)
	if a1 == nil || a2 == nil || a1.ID == a2.ID {
		t.Fatalf("round robin failed: %v %v", a1, a2)
	}
	m.Report("user:a", "invalid", "401", 0)
	m.Report("user:b", "exhausted", "402", time.Hour.Milliseconds())
	if got := m.Pick(nil); got != nil {
		t.Fatalf("should skip invalid/exhausted, got %v", got)
	}
	if err := m.Reset("user:a"); err != nil {
		t.Fatal(err)
	}
	if got := m.Pick(nil); got == nil || got.ID != "user:a" {
		t.Fatalf("reset failed: %v", got)
	}
}

func TestImportFromWorkBuddy(t *testing.T) {
	home := t.TempDir()
	authDir := filepath.Join(home, ".workbuddy", "loomy")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	auth := map[string]any{"session": "sess-wb-123456789012345678901234567890", "userid": "u-wb", "phone": "13700000000", "source": "sms", "obtained_at": 1797868007, "expire_at": 1799077607}
	b, _ := json.Marshal(auth)
	if err := os.WriteFile(filepath.Join(authDir, "auth.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOOMY_WORKBUDDY_AUTH", "")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/models" {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"auto","name":"自动","type":"chat"}]}`)
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(up.Close)
	m, _ := newTestManager(t)
	m.SetEndpoints(Endpoints{AccountBase: up.URL, ModelBase: up.URL + "/api/v1"})
	res, err := m.ImportFromWorkBuddy(context.Background())
	if err != nil || res.Imported != 1 {
		t.Fatalf("import res=%+v err=%v", res, err)
	}
	acc, ok := m.Find("user:u-wb")
	if !ok || acc.Session != "sess-wb-123456789012345678901234567890" || acc.Source != "workbuddy" {
		t.Fatalf("imported account %+v", acc)
	}
}

func TestImportFromClient(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "abc123", "userData")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "auth-session.json"), []byte(`{"session":"sess-client-123456789012345678901234567890","userid":"u-c","phone":"13900000000"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"auto","type":"chat"}]}`)
	}))
	t.Cleanup(up.Close)
	m, _ := newTestManager(t)
	m.SetEndpoints(Endpoints{AccountBase: up.URL, ModelBase: up.URL + "/api/v1"})
	res, err := m.ImportFromClient(context.Background(), root)
	if err != nil || res.Imported != 1 {
		t.Fatalf("client import res=%+v err=%v", res, err)
	}
	if _, ok := m.Find("user:u-c"); !ok {
		t.Fatalf("account missing: %v", m.Snapshot())
	}
}

func TestImportSessionRejectsInvalid(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"message":"bad session"}}`)
	}))
	t.Cleanup(up.Close)
	m, _ := newTestManager(t)
	m.SetEndpoints(Endpoints{AccountBase: up.URL, ModelBase: up.URL + "/api/v1"})
	if _, err := m.ImportSession(context.Background(), "bad-session"); err == nil {
		t.Fatal("expected error for invalid session")
	}
	if m.Count() != 0 {
		t.Fatal("invalid session must not be saved")
	}
}

func TestPointsFallbackURL(t *testing.T) {
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if strings.HasSuffix(r.URL.Path, "/api/v2/points/records") {
			_, _ = io.WriteString(w, `{"code":"000000","data":{"balance":1,"dailyBalance":2}}`)
			return
		}
		w.WriteHeader(500)
	}))
	t.Cleanup(up.Close)
	m, _ := newTestManager(t)
	m.SetEndpoints(Endpoints{
		AccountBase: up.URL,
		ModelBase:   up.URL + "/api/v1",
		PointsURLs:  []string{up.URL + "/api/v1/points/records", up.URL + "/api/v2/points/records"},
	})
	pi, err := m.FetchPoints(context.Background(), "s", true)
	if err != nil || pi.AvailableBalance == nil || *pi.AvailableBalance != 3 {
		t.Fatalf("points=%+v err=%v", pi, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestNextDay4AM(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 24, 2, 30, 0, 0, loc)
	got := time.UnixMilli(NextDay4AM(now)).In(loc)
	if got.Hour() != 4 || got.Day() != 24 {
		t.Fatalf("before 4am -> %v", got)
	}
	now = time.Date(2026, 12, 24, 5, 0, 0, 0, loc)
	got = time.UnixMilli(NextDay4AM(now)).In(loc)
	if got.Hour() != 4 || got.Day() != 25 {
		t.Fatalf("after 4am -> %v", got)
	}
	_ = fmt.Sprintf
}
