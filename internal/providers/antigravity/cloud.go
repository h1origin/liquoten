package antigravity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

const (
	dailyCloudCode = "https://daily-cloudcode-pa.googleapis.com"
	prodCloudCode  = "https://cloudcode-pa.googleapis.com"

	keychainService = "gemini"
	keychainAccount = "antigravity"
	keyringPrefix   = "go-keyring-base64:"
)

var (
	errNoLogin  = errors.New("没有 Antigravity 登录凭据，请先打开 Antigravity 或运行 agy 登录")
	errExpired  = errors.New("Antigravity 登录已过期，请打开 Antigravity 或运行 agy 重新登录")
	errNoGemini = errors.New("没有 Gemini 额度数据")
	errAuth     = errors.New("unauthorized")
)

type cloudClient struct {
	http    *http.Client
	timeout time.Duration
}

func (c cloudClient) do(ctx context.Context, endpoint, token string, body any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", clientUserAgent())
	client := c.http
	if client == nil {
		client = &http.Client{Timeout: timeout, CheckRedirect: refuseRedirect}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, statusError(resp.StatusCode, raw)
	}
	return raw, nil
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func clientUserAgent() string {
	osType := runtime.GOOS
	switch osType {
	case "darwin", "linux", "windows":
	default:
		osType = "linux"
	}
	arch := runtime.GOARCH
	switch arch {
	case "amd64", "arm64", "386":
	default:
		arch = "amd64"
	}
	return fmt.Sprintf("antigravity/2.38.0 (aidev_client; os_type=%s; arch=%s)", osType, arch)
}

func (p *Provider) queryCloud(ctx context.Context, token string) ([]providers.Section, error) {
	project, loadErr := p.lookupProject(ctx, token)
	if errors.Is(loadErr, errAuth) {
		return nil, loadErr
	}
	secs, sumErr := p.lookupSummary(ctx, token, project)
	if sumErr == nil && len(secs) > 0 {
		return secs, nil
	}
	if errors.Is(sumErr, errAuth) {
		return nil, sumErr
	}
	if sumErr != nil {
		return nil, sumErr
	}
	if loadErr != nil {
		return nil, loadErr
	}
	return nil, errors.New("额度响应里没有窗口数据")
}

func (p *Provider) lookupProject(ctx context.Context, token string) (string, error) {
	body := map[string]any{"metadata": map[string]string{"ideType": "ANTIGRAVITY"}}
	var last error
	for _, base := range p.baseURLs {
		raw, err := p.cloud.do(ctx, strings.TrimRight(base, "/")+"/v1internal:loadCodeAssist", token, body)
		if errors.Is(err, errAuth) {
			return "", err
		}
		if err != nil {
			last = err
			continue
		}
		if id := projectID(raw); id != "" {
			return id, nil
		}
		last = errors.New("loadCodeAssist 没有返回项目")
	}
	return "", last
}

func (p *Provider) lookupSummary(ctx context.Context, token, project string) ([]providers.Section, error) {
	var body any = map[string]any{}
	if project != "" {
		body = map[string]any{"project": project}
	}
	var last error
	for _, base := range p.baseURLs {
		raw, err := p.cloud.do(ctx, strings.TrimRight(base, "/")+"/v1internal:retrieveUserQuotaSummary", token, body)
		if errors.Is(err, errAuth) {
			return nil, err
		}
		if err != nil {
			last = err
			continue
		}
		secs, err := parseSummary(raw, p.now())
		if err != nil {
			last = err
			continue
		}
		if len(secs) > 0 {
			return secs, nil
		}
		last = errors.New("额度响应里没有窗口数据")
	}
	return nil, last
}

func projectID(raw []byte) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	if s, ok := asString(lookup(m, "cloudaicompanionProject", "cloudaicompanion_project")); ok && s != "" {
		return s
	}
	if resp, ok := lookup(m, "response"); ok {
		if nested, ok := resp.(map[string]any); ok {
			if s, ok := asString(lookup(nested, "cloudaicompanionProject", "cloudaicompanion_project")); ok {
				return s
			}
		}
	}
	return ""
}

func statusError(code int, body []byte) error {
	reason := allowlistedReason(body)
	if code == http.StatusUnauthorized {
		if reason == "" {
			return fmt.Errorf("HTTP %d: %w", code, errAuth)
		}
		return fmt.Errorf("HTTP %d %s: %w", code, reason, errAuth)
	}
	if reason == "" {
		return fmt.Errorf("HTTP %d", code)
	}
	return fmt.Errorf("HTTP %d %s", code, reason)
}

func allowlistedReason(body []byte) string {
	var wrap struct {
		Error struct {
			Status string `json:"status"`
		} `json:"error"`
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &wrap) != nil {
		return ""
	}
	status := wrap.Error.Status
	if status == "" {
		status = wrap.Status
	}
	switch status {
	case "UNAUTHENTICATED", "PERMISSION_DENIED", "SUBSCRIPTION_REQUIRED", "INVALID_ARGUMENT", "NOT_FOUND", "RESOURCE_EXHAUSTED", "UNAVAILABLE":
		return status
	default:
		return ""
	}
}

// readKeychain 读取 Antigravity / agy 写在 macOS 钥匙串里的访问令牌。
// 服务名 gemini、账户名 antigravity。不读取 ~/.gemini/oauth_creds.json。
func readKeychain() (string, time.Time, error) {
	if runtime.GOOS != "darwin" {
		return "", time.Time{}, errNoLogin
	}
	cmd := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", time.Time{}, errNoLogin
	}
	return parseLogin(stdout.String())
}

func parseLogin(raw string) (string, time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", time.Time{}, errNoLogin
	}
	payload := s
	if rest, ok := strings.CutPrefix(s, keyringPrefix); ok {
		dec, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			dec, err = base64.RawStdEncoding.DecodeString(rest)
		}
		if err != nil {
			return "", time.Time{}, errNoLogin
		}
		payload = string(dec)
	}
	token, exp, ok := tokenFromJSON([]byte(payload))
	if !ok || token == "" {
		return "", time.Time{}, errNoLogin
	}
	return token, exp, nil
}

func tokenFromJSON(raw []byte) (string, time.Time, bool) {
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return "", time.Time{}, false
	}
	m, ok := root.(map[string]any)
	if !ok {
		return "", time.Time{}, false
	}
	source := m
	if tok, ok := lookup(m, "token"); ok {
		if nested, ok := tok.(map[string]any); ok {
			source = nested
		}
	}
	token, ok := asString(lookup(source, "access_token", "accessToken"))
	if !ok || token == "" {
		return "", time.Time{}, false
	}
	var exp time.Time
	if v, ok := lookup(source, "expiry", "expires_at", "expiresAt"); ok {
		if t, ok := asTime(v); ok {
			exp = t
		}
	}
	return token, exp, true
}

func renewWithAgy(ctx context.Context) error {
	exe := findAgy()
	if exe == "" {
		return errors.New("未找到 agy")
	}
	// agy 在静默登录失败时会调用 open / xdg-open。续期只为了更新钥匙串，
	// 不能从菜单栏守护进程弹出浏览器。
	block, err := os.MkdirTemp("", "liquoten-agy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(block)
	stub := []byte("#!/bin/sh\nexit 1\n")
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(block, name), stub, 0o755); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "models")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(),
		"AGY_CLI_DISABLE_AUTO_UPDATE=true",
		"BROWSER="+filepath.Join(block, "xdg-open"),
		"PATH="+block+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	return cmd.Run()
}

func findAgy() string {
	if p, ok := os.LookupEnv("ANTIGRAVITY_CLI_PATH"); ok {
		if isExec(p) {
			return p
		}
		return ""
	}
	if p, err := exec.LookPath("agy"); err == nil {
		return p
	}
	home := userHome()
	for _, p := range []string{
		filepath.Join(home, ".gemini", "bin", "agy"),
		"/opt/homebrew/bin/agy",
		"/usr/local/bin/agy",
	} {
		if isExec(p) {
			return p
		}
	}
	return ""
}

func isExec(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func userHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}
