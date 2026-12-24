package loomy

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"
)

// PostChat 用指定 session 向上游模型网关发起 /chat/completions 请求。
// 返回的响应体由调用方负责关闭；流式（SSE）请求直接返回原始响应以便透传。
func (m *Manager) PostChat(ctx context.Context, session string, body []byte) (*http.Response, error) {
	headers := gatewayHeaders(session, "chat.message")
	if bytes.Contains(body, []byte(`"stream":true`)) {
		headers["Accept"] = "text/event-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(m.ep.ModelBase, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// 聊天可能持续几分钟，不能套 40 秒级的普通超时；由外部 ctx 控总时长。
	return m.client.Do(req)
}

// noTimeoutClient 不直接使用：保留一个时间常量引用，便于将来调整。
var _ = time.Minute
