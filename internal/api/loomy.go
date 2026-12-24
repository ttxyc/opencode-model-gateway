package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ttxyc/opencode-model-gateway/internal/config"
	"github.com/ttxyc/opencode-model-gateway/internal/logx"
	"github.com/ttxyc/opencode-model-gateway/internal/loomy"
)

// loomyKeepaliveMinTokens 是非流式请求改用“流式调上游后再聚合”的 max_tokens 阈值：
// 上游对长时间无响应的非流式请求约 60 秒返回 504，流式则可以跑几分钟。
const loomyKeepaliveMinTokens = 1500

// handleLoomyChat 走独立的 Loomy 账号池通道：它不碰通用 key 池、余额探测和冷却状态。
func (s *Server) handleLoomyChat(w http.ResponseWriter, r *http.Request, requestID, providerID string, provider *config.Provider, model string, body []byte, rawQuery string) int {
	if s.loomy == nil {
		writeError(w, http.StatusInternalServerError, "Loomy 管理器未初始化", "gateway_error", "loomy_unavailable", requestID)
		return http.StatusInternalServerError
	}
	w.Header().Set("x-gateway-provider", providerID)
	if s.loomy.Count() == 0 {
		writeError(w, http.StatusServiceUnavailable, "尚未登录 Loomy 账号，请打开 /admin 的 Loomy 账号池登录或导入", "insufficient_quota", "loomy_no_account", requestID)
		return http.StatusServiceUnavailable
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON", "invalid_request_error", "invalid_json", requestID)
		return http.StatusBadRequest
	}
	// 空 messages 直接 400，不打上游、不罚账号。
	if msgs, _ := payload["messages"].([]any); len(msgs) == 0 {
		writeError(w, http.StatusBadRequest, "messages 不能为空", "invalid_request_error", "invalid_messages", requestID)
		return http.StatusBadRequest
	}
	// 显式不思考：上游 chat/completions 不认 reasoning_effort/enable_thinking，只认 /no_think 前缀。
	if loomyWantsNoThink(payload) {
		loomyPrefixNoThink(payload)
	}
	stream := false
	if v, ok := payload["stream"].(bool); ok {
		stream = v
	}
	// 非流式长任务：内部用流式调上游再聚合成非流式 JSON，避免上游 ~60s 504。
	aggregate := false
	if !stream {
		maxTokens := int64(0)
		if v, ok := payload["max_tokens"].(float64); ok {
			maxTokens = int64(v)
		}
		if v, ok := payload["max_completion_tokens"].(float64); ok && int64(v) > maxTokens {
			maxTokens = int64(v)
		}
		if maxTokens >= loomyKeepaliveMinTokens {
			aggregate = true
			payload["stream"] = true
		}
	}
	// 上游不认 chat_id/msg_id/turn_id/request_purpose 字段，清掉避免被当成未知参数。
	for _, key := range []string{"chat_id", "msg_id", "turn_id", "request_purpose"} {
		delete(payload, key)
	}
	payload["model"] = model
	forwardBody, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_json", requestID)
		return http.StatusBadRequest
	}

	start := time.Now()
	tried := map[string]bool{}
	maxAttempts := s.loomy.Count() + s.cfg.Limits.MaxRetries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxAttempts > 16 {
		maxAttempts = 16
	}
	lastKind := ""
	lastMessage := ""
	attempts := 0

	for attempts < maxAttempts {
		acc := s.loomy.Pick(tried)
		if acc == nil {
			break
		}
		tried[acc.ID] = true
		attempts++

		ctx := r.Context()
		var cancel context.CancelFunc
		if s.cfg.Limits.TotalTimeoutMS > 0 {
			ctx, cancel = context.WithTimeout(ctx, time.Duration(s.cfg.Limits.TotalTimeoutMS)*time.Millisecond)
		}
		resp, err := s.loomy.PostChat(ctx, acc.Session, forwardBody)
		if err != nil {
			if cancel != nil {
				cancel()
			}
			if r.Context().Err() != nil {
				s.log.Warn("client_aborted", map[string]any{"requestId": requestID, "provider": providerID})
				return 499
			}
			lastKind, lastMessage = "server", "Loomy 上游连接失败："+err.Error()
			s.log.Warn("loomy_upstream_error", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label,
				"message": logx.Redact(err.Error(), 300),
			})
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if aggregate {
				raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
				_ = resp.Body.Close()
				if cancel != nil {
					cancel()
				}
				if readErr != nil {
					lastKind, lastMessage = "server", "读取 Loomy 上游响应失败："+readErr.Error()
					continue
				}
				out := aggregateChatStream(raw)
				if len(out) == 0 {
					lastKind, lastMessage = "server", "Loomy 上游流式聚合失败"
					continue
				}
				w.Header().Set("content-type", "application/json; charset=utf-8")
				w.Header().Set("x-gateway-request-id", requestID)
				w.Header().Set("x-gateway-provider", providerID)
				w.Header().Set("x-gateway-attempts", fmt.Sprintf("%d", attempts))
				w.Header().Set("content-length", fmt.Sprintf("%d", len(out)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(out)
				s.requests.Add(1)
				s.log.Info("loomy_request_done", map[string]any{
					"requestId": requestID, "ok": true, "provider": providerID, "model": model,
					"account": acc.Label, "attempts": attempts, "aggregated": true,
					"ms": time.Since(start).Milliseconds(),
				})
				return http.StatusOK
			}
			status := s.relay(w, r, resp, providerID, requestID, attempts, true)
			if cancel != nil {
				cancel()
			}
			s.requests.Add(1)
			s.log.Info("loomy_request_done", map[string]any{
				"requestId": requestID, "ok": true, "provider": providerID, "model": model,
				"account": acc.Label, "attempts": attempts,
				"stream": strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream"),
				"ms":     time.Since(start).Milliseconds(),
			})
			return status
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		message := loomy.UpstreamMessage(resp.StatusCode, raw)
		lastMessage = message
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			lastKind = "auth"
			s.loomy.Report(acc.ID, "invalid", "Loomy 登录已失效："+message, 0)
			s.log.Warn("loomy_account_invalid", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label, "status": resp.StatusCode,
			})
		case http.StatusPaymentRequired:
			lastKind = "credit"
			cooldown := loomy.NextDay4AM(time.Now()) - time.Now().UnixMilli()
			s.loomy.Report(acc.ID, "exhausted", "Loomy 积分不足："+message, cooldown)
			s.log.Warn("loomy_account_exhausted", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label,
			})
		case http.StatusTooManyRequests:
			// 429 是模型服务繁忙（模型级），不罚账号；先换下一个账号试，全部试完再把 429 回给客户端。
			lastKind = "rate"
			s.log.Warn("loomy_rate_limited", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label,
				"message": logx.Redact(message, 200),
			})
		case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
			s.log.Warn("loomy_request_rejected", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label,
				"status": resp.StatusCode, "message": logx.Redact(message, 200),
			})
			writeError(w, resp.StatusCode, "Loomy 上游拒绝请求："+message, "invalid_request_error", "loomy_request_error", requestID)
			return resp.StatusCode
		default:
			lastKind = "server"
			if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
				lastKind = "server"
			}
			s.log.Warn("loomy_upstream_failed", map[string]any{
				"requestId": requestID, "provider": providerID, "account": acc.Label,
				"status": resp.StatusCode, "message": logx.Redact(message, 200),
			})
		}
	}

	if lastKind == "auth" || lastKind == "credit" {
		writeError(w, http.StatusServiceUnavailable, "Loomy 账号池暂不可用："+lastMessage, "insufficient_quota", "loomy_accounts_unavailable", requestID)
		return http.StatusServiceUnavailable
	}
	if lastKind == "rate" {
		writeError(w, http.StatusTooManyRequests, "Loomy 上游限流/繁忙："+lastMessage, "rate_limit_error", "loomy_rate_limited", requestID)
		return http.StatusTooManyRequests
	}
	if lastMessage == "" {
		writeError(w, http.StatusServiceUnavailable, "没有可用的 Loomy 账号", "insufficient_quota", "loomy_no_account", requestID)
		return http.StatusServiceUnavailable
	}
	writeError(w, http.StatusBadGateway, "Loomy 上游错误："+lastMessage, "upstream_error", "loomy_upstream_error", requestID)
	return http.StatusBadGateway
}

// loomyWantsNoThink 判断请求是否显式要求不思考。
func loomyWantsNoThink(payload map[string]any) bool {
	if v, ok := payload["reasoning_effort"].(string); ok && strings.EqualFold(strings.TrimSpace(v), "none") {
		return true
	}
	if v, ok := payload["enable_thinking"].(bool); ok && !v {
		return true
	}
	if kwargs, ok := payload["chat_template_kwargs"].(map[string]any); ok {
		if v, ok := kwargs["enable_thinking"].(bool); ok && !v {
			return true
		}
	}
	return false
}

// loomyPrefixNoThink 给第一条 string 内容的 user 消息加 /no_think 前缀。
func loomyPrefixNoThink(payload map[string]any) {
	msgs, _ := payload["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role != "user" {
			continue
		}
		content, ok := m["content"].(string)
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.TrimLeft(content, " \t\r\n"), "/no_think") {
			return
		}
		m["content"] = "/no_think " + content
		return
	}
}

// aggregateChatStream 把上游 SSE 流聚合成 OpenAI 非流式 chat.completion JSON。
func aggregateChatStream(raw []byte) []byte {
	type toolSlot struct {
		id   string
		typ  string
		name string
		args strings.Builder
	}
	var (
		id, model string
		created   int64
		content   strings.Builder
		reasoning strings.Builder
		finish    string
		usage     map[string]any
		tools     = map[int]*toolSlot{}
		toolOrder []int
	)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(data), &frame) != nil {
			continue
		}
		if s, ok := frame["id"].(string); ok && s != "" {
			id = s
		}
		if s, ok := frame["model"].(string); ok && s != "" {
			model = s
		}
		if n, ok := frame["created"].(float64); ok {
			created = int64(n)
		}
		if u, ok := frame["usage"].(map[string]any); ok && len(u) > 0 {
			usage = u
		}
		choices, _ := frame["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		if s, ok := choice["finish_reason"].(string); ok && s != "" {
			finish = s
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, ok := delta["content"].(string); ok {
			content.WriteString(s)
		}
		if s, ok := delta["reasoning_content"].(string); ok {
			reasoning.WriteString(s)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, rawTC := range tcs {
				tc, _ := rawTC.(map[string]any)
				if tc == nil {
					continue
				}
				idx := 0
				if n, ok := tc["index"].(float64); ok {
					idx = int(n)
				}
				slot := tools[idx]
				if slot == nil {
					slot = &toolSlot{}
					tools[idx] = slot
					toolOrder = append(toolOrder, idx)
				}
				if s, ok := tc["id"].(string); ok && s != "" {
					slot.id = s
				}
				if s, ok := tc["type"].(string); ok && s != "" {
					slot.typ = s
				}
				if fn, ok := tc["function"].(map[string]any); ok {
					if s, ok := fn["name"].(string); ok {
						slot.name += s
					}
					if s, ok := fn["arguments"].(string); ok {
						slot.args.WriteString(s)
					}
				}
			}
		}
	}
	if id == "" {
		id = "chatcmpl-" + loomy.RandomHex(6)
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolOrder) > 0 {
		sorted := make([]int, 0, len(toolOrder))
		sorted = append(sorted, toolOrder...)
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		calls := make([]any, 0, len(sorted))
		for _, idx := range sorted {
			slot := tools[idx]
			tid := slot.id
			if tid == "" {
				tid = fmt.Sprintf("call_%d", idx)
			}
			typ := slot.typ
			if typ == "" {
				typ = "function"
			}
			calls = append(calls, map[string]any{
				"id": tid, "type": typ,
				"function": map[string]any{"name": slot.name, "arguments": slot.args.String()},
			})
		}
		message["tool_calls"] = calls
		if content.Len() == 0 {
			message["content"] = nil
		}
	}
	if finish == "" {
		finish = "stop"
	}
	out := map[string]any{
		"id": id, "object": "chat.completion", "created": created, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": message, "logprobs": nil, "finish_reason": finish}},
		"usage":   usage,
	}
	b, _ := json.Marshal(out)
	return b
}

// handleLoomyCredits 是客户端鉴权（网关令牌）的积分接口，供 TUI 额度插件/脚本读取。
func (s *Server) handleLoomyCredits(w http.ResponseWriter, r *http.Request, requestID, providerID string) int {
	if s.loomy == nil {
		writeError(w, http.StatusServiceUnavailable, "Loomy 管理器未初始化", "gateway_error", "loomy_unavailable", requestID)
		return http.StatusServiceUnavailable
	}
	result := s.loomy.FetchCredits(r.Context())
	if len(result.Accounts) == 0 {
		writeError(w, http.StatusServiceUnavailable, "尚未登录 Loomy 账号", "insufficient_quota", "loomy_no_account", requestID)
		return http.StatusServiceUnavailable
	}
	if result.Total == nil && result.Error != "" {
		writeError(w, http.StatusBadGateway, result.Error, "upstream_error", "loomy_credits_failed", requestID)
		return http.StatusBadGateway
	}
	w.Header().Set("x-gateway-provider", providerID)
	writeJSON(w, http.StatusOK, result)
	return http.StatusOK
}

// handleAdminLoomy 处理管理页 Loomy 账号池的接口。
func (s *Server) handleAdminLoomy(w http.ResponseWriter, r *http.Request, requestID, path string) int {
	if s.loomy == nil {
		writeError(w, http.StatusServiceUnavailable, "Loomy 管理器未初始化", "gateway_error", "loomy_unavailable", requestID)
		return http.StatusServiceUnavailable
	}
	switch path {
	case "/admin/api/loomy/status":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "只支持 GET", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "accounts": s.loomy.Snapshot(), "counts": map[string]int{loomy.Region: s.loomy.Count()},
		})
		return http.StatusOK

	case "/admin/api/loomy/credits":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "只支持 GET", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		result := s.loomy.FetchCredits(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": result.Accounts, "total": result.Total, "error": result.Error})
		return http.StatusOK

	case "/admin/api/loomy/sms/send":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		msgid, err := s.loomy.SendSMS(r.Context(), strings.TrimSpace(body.Phone))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_sms_failed", requestID)
			return http.StatusBadRequest
		}
		phone, _ := s.loomy.PendingSMS()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msgid": msgid, "mask": loomy.Mask(phone)})
		return http.StatusOK

	case "/admin/api/loomy/sms/verify":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			Phone string `json:"phone"`
			MsgID string `json:"msgid"`
			Code  string `json:"code"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		acc, err := s.loomy.VerifySMS(r.Context(), strings.TrimSpace(body.Phone), strings.TrimSpace(body.MsgID), strings.TrimSpace(body.Code))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_login_failed", requestID)
			return http.StatusBadRequest
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc, "accounts": s.loomy.Snapshot()})
		return http.StatusOK

	case "/admin/api/loomy/password":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			LoginID  string `json:"loginid"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		acc, err := s.loomy.PasswordLogin(r.Context(), strings.TrimSpace(body.LoginID), body.Password)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_login_failed", requestID)
			return http.StatusBadRequest
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc, "accounts": s.loomy.Snapshot()})
		return http.StatusOK

	case "/admin/api/loomy/import-session":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			Session string `json:"session"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		acc, err := s.loomy.ImportSession(r.Context(), strings.TrimSpace(body.Session))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_import_failed", requestID)
			return http.StatusBadRequest
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acc, "accounts": s.loomy.Snapshot()})
		return http.StatusOK

	case "/admin/api/loomy/import-client":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			Root string `json:"root"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, "JSON 无效", "invalid_request_error", "invalid_json", requestID)
			return http.StatusBadRequest
		}
		res, err := s.loomy.ImportFromClient(r.Context(), strings.TrimSpace(body.Root))
		if err != nil && res.Imported == 0 {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_import_failed", requestID)
			return http.StatusBadRequest
		}
		res.Accounts = s.loomy.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res, "accounts": res.Accounts})
		return http.StatusOK

	case "/admin/api/loomy/import-workbuddy":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		res, err := s.loomy.ImportFromWorkBuddy(r.Context())
		if err != nil && res.Imported == 0 {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_import_failed", requestID)
			return http.StatusBadRequest
		}
		res.Accounts = s.loomy.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res, "accounts": res.Accounts})
		return http.StatusOK

	case "/admin/api/loomy/remove":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
			writeError(w, http.StatusBadRequest, "缺少 id", "invalid_request_error", "invalid_input", requestID)
			return http.StatusBadRequest
		}
		if err := s.loomy.Remove(strings.TrimSpace(body.ID)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_remove_failed", requestID)
			return http.StatusBadRequest
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": s.loomy.Snapshot()})
		return http.StatusOK

	case "/admin/api/loomy/reset":
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "只支持 POST", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		var body struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil || strings.TrimSpace(body.ID) == "" {
			writeError(w, http.StatusBadRequest, "缺少 id", "invalid_request_error", "invalid_input", requestID)
			return http.StatusBadRequest
		}
		if err := s.loomy.Reset(strings.TrimSpace(body.ID)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "loomy_reset_failed", requestID)
			return http.StatusBadRequest
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": s.loomy.Snapshot()})
		return http.StatusOK

	case "/admin/api/loomy/models":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "只支持 GET", "invalid_request_error", "method_not_allowed", requestID)
			return http.StatusMethodNotAllowed
		}
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeError(w, http.StatusBadRequest, "缺少 id", "invalid_request_error", "invalid_input", requestID)
			return http.StatusBadRequest
		}
		acc, ok := s.loomy.Find(id)
		if !ok {
			writeError(w, http.StatusBadRequest, "账号不存在", "invalid_request_error", "invalid_input", requestID)
			return http.StatusBadRequest
		}
		models, err := s.loomy.FetchModels(r.Context(), acc.Session, true)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error(), "upstream_error", "loomy_models_failed", requestID)
			return http.StatusBadGateway
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": models})
		return http.StatusOK
	}
	writeError(w, http.StatusNotFound, "未知 Loomy 管理接口", "invalid_request_error", "not_found", requestID)
	return http.StatusNotFound
}
