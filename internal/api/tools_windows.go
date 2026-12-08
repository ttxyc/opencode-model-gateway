//go:build windows

package api

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/ttxyc/opencode-model-gateway/internal/modelscope"
)

const (
	msLoginTask = "Tools-ModelScope-Login"
)

type toolUser struct {
	User string `json:"user"`
	SID  string `json:"sid"`
	Name string `json:"name"`
	Err  string `json:"error"`
}

func powershellExe() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
}

func hideWindow(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

func runPowerShell(script string) ([]byte, error) {
	cmd := hideWindow(exec.Command(powershellExe(), "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script))
	return cmd.CombinedOutput()
}

func interactiveUser() (toolUser, error) {
	script := `
$u = ''
try { $p = Get-Process explorer -IncludeUserName -ErrorAction SilentlyContinue | Select-Object -First 1; if ($p) { $u = $p.UserName } } catch {}
if (-not $u) { try { $u = (Get-CimInstance Win32_ComputerSystem -ErrorAction Stop).UserName } catch {} }
if (-not $u) { '{"error":"no interactive user"}'; exit 0 }
try {
  $sid = (New-Object Security.Principal.NTAccount($u)).Translate([Security.Principal.SecurityIdentifier]).Value
} catch { '{"error":"cannot resolve user SID"}'; exit 0 }
$name = ($u -split '\\')[-1]
[pscustomobject]@{user=$u;sid=$sid;name=$name} | ConvertTo-Json -Compress
`
	out, err := runPowerShell(script)
	if err != nil {
		return toolUser{}, fmt.Errorf("detect interactive user: %w: %s", err, strings.TrimSpace(string(out)))
	}
	raw := extractJSONObject(string(out))
	var u toolUser
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		return toolUser{}, fmt.Errorf("detect interactive user: invalid output %q", strings.TrimSpace(string(out)))
	}
	if u.Err != "" || u.SID == "" || u.Name == "" {
		msg := u.Err
		if msg == "" {
			msg = "没有检测到已登录的 Windows 用户"
		}
		return toolUser{}, errors.New(msg)
	}
	return u, nil
}

func extractJSONObject(s string) string {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i >= 0 && j > i {
		return s[i : j+1]
	}
	return strings.TrimSpace(s)
}

func registerTask(name, command, arguments, sid string) error {
	// Always recreate with /F: the ModelScope login helper passes a new result
	// path/account on every run, so reusing an old task definition would run
	// stale arguments.
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.3" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Author>opencode-model-gateway</Author><URI>\%s</URI></RegistrationInfo>
  <Principals><Principal id="Author"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT1H</ExecutionTimeLimit>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <StartWhenAvailable>true</StartWhenAvailable>
    <UseUnifiedSchedulingEngine>true</UseUnifiedSchedulingEngine>
  </Settings>
  <Triggers><CalendarTrigger><StartBoundary>2037-01-01T00:00:00</StartBoundary><Enabled>false</Enabled><ScheduleByDay><DaysInterval>1</DaysInterval></ScheduleByDay></CalendarTrigger></Triggers>
  <Actions Context="Author"><Exec><Command>%s</Command><Arguments>%s</Arguments></Exec></Actions>
</Task>
`, html.EscapeString(name), html.EscapeString(sid), html.EscapeString(command), html.EscapeString(arguments))
	tmp, err := os.CreateTemp("", "gateway-tools-task-*.xml")
	if err != nil {
		return err
	}
	path := tmp.Name()
	_, _ = tmp.Write(utf16LEWithBOM(xml))
	_ = tmp.Close()
	defer os.Remove(path)
	out, err := hideWindow(exec.Command("schtasks.exe", "/Create", "/TN", name, "/XML", path, "/F")).CombinedOutput()
	if err != nil {
		return fmt.Errorf("create task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func utf16LEWithBOM(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2+2*len(u))
	b[0], b[1] = 0xFF, 0xFE
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2+i*2:], c)
	}
	return b
}

func triggerTask(name string) error {
	out, err := hideWindow(exec.Command("schtasks.exe", "/Run", "/TN", name)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("start task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Server) setupModelScopeLogin() {
	if s.ms == nil {
		return
	}
	s.ms.SetLoginFunc(func(ctx context.Context, acc modelscope.Account) (string, error) {
		return s.modelScopeLogin(ctx, acc)
	})
}

func safeProfileName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "account"
	}
	return b.String()
}

func quoteTaskArg(v string) string {
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \t\"") {
		return `"` + strings.ReplaceAll(v, `"`, `\"`) + `"`
	}
	return v
}

func (s *Server) modelScopeLogin(ctx context.Context, acc modelscope.Account) (string, error) {
	u, err := interactiveUser()
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resultPath := filepath.Join(`C:\Users`, u.Name, `AppData\Local\Temp`, fmt.Sprintf("opencode-ms-login-%d.json", time.Now().UnixNano()))
	profileName := acc.MsName
	if profileName == "" {
		profileName = acc.Name
	}
	profile := filepath.Join(`C:\Users`, u.Name, `AppData\Local\opencode-model-gateway\login-profile`, "modelscope-"+safeProfileName(profileName))
	passPath := filepath.Join(`C:\Users`, u.Name, `AppData\Local\Temp`, fmt.Sprintf("opencode-ms-pass-%d.txt", time.Now().UnixNano()))
	_ = os.Remove(resultPath)
	if acc.Password != "" {
		if err := os.WriteFile(passPath, []byte(acc.Password), 0o600); err != nil {
			return "", fmt.Errorf("写入临时密码文件失败: %w", err)
		}
		defer os.Remove(passPath)
	}
	username := acc.MsName
	if username == "" {
		username = acc.Name
	}
	argsList := []string{
		"--login-helper",
		"--provider=modelscope",
		"--account=" + quoteTaskArg(acc.Name),
		"--ms-name=" + quoteTaskArg(acc.MsName),
		"--username=" + quoteTaskArg(username),
		"--login-url=" + quoteTaskArg("https://www.modelscope.cn/login"),
		"--result=" + quoteTaskArg(resultPath),
		"--profile=" + quoteTaskArg(profile),
	}
	if acc.Password != "" {
		argsList = append(argsList, "--password-file="+quoteTaskArg(passPath))
	}
	args := strings.Join(argsList, " ")
	if err := registerTask(msLoginTask, exe, args, u.SID); err != nil {
		return "", err
	}
	if err := triggerTask(msLoginTask); err != nil {
		return "", err
	}
	deadline := time.Now().Add(6 * time.Minute)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		if b, err := os.ReadFile(resultPath); err == nil {
			var res struct {
				OK        bool   `json:"ok"`
				LoginName string `json:"loginName"`
				Cookie    string `json:"cookie"`
				Error     string `json:"error"`
			}
			if json.Unmarshal(b, &res) == nil {
				_ = os.Remove(resultPath)
				if !res.OK {
					if res.Error == "" {
						res.Error = "登录失败"
					}
					return "", errors.New(res.Error)
				}
				if res.Cookie == "" {
					return "", errors.New("登录助手没有返回 Cookie")
				}
				return res.Cookie, nil
			}
		}
		time.Sleep(2 * time.Second)
	}
	return "", errors.New("等待浏览器登录超时")
}
