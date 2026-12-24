package loomy

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// escapeValue 按 RFC3986 转义（encodeURIComponent + !'()*），与官方客户端签名一致。
func escapeValue(value string) string {
	out := url.QueryEscape(value)
	out = strings.ReplaceAll(out, "+", "%20")
	out = strings.ReplaceAll(out, "!", "%21")
	out = strings.ReplaceAll(out, "'", "%27")
	out = strings.ReplaceAll(out, "(", "%28")
	out = strings.ReplaceAll(out, ")", "%29")
	out = strings.ReplaceAll(out, "*", "%2A")
	out = strings.ReplaceAll(out, "%7E", "~")
	return out
}

// escapedPath 逐段转义路径（保留 /）。
func escapedPath(path string) string {
	p := path
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if seg != "" {
			segs[i] = escapeValue(seg)
		}
	}
	return strings.Join(segs, "/")
}

// contentMD5 返回 base64(md5(body))，空 body 返回空串。
func contentMD5(body string) string {
	if body == "" {
		return ""
	}
	sum := md5.Sum([]byte(body))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// stringToSign 生成账号服务的九行待签串（后两行为空行）。
func stringToSign(method, path, body, date, nonce string) string {
	return strings.Join([]string{
		strings.ToUpper(method),
		escapedPath(path),
		"",
		contentMD5(body),
		"application/json",
		date,
		nonce,
		"",
		"",
	}, "\n")
}

// accountHeaders 生成账号服务请求头（HMAC-SHA1 签名）。
func accountHeaders(method, path, body string) map[string]string {
	date := time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	nonce := randomUUID()
	mac := hmac.New(sha1.New, []byte(DefaultAKSecret))
	mac.Write([]byte(stringToSign(method, path, body, date, nonce)))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	headers := map[string]string{
		"Authorization": "account " + DefaultAKID + ":" + sig,
		"Date":          date,
		"Nonce":         nonce,
		"Content-Type":  "application/json",
	}
	if body != "" {
		headers["Content-MD5"] = contentMD5(body)
	}
	return headers
}

// gatewayHeaders 生成模型网关请求头（四个必需头 + 追踪头）。
func gatewayHeaders(session, purpose string) map[string]string {
	if purpose == "" {
		purpose = "chat.message"
	}
	return map[string]string{
		"Authorization":           "Bearer " + session,
		"token":                   session,
		"traceparent":             "00-" + RandomHex(16) + "-" + RandomHex(8) + "-01",
		"loomy-version":           LoomyVersion,
		"X-Loomy-Request-Purpose": purpose,
		"Content-Type":            "application/json",
		"Accept":                  "application/json",
	}
}

// accountBase 构造账号服务请求信封的公共 base 字段。
func accountBase() map[string]any {
	return map[string]any{
		"appid":   AppID,
		"modelid": "Web",
		"version": "1.0.0",
		"devid":   "web",
		"ua":      ClientUA,
		"traceid": RandomHex(16),
	}
}

// dumps 以紧凑 JSON 编码。
func dumps(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// encryptPassword 使用账号服务下发的 RSA 公钥加密密码（PKCS#1 v1.5 填充）。
func encryptPassword(pubkeyB64, plaintext string) (string, error) {
	der, err := base64.StdEncoding.DecodeString(pubkeyB64)
	if err != nil {
		if der, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(pubkeyB64, "=")); err != nil {
			return "", fmt.Errorf("公钥 base64 无法解析: %w", err)
		}
	}
	pub, err := parseRSAPublicKeyDER(der)
	if err != nil {
		return "", err
	}
	out, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(plaintext))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

// parseRSAPublicKeyDER 解析 PKCS#1 RSAPublicKey 或 SubjectPublicKeyInfo DER。
func parseRSAPublicKeyDER(der []byte) (*rsa.PublicKey, error) {
	if key, err := x509.ParsePKCS1PublicKey(der); err == nil {
		return key, nil
	}
	if pub, err := x509.ParsePKIXPublicKey(der); err == nil {
		if rsaPub, ok := pub.(*rsa.PublicKey); ok {
			return rsaPub, nil
		}
	}
	// 兜底：手工解析 DER SEQUENCE(SEQUENCE alg, BIT STRING SEQUENCE(n, e))
	if n, e, err := parseDERNumbers(der); err == nil {
		return &rsa.PublicKey{N: n, E: e}, nil
	}
	// 也可能是 PEM 文本
	if block, _ := pem.Decode(der); block != nil {
		if key, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
			return key, nil
		}
	}
	return nil, fmt.Errorf("公钥格式无法解析")
}

// parseDERNumbers 手工解析 DER 中的 RSAPublicKey(n, e)。
func parseDERNumbers(der []byte) (*big.Int, int, error) {
	pos := 0
	read := func() (byte, []byte, error) {
		if pos >= len(der) {
			return 0, nil, fmt.Errorf("DER 数据不足")
		}
		tag := der[pos]
		pos++
		if pos >= len(der) {
			return 0, nil, fmt.Errorf("DER 数据不足")
		}
		length := int(der[pos])
		pos++
		if length&0x80 != 0 {
			n := length & 0x7f
			if pos+n > len(der) {
				return 0, nil, fmt.Errorf("DER 长度越界")
			}
			length = 0
			for i := 0; i < n; i++ {
				length = length<<8 | int(der[pos+i])
			}
			pos += n
		}
		if pos+length > len(der) {
			return 0, nil, fmt.Errorf("DER 长度越界")
		}
		body := der[pos : pos+length]
		pos += length
		return tag, body, nil
	}
	if tag, _, err := read(); err != nil || tag != 0x30 {
		return nil, 0, fmt.Errorf("不是 DER SEQUENCE")
	}
	tag, body, err := read()
	if err != nil {
		return nil, 0, err
	}
	if tag == 0x30 {
		// SubjectPublicKeyInfo: 跳过算法标识，再读 BIT STRING
		tag, bitBody, err := read()
		if err != nil || tag != 0x03 || len(bitBody) == 0 {
			return nil, 0, fmt.Errorf("缺少 BIT STRING")
		}
		inner := bitBody[1:]
		subPos := pos
		pos = 0
		der = inner
		if tag, _, err := read(); err != nil || tag != 0x30 {
			pos = subPos
			return nil, 0, fmt.Errorf("缺少 RSAPublicKey")
		}
		n, e, err := readRSANums(read)
		pos = subPos
		return n, e, err
	}
	// PKCS#1 直接是 SEQUENCE(INTEGER n, INTEGER e)
	pos = 0
	der = body
	// body 是外层第一个 SEQUENCE 的内容
	return readRSANumsFromBytes(body)
}

// readRSANums 从当前 der 读两个 INTEGER。
func readRSANums(read func() (byte, []byte, error)) (*big.Int, int, error) {
	tag, b1, err := read()
	if err != nil || tag != 0x02 {
		return nil, 0, fmt.Errorf("缺少模数 INTEGER")
	}
	tag, b2, err := read()
	if err != nil || tag != 0x02 {
		return nil, 0, fmt.Errorf("缺少指数 INTEGER")
	}
	n := new(big.Int).SetBytes(b1)
	e := 0
	for _, b := range b2 {
		e = e<<8 | int(b)
	}
	return n, e, nil
}

// readRSANumsFromBytes 从一段 SEQUENCE 内容（两个 INTEGER）里读 n、e。
func readRSANumsFromBytes(buf []byte) (*big.Int, int, error) {
	pos := 0
	next := func() (byte, []byte, error) {
		if pos >= len(buf) {
			return 0, nil, fmt.Errorf("DER 数据不足")
		}
		tag := buf[pos]
		pos++
		if pos >= len(buf) {
			return 0, nil, fmt.Errorf("DER 数据不足")
		}
		length := int(buf[pos])
		pos++
		if length&0x80 != 0 {
			n := length & 0x7f
			length = 0
			for i := 0; i < n && pos+i < len(buf); i++ {
				length = length<<8 | int(buf[pos+i])
			}
			pos += n
		}
		if pos+length > len(buf) {
			return 0, nil, fmt.Errorf("DER 长度越界")
		}
		b := buf[pos : pos+length]
		pos += length
		return tag, b, nil
	}
	return readRSANums(next)
}

// prefer 返回第一个非空字符串。
func prefer(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// atoi64 安全转 int64。
func atoi64(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int64:
		return t
	case int:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

// atof 安全转 *float64。
func atof(v any) *float64 {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case float64:
		return &t
	case int64:
		f := float64(t)
		return &f
	case int:
		f := float64(t)
		return &f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err == nil {
			return &f
		}
	}
	return nil
}

// constantEqual 常量时间比较字符串。
func constantEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
