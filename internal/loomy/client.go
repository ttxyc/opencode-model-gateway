package loomy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/logx"
)

// doJSON 发起一次非流式 HTTP 请求并读取响应体（最多 8MB）。
func (m *Manager) doJSON(ctx context.Context, method, endpoint string, headers map[string]string, body []byte, timeout time.Duration) (int, http.Header, []byte, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

// codeOf 提取响应里的业务码（字符串或数字）。
func codeOf(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	case int64:
		return fmt.Sprintf("%d", t)
	case int:
		return fmt.Sprintf("%d", t)
	}
	return ""
}

// parseAccountResponse 解析账号服务响应；code 非 000000 时返回带鉴权标记的错误。
func parseAccountResponse(path string, status int, raw []byte) (map[string]any, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		text := string(raw)
		if len(text) > 200 {
			text = text[:200]
		}
		return nil, &Error{Message: fmt.Sprintf("账号服务返回非 JSON (HTTP %d): %s", status, text), Code: fmt.Sprintf("HTTP_%d", status), Status: status}
	}
	code := prefer(codeOf(payload["code"]), codeOf(payload["errorCode"]))
	if code != "" && code != "000000" {
		desc := prefer(strOf(payload["desc"]), strOf(payload["message"]), code)
		expired := code == "020002" || code == "100002"
		return nil, &Error{Message: fmt.Sprintf("%s 失败: %s (code=%s)", path, desc, code), Code: code, Status: status, AuthExpired: expired}
	}
	if status >= 400 {
		return nil, &Error{Message: fmt.Sprintf("%s HTTP %d: %s", path, status, strOf(payload["message"])), Code: fmt.Sprintf("HTTP_%d", status), Status: status}
	}
	return payload, nil
}

// strOf 安全取字符串。
func strOf(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// mapOf 安全取 map。
func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

// payloadData 取 payload.data（不是对象时返回 payload 本身）。
func payloadData(payload map[string]any) map[string]any {
	if d := mapOf(payload["data"]); d != nil {
		return d
	}
	return payload
}

// accountCall 调用签名后的账号服务接口。
func (m *Manager) accountCall(ctx context.Context, path string, param map[string]any, includeBase bool) (map[string]any, error) {
	bodyObj := map[string]any{}
	if includeBase {
		bodyObj["base"] = accountBase()
	}
	if param != nil {
		bodyObj["param"] = param
	}
	body := dumps(bodyObj)
	status, _, raw, err := m.doJSON(ctx, http.MethodPost, strings.TrimRight(m.ep.AccountBase, "/")+path,
		accountHeaders("POST", path, body), []byte(body), 40*time.Second)
	if err != nil {
		return nil, &Error{Message: "网络请求失败: " + err.Error(), Code: "NETWORK"}
	}
	return parseAccountResponse(path, status, raw)
}

// parseGateway 解析模型网关响应；业务码异常或 HTTP >= 400 时报错。
func parseGateway(status int, raw []byte) (any, error) {
	text := string(raw)
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		limit := 300
		if len(text) < limit {
			limit = len(text)
		}
		return nil, &Error{Message: fmt.Sprintf("网关返回非 JSON (HTTP %d): %s", status, text[:limit]), Code: fmt.Sprintf("HTTP_%d", status), Status: status}
	}
	if obj, ok := parsed.(map[string]any); ok {
		code := codeOf(obj["code"])
		if code != "" && code != "000000" && code != "0" && code != "200" {
			desc := prefer(strOf(obj["desc"]), strOf(obj["message"]), code)
			expired := code == "020002" || code == "100002"
			msg := fmt.Sprintf("网关错误: %s (code=%s)", desc, code)
			if expired {
				msg += "；session 已失效，请重新登录"
			}
			return nil, &Error{Message: msg, Code: code, Status: status, AuthExpired: expired}
		}
	}
	if status >= 400 {
		expired := status == http.StatusUnauthorized || status == http.StatusForbidden
		msg := fmt.Sprintf("网关 HTTP %d: %s", status, truncate(strings.TrimSpace(text), 300))
		if expired {
			msg += "；session 已失效，请重新登录"
		}
		return nil, &Error{Message: msg, Code: fmt.Sprintf("HTTP_%d", status), Status: status, AuthExpired: expired}
	}
	return parsed, nil
}

// truncate 截断字符串。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// gatewayGet 带会话头调用模型网关 GET 接口。
func (m *Manager) gatewayGet(ctx context.Context, session, path, purpose string) (any, error) {
	headers := gatewayHeaders(session, purpose)
	status, _, raw, err := m.doJSON(ctx, http.MethodGet, strings.TrimRight(m.ep.ModelBase, "/")+path, headers, nil, 40*time.Second)
	if err != nil {
		return nil, &Error{Message: "网络请求失败: " + err.Error(), Code: "NETWORK"}
	}
	return parseGateway(status, raw)
}

// normalizePhone 规范化中国大陆手机号（去掉非数字与 86 前缀）。
func normalizePhone(raw string) (string, error) {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	phone := b.String()
	if strings.HasPrefix(phone, "86") && len(phone) == 13 {
		phone = phone[2:]
	}
	if len(phone) != 11 || !strings.HasPrefix(phone, "1") {
		return "", errors.New("手机号必须是 11 位中国大陆号码")
	}
	return phone, nil
}

// SendSMS 发送短信验证码并暂存 msgid。
func (m *Manager) SendSMS(ctx context.Context, rawPhone string) (string, error) {
	phone, err := normalizePhone(rawPhone)
	if err != nil {
		return "", err
	}
	payload, err := m.accountCall(ctx, "/login/phone/sendMsgCode", map[string]any{
		"ccode": "86", "phone": phone, "expire": 300,
	}, true)
	if err != nil {
		return "", err
	}
	msgid := strOf(payloadData(payload)["msgid"])
	m.smsMu.Lock()
	m.sms["default"] = smsPending{Phone: phone, MsgID: msgid, SentAt: time.Now()}
	m.smsMu.Unlock()
	m.logInfo("loomy_sms_sent", map[string]any{"phone": Mask(phone), "msgid": msgid})
	return msgid, nil
}

// PendingSMS 返回暂存的待验证手机号与 msgid。
func (m *Manager) PendingSMS() (string, string) {
	m.smsMu.Lock()
	defer m.smsMu.Unlock()
	p := m.sms["default"]
	return p.Phone, p.MsgID
}

// VerifySMS 用短信验证码完成登录并保存账号。
func (m *Manager) VerifySMS(ctx context.Context, phone, msgid, code string) (AccountView, error) {
	pendingPhone, pendingMsgID := m.PendingSMS()
	if strings.TrimSpace(phone) == "" {
		phone = pendingPhone
	}
	if strings.TrimSpace(msgid) == "" {
		msgid = pendingMsgID
	}
	if phone == "" || msgid == "" {
		return AccountView{}, errors.New("缺少手机号或 msgid，请先发送验证码")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return AccountView{}, errors.New("验证码不能为空")
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return AccountView{}, errors.New("验证码必须是数字")
		}
	}
	payload, err := m.accountCall(ctx, "/login/phone/checkCode", map[string]any{
		"ccode": "86", "phone": phone, "mcode": code, "msgid": msgid, "expire": SessionExpire,
	}, true)
	if err != nil {
		return AccountView{}, err
	}
	sess, err := extractSession(payload)
	if err != nil {
		return AccountView{}, err
	}
	if sess.Phone == "" {
		sess.Phone = phone
	}
	acc, err := m.saveSession(sess.Session, sess.UserID, sess.Phone, "sms")
	if err != nil {
		return AccountView{}, err
	}
	m.smsMu.Lock()
	delete(m.sms, "default")
	m.smsMu.Unlock()
	return viewOf(acc), nil
}

// PasswordLogin 用账号密码登录（密码用服务端下发的 RSA 公钥加密）。
func (m *Manager) PasswordLogin(ctx context.Context, loginid, password string) (AccountView, error) {
	loginid = strings.TrimSpace(loginid)
	if loginid == "" || password == "" {
		return AccountView{}, errors.New("需要账号和密码")
	}
	payload, err := m.accountCall(ctx, "/login/account/getPuKey", nil, true)
	if err != nil {
		return AccountView{}, err
	}
	data := payloadData(payload)
	pukey := strOf(data["pukey"])
	rcode := strOf(data["rcode"])
	if pukey == "" || rcode == "" {
		return AccountView{}, errors.New("getPuKey 没有返回 pukey/rcode")
	}
	encrypted, err := encryptPassword(pukey, password)
	if err != nil {
		return AccountView{}, err
	}
	result, err := m.accountCall(ctx, "/login/account/byPwd", map[string]any{
		"loginid": loginid, "password": encrypted, "rcode": rcode, "type": 1, "expire": SessionExpire,
	}, true)
	if err != nil {
		return AccountView{}, err
	}
	sess, err := extractSession(result)
	if err != nil {
		return AccountView{}, err
	}
	if sess.Phone == "" {
		sess.Phone = loginid
	}
	acc, err := m.saveSession(sess.Session, sess.UserID, sess.Phone, "password")
	if err != nil {
		return AccountView{}, err
	}
	return viewOf(acc), nil
}

// extractSession 从登录响应里提取 session/userid/phone。
func extractSession(payload map[string]any) (accountSession, error) {
	data := payloadData(payload)
	session := strOf(data["session"])
	if session == "" {
		return accountSession{}, errors.New("登录响应中没有 session: " + truncate(dumps(payload), 300))
	}
	return accountSession{
		Session: session,
		UserID:  prefer(strOf(data["userid"]), strOf(data["userId"])),
		Phone:   prefer(strOf(data["phone"]), strOf(data["loginid"])),
	}, nil
}

type accountSession struct {
	Session string
	UserID  string
	Phone   string
}

// saveSession 保存登录会话为账号并清空缓存。
func (m *Manager) saveSession(session, userid, phone, source string) (Account, error) {
	now := time.Now().Unix()
	id := accountID(userid, phone, session)
	label := prefer(phone, userid, Mask(session))
	acc := Account{
		ID: id, Label: label, Phone: phone, UserID: userid, Session: session,
		Source: source, ObtainedAt: now, ExpireAt: now + SessionExpire,
	}
	_, err := m.Upsert(acc)
	if err != nil {
		return Account{}, err
	}
	m.logInfo("loomy_account_saved", map[string]any{
		"id": id, "label": label, "source": source, "session": Mask(session),
	})
	return acc, nil
}

// ImportSession 校验并导入一个 Loomy session 字符串。
func (m *Manager) ImportSession(ctx context.Context, session string) (AccountView, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		return AccountView{}, errors.New("需要 session 字符串")
	}
	if _, err := m.FetchModels(ctx, session, true); err != nil {
		return AccountView{}, fmt.Errorf("session 校验失败: %w", err)
	}
	acc, err := m.saveSession(session, "", "", "imported")
	if err != nil {
		return AccountView{}, err
	}
	return viewOf(acc), nil
}

// ImportFromClient 扫描本机 Loomy 客户端数据目录里的 auth-session.json 并导入有效 session。
func (m *Manager) ImportFromClient(ctx context.Context, clientRoot string) (ImportResult, error) {
	var out ImportResult
	roots := make([]string, 0, 4)
	if strings.TrimSpace(clientRoot) != "" {
		roots = append(roots, clientRoot)
	} else {
		if runtime.GOOS != "windows" {
			return out, errors.New("从客户端导入仅支持 Windows（可指定客户端数据根目录）")
		}
		roots = append(roots, `C:\Users\Public\Loomy`)
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			roots = append(roots, filepath.Join(v, "Loomy"))
		}
		if v := os.Getenv("APPDATA"); v != "" {
			roots = append(roots, filepath.Join(v, "Loomy"))
		}
	}
	seen := map[string]bool{}
	for _, root := range roots {
		key := strings.ToLower(filepath.Clean(root))
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Files = append(out.Files, root)
		candidates := collectAuthSessionFiles(root)
		for _, path := range candidates {
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			sessions := extractSessionsFromFile(raw)
			for _, cand := range sessions {
				if _, err := m.FetchModels(ctx, cand.Session, true); err != nil {
					out.Skipped++
					continue
				}
				if _, err := m.saveSession(cand.Session, cand.UserID, cand.Phone, "client"); err != nil {
					out.Errors = append(out.Errors, path+"："+err.Error())
					continue
				}
				out.Imported++
				m.logInfo("loomy_client_import", map[string]any{
					"path": path, "session": Mask(cand.Session),
				})
				out.Accounts = m.Snapshot()
				return out, nil
			}
		}
	}
	out.Accounts = m.Snapshot()
	if out.Imported == 0 {
		return out, errors.New("未找到可用的 Loomy session，已检查: " + strings.Join(roots, ", "))
	}
	return out, nil
}

// collectAuthSessionFiles 在客户端根目录下查找 auth-session.json（最多 4 层）。
func collectAuthSessionFiles(root string) []string {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			rel, rerr := filepath.Rel(root, path)
			if rerr == nil && strings.Count(rel, string(os.PathSeparator)) >= 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(d.Name(), "auth-session.json") {
			out = append(out, path)
		}
		return nil
	})
	return out
}

// clientSessionCandidate 从 auth-session.json 内容里提取候选项。
type clientSessionCandidate struct {
	Session string
	UserID  string
	Phone   string
}

// extractSessionsFromFile 解析 auth-session.json，取出 session 候选值。
func extractSessionsFromFile(raw []byte) []clientSessionCandidate {
	var out []clientSessionCandidate
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		// 也允许纯文本 session
		s := strings.TrimSpace(string(raw))
		if len(s) > 30 {
			out = append(out, clientSessionCandidate{Session: s})
		}
		return out
	}
	switch t := parsed.(type) {
	case map[string]any:
		userid := prefer(strOf(t["userid"]), strOf(t["userId"]))
		phone := prefer(strOf(t["phone"]), strOf(t["loginid"]))
		for key, value := range t {
			if !strings.Contains(strings.ToLower(key), "session") {
				continue
			}
			if s, ok := value.(string); ok && len(s) > 30 {
				out = append(out, clientSessionCandidate{Session: s, UserID: userid, Phone: phone})
			}
		}
	case string:
		if len(t) > 30 {
			out = append(out, clientSessionCandidate{Session: t})
		}
	}
	return out
}

// FetchModels 读取上游实时模型清单（按 session 缓存 300 秒）。
func (m *Manager) FetchModels(ctx context.Context, session string, force bool) ([]ModelInfo, error) {
	if session == "" {
		return nil, errors.New("session 为空")
	}
	if !force {
		m.modelsMu.Lock()
		if entry, ok := m.modelsCache[session]; ok && time.Since(entry.At) < 300*time.Second {
			models := append([]ModelInfo(nil), entry.Models...)
			m.modelsMu.Unlock()
			return models, nil
		}
		m.modelsMu.Unlock()
	}
	payload, err := m.gatewayGet(ctx, session, "/models", "chat.message")
	if err != nil {
		return nil, err
	}
	list := extractModelList(payload)
	if list == nil {
		return nil, errors.New("模型清单结构异常: " + truncate(dumps(payload), 300))
	}
	models := make([]ModelInfo, 0, len(list))
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok {
			if mi, ok := modelInfoFromMap(m); ok {
				models = append(models, mi)
			}
		}
	}
	m.modelsMu.Lock()
	m.modelsCache[session] = modelsCacheEntry{At: time.Now(), Models: models}
	m.modelsMu.Unlock()
	return models, nil
}

// extractModelList 从网关响应里提取模型数组（data 可能是数组或 {data: 数组}）。
func extractModelList(payload any) []any {
	if obj, ok := payload.(map[string]any); ok {
		data := obj["data"]
		if list, ok := data.([]any); ok {
			return list
		}
		if sub, ok := data.(map[string]any); ok {
			if list, ok := sub["data"].([]any); ok {
				return list
			}
		}
		if list, ok := obj["models"].([]any); ok {
			return list
		}
	}
	if list, ok := payload.([]any); ok {
		return list
	}
	return nil
}

// modelInfoFromMap 把上游模型对象转成 ModelInfo。
func modelInfoFromMap(m map[string]any) (ModelInfo, bool) {
	id := strOf(m["id"])
	if id == "" {
		return ModelInfo{}, false
	}
	mi := ModelInfo{
		ID:                     id,
		Name:                   strOf(m["name"]),
		Type:                   strOf(m["type"]),
		ContextLength:          atoi64(m["context_length"]),
		MaxOutputTokens:        atoi64(m["max_output_tokens"]),
		DefaultReasoningEffort: strOf(m["default_reasoning_effort"]),
	}
	if caps := mapOf(m["capabilities"]); caps != nil {
		mi.Capabilities = caps
		if mods, ok := stringList(caps["input_modalities"]); ok {
			mi.InputModalities = mods
		}
		if mods, ok := stringList(caps["output_modalities"]); ok {
			mi.OutputModalities = mods
		}
	}
	if list, ok := stringList(m["reasoning_efforts"]); ok {
		mi.ReasoningEfforts = list
	}
	return mi, true
}

// stringList 转换字符串数组。
func stringList(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return append([]string(nil), ss...), true
		}
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

// IsChatModel 判断模型是否为可对话的文本模型（排除生图/视频等媒体模型）。
func IsChatModel(m ModelInfo) bool {
	if m.Type != "" && !strings.EqualFold(m.Type, "chat") {
		return false
	}
	for _, mod := range m.OutputModalities {
		lm := strings.ToLower(strings.TrimSpace(mod))
		if lm == "image" || lm == "video" || lm == "audio" {
			return false
		}
	}
	mid := strings.ToLower(m.ID)
	name := strings.ToLower(m.Name)
	for _, key := range []string{"image", "seedream", "seedance", "hy-image"} {
		if strings.Contains(mid, key) || strings.Contains(name, key) {
			return false
		}
	}
	return true
}

// FindModel 在模型清单里按 id/name 精确或唯一模糊匹配。
func FindModel(models []ModelInfo, requested string) (ModelInfo, bool) {
	for _, m := range models {
		if m.ID == requested {
			return m, true
		}
	}
	lower := strings.ToLower(requested)
	var exact []ModelInfo
	for _, m := range models {
		if strings.ToLower(m.ID) == lower || strings.ToLower(m.Name) == lower {
			exact = append(exact, m)
		}
	}
	if len(exact) == 1 {
		return exact[0], true
	}
	var partial []ModelInfo
	for _, m := range models {
		if strings.Contains(strings.ToLower(m.ID), lower) || strings.Contains(strings.ToLower(m.Name), lower) {
			partial = append(partial, m)
		}
	}
	if len(partial) == 1 {
		return partial[0], true
	}
	return ModelInfo{}, false
}

// FetchPoints 读取积分台账（按 session 缓存 120 秒），返回永久/每日/可用积分。
func (m *Manager) FetchPoints(ctx context.Context, session string, force bool) (PointsInfo, error) {
	if session == "" {
		return PointsInfo{}, errors.New("session 为空")
	}
	if !force {
		m.pointsMu.Lock()
		if entry, ok := m.pointsCache[session]; ok && time.Since(entry.At) < 120*time.Second {
			m.pointsMu.Unlock()
			return entry.Points, nil
		}
		m.pointsMu.Unlock()
	}
	urls := m.ep.PointsURLs
	if len(urls) == 0 {
		urls = []string{strings.TrimRight(m.ep.ModelBase, "/") + "/points/records"}
	}
	var lastErr error
	for _, u := range urls {
		headers := gatewayHeaders(session, "chat.message")
		status, _, raw, err := m.doJSON(ctx, http.MethodGet, u, headers, nil, 40*time.Second)
		if err != nil {
			lastErr = &Error{Message: "网络请求失败: " + err.Error(), Code: "NETWORK"}
			continue
		}
		payload, err := parseGateway(status, raw)
		if err != nil {
			lastErr = err
			continue
		}
		obj := mapOf(payload)
		if obj == nil {
			continue
		}
		data := mapOf(obj["data"])
		if data == nil {
			data = obj
		}
		pi := PointsInfo{
			Balance:      atof(data["balance"]),
			DailyBalance: atof(data["dailyBalance"]),
		}
		pi.AvailableBalance = atof(data["availableBalance"])
		if pi.AvailableBalance == nil && (pi.Balance != nil || pi.DailyBalance != nil) {
			var sum float64
			if pi.Balance != nil {
				sum += *pi.Balance
			}
			if pi.DailyBalance != nil {
				sum += *pi.DailyBalance
			}
			pi.AvailableBalance = &sum
		}
		if pi.Balance == nil && pi.AvailableBalance == nil {
			continue
		}
		m.pointsMu.Lock()
		m.pointsCache[session] = pointsCacheEntry{At: time.Now(), Points: pi}
		m.pointsMu.Unlock()
		return pi, nil
	}
	if lastErr == nil {
		lastErr = errors.New("无法读取积分")
	}
	return PointsInfo{}, lastErr
}

// FetchCredits 汇总所有账号的积分（管理页和 /p/loomy/v1/credits 使用）。
func (m *Manager) FetchCredits(ctx context.Context) CreditsResult {
	accounts := m.Accounts()
	result := CreditsResult{Region: Region}
	if len(accounts) == 0 {
		result.Error = "没有可用的 Loomy 账号"
		return result
	}
	var sum float64
	success := 0
	for _, acc := range accounts {
		ca := CreditAccount{ID: acc.ID, Label: acc.Label, Phone: acc.Phone, Region: Region}
		pi, err := m.FetchPoints(ctx, acc.Session, false)
		if err != nil {
			ca.Error = err.Error()
			result.Accounts = append(result.Accounts, ca)
			if IsAuthExpired(err) {
				m.Report(acc.ID, "invalid", "session 已失效，请重新登录", 0)
			}
			continue
		}
		ca.Credits = pi.AvailableBalance
		ca.Balance = pi.Balance
		ca.Daily = pi.DailyBalance
		result.Accounts = append(result.Accounts, ca)
		success++
		if ca.Credits != nil {
			sum += *ca.Credits
		}
	}
	if success == 0 {
		result.Error = "所有 Loomy 账号积分查询失败"
	} else {
		total := round2(sum)
		result.Total = &total
	}
	return result
}

// round2 保留两位小数。
func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// UpstreamMessage 从上游错误响应里提取可读消息。
func UpstreamMessage(status int, body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		if e, ok := obj["error"].(map[string]any); ok {
			if msg := prefer(strOf(e["message"]), strOf(e["desc"])); msg != "" {
				return msg
			}
		}
		if msg := prefer(strOf(obj["message"]), strOf(obj["desc"])); msg != "" {
			return msg
		}
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return logx.Redact(truncate(text, 300), 300)
}

// NextDay4AM 返回下一个本地 04:00 的时间戳毫秒（每日额度重置窗口）。
func NextDay4AM(now time.Time) int64 {
	loc := now.Location()
	n := now
	if now.Hour() < 4 {
		n = time.Date(now.Year(), now.Month(), now.Day(), 4, 0, 0, 0, loc)
	} else {
		n = time.Date(now.Year(), now.Month(), now.Day()+1, 4, 0, 0, 0, loc)
	}
	return n.UnixMilli()
}
