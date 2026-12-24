package loomy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// workbuddyImportRoots 返回 WorkBuddy 技能保存 Loomy session 的常见位置：
// 当前用户 home 与各 Windows 用户目录下的 .workbuddy/loomy/auth.json、.codebuddy/loomy/auth.json。
// 网关以 LocalSystem 运行时 USERPROFILE 指向 systemprofile，所以必须再扫 C:\Users\*。
func workbuddyImportRoots() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		key := strings.ToLower(p)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	// 允许用环境变量指定额外路径（方便测试/迁移）
	add(os.Getenv("LOOMY_WORKBUDDY_AUTH"))
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{".workbuddy", ".codebuddy"} {
			add(filepath.Join(home, name, "loomy", "auth.json"))
		}
	}
	if runtime.GOOS == "windows" {
		if up := os.Getenv("USERPROFILE"); up != "" {
			for _, name := range []string{".workbuddy", ".codebuddy"} {
				add(filepath.Join(up, name, "loomy", "auth.json"))
			}
		}
		if matches, err := filepath.Glob(`C:\Users\*\.workbuddy\loomy\auth.json`); err == nil {
			for _, p := range matches {
				add(p)
			}
		}
		if matches, err := filepath.Glob(`C:\Users\*\.codebuddy\loomy\auth.json`); err == nil {
			for _, p := range matches {
				add(p)
			}
		}
	}
	return out
}

// ImportFromWorkBuddy 读取 WorkBuddy「Loomy 模型助手」技能保存的 auth.json，
// 一次性把其中的 session 导入网关自己的账号池（之后不再依赖 WorkBuddy）。
func (m *Manager) ImportFromWorkBuddy(ctx context.Context) (ImportResult, error) {
	var out ImportResult
	for _, path := range workbuddyImportRoots() {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		out.Files = append(out.Files, path)
	}
	if len(out.Files) == 0 {
		out.Accounts = m.Snapshot()
		return out, errors.New("未找到 WorkBuddy Loomy 登录文件（~/.workbuddy/loomy/auth.json）")
	}
	for _, path := range out.Files {
		raw, err := os.ReadFile(path)
		if err != nil {
			out.Errors = append(out.Errors, path+"：读取失败（"+err.Error()+"）")
			continue
		}
		var doc struct {
			Session    string `json:"session"`
			UserID     string `json:"userid"`
			Phone      string `json:"phone"`
			LoginID    string `json:"loginid"`
			Source     string `json:"source"`
			ObtainedAt int64  `json:"obtained_at"`
			ExpireAt   int64  `json:"expire_at"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || strings.TrimSpace(doc.Session) == "" {
			out.Errors = append(out.Errors, path+"：没有可用的 session")
			out.Skipped++
			continue
		}
		// 先用上游 /models 校验 session，避免导入已失效的登录态
		if _, err := m.FetchModels(ctx, doc.Session, true); err != nil {
			out.Errors = append(out.Errors, path+"：session 校验失败（"+err.Error()+"）")
			out.Skipped++
			continue
		}
		phone := prefer(doc.Phone, doc.LoginID)
		acc := Account{
			ID: accountID(doc.UserID, phone, doc.Session), Label: prefer(phone, doc.UserID, Mask(doc.Session)),
			Phone: phone, UserID: doc.UserID, Session: doc.Session,
			Source: "workbuddy", ObtainedAt: doc.ObtainedAt, ExpireAt: doc.ExpireAt,
		}
		if acc.ObtainedAt == 0 {
			acc.ObtainedAt = nowUnix()
		}
		if acc.ExpireAt == 0 {
			acc.ExpireAt = acc.ObtainedAt + SessionExpire
		}
		if _, err := m.Upsert(acc); err != nil {
			out.Errors = append(out.Errors, path+"：保存失败（"+err.Error()+"）")
			continue
		}
		out.Imported++
		m.logInfo("loomy_workbuddy_import", map[string]any{
			"path": path, "account": acc.ID, "session": Mask(doc.Session),
		})
	}
	out.Accounts = m.Snapshot()
	if out.Imported == 0 {
		if len(out.Errors) > 0 {
			return out, errors.New("导入 WorkBuddy Loomy 登录态失败：" + out.Errors[len(out.Errors)-1])
		}
		return out, errors.New("未找到可用的 WorkBuddy Loomy 登录态")
	}
	return out, nil
}
