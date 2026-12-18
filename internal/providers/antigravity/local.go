package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

const rpcService = "/exa.language_server_pb.LanguageServerService/"

const localTimeout = 5 * time.Second

// commandLookupTimeout 限制 ps 的等待时间。读不到命令行不能拖住 hub 发现。
const commandLookupTimeout = 300 * time.Millisecond

// 数值越大越优先。认不出的进程放在中间：不能把它当成 Gemini.app 降级，
// 否则命令行读取失败时又会落到 agy --hub。
const (
	hubPriorityGemini = iota
	hubPriorityUnknown
	hubPriorityAntigravity
)

var userStatusBody = []byte(`{"metadata":{"ideName":"antigravity","extensionName":"antigravity","locale":"en"}}`)

type hub struct {
	PID  int
	Port int
	CSRF string
}

type hubFile struct {
	PID           int    `json:"pid"`
	HTTPPort      int    `json:"httpPort"`
	LocalHTTPPort int    `json:"localHttpPort"`
	CSRF          string `json:"csrfToken"`
	CSRFAlt       string `json:"csrf_token"`
}

type rpcClient struct {
	http *http.Client
}

func loopbackClient() rpcClient {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil || !isLoopback(host) {
				return nil, fmt.Errorf("拒绝非回环地址")
			}
			return dialer.DialContext(ctx, network, addr)
		},
		DisableKeepAlives: true,
	}
	return rpcClient{http: &http.Client{Transport: tr, Timeout: localTimeout}}
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (p *Provider) localQuota(ctx context.Context, now time.Time) ([]providers.Section, error) {
	hubs := p.discoverHubs()
	if len(hubs) == 0 {
		return nil, nil
	}
	var last error
	var secrets []string
	for _, h := range hubs {
		if h.CSRF != "" {
			secrets = append(secrets, h.CSRF)
		}
		raw, err := p.rpc(ctx, h, "RetrieveUserQuotaSummary", []byte("{}"))
		if err != nil {
			last = err
			continue
		}
		secs, err := parseSummary(raw, now)
		if err != nil {
			last = err
			continue
		}
		if len(secs) > 0 {
			return secs, nil
		}
		raw, err = p.rpc(ctx, h, "GetUserStatus", userStatusBody)
		if err != nil {
			last = err
			continue
		}
		secs, err = parseUserStatus(raw, now)
		if err != nil {
			last = err
			continue
		}
		if len(secs) > 0 {
			return secs, nil
		}
	}
	if last == nil {
		return nil, nil
	}
	return nil, scrub(fmt.Errorf("本地 Antigravity 额度查询失败: %w", last), secrets...)
}

func (p *Provider) rpc(ctx context.Context, h hub, method string, body []byte) ([]byte, error) {
	if h.Port <= 0 || h.Port > 65535 {
		return nil, fmt.Errorf("无效的本地端口")
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d%s%s", h.Port, rpcService, method)
	reqCtx, cancel := context.WithTimeout(ctx, localTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Accept", "application/json")
	if h.CSRF != "" {
		req.Header.Set("x-codeium-csrf-token", h.CSRF)
	}
	client := p.local.http
	if client == nil {
		client = loopbackClient().http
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

type rankedHub struct {
	hub
	priority int
	modTime  time.Time
}

// discoverHubs 列出仍在运行的 hub。Antigravity.app（language_server）优先于
// Gemini.app 的 agy --hub；后者只在没有更高优先级的活 hub，或那些 hub 没有
// 返回额度时才被问到。同一优先级内，较新的 hub_*.json 排在前面。
func (p *Provider) discoverHubs() []hub {
	if p == nil || strings.TrimSpace(p.home) == "" {
		return nil
	}
	dir := filepath.Join(p.home, ".gemini", "antigravity", "daemon")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	priorityOf := map[int]int{}
	var ranked []rankedHub
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "hub_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		portText := strings.TrimSuffix(strings.TrimPrefix(name, "hub_"), ".json")
		if portText == "" {
			continue
		}
		if _, err := strconv.Atoi(portText); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
		f.Close()
		if err != nil || len(raw) == 0 {
			continue
		}
		var doc hubFile
		if json.Unmarshal(raw, &doc) != nil || doc.PID <= 0 || !p.processIsAlive(doc.PID) {
			continue
		}
		port := doc.HTTPPort
		if port <= 0 {
			port = doc.LocalHTTPPort
		}
		if port <= 0 || port > 65535 {
			continue
		}
		csrf := strings.TrimSpace(doc.CSRF)
		if csrf == "" {
			csrf = strings.TrimSpace(doc.CSRFAlt)
		}
		mod := time.Time{}
		if info, infoErr := entry.Info(); infoErr == nil {
			mod = info.ModTime()
		}
		ranked = append(ranked, rankedHub{
			hub:      hub{PID: doc.PID, Port: port, CSRF: csrf},
			priority: p.commandPriority(priorityOf, doc.PID),
			modTime:  mod,
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].priority != ranked[j].priority {
			return ranked[i].priority > ranked[j].priority
		}
		return ranked[i].modTime.After(ranked[j].modTime)
	})
	hubs := make([]hub, len(ranked))
	for i, item := range ranked {
		hubs[i] = item.hub
	}
	return hubs
}

func (p *Provider) processIsAlive(pid int) bool {
	if p != nil && p.pidAlive != nil {
		return p.pidAlive(pid)
	}
	return processAlive(pid)
}

func (p *Provider) processCommand(pid int) (string, error) {
	if p != nil && p.pidCommand != nil {
		return p.pidCommand(pid)
	}
	return readProcessCommand(pid)
}

// commandPriority 缓存同一 PID 的分类。读取失败或命令行为空时保持未知优先级，
// 不把 hub 丢掉。
func (p *Provider) commandPriority(cache map[int]int, pid int) int {
	if pri, ok := cache[pid]; ok {
		return pri
	}
	pri := hubPriorityUnknown
	if cmdline, err := p.processCommand(pid); err == nil {
		pri = classifyCommand(cmdline)
	}
	cache[pid] = pri
	return pri
}

// classifyCommand 区分 Antigravity.app 与 Gemini.app 的 agy --hub。
// 认不出时返回未知优先级，调用方仍会使用这个 hub。
func classifyCommand(command string) int {
	command = strings.TrimSpace(command)
	if command == "" {
		return hubPriorityUnknown
	}
	lower := strings.ToLower(command)
	base := commandBase(command)
	switch {
	case strings.Contains(lower, "antigravity.app") || base == "language_server":
		return hubPriorityAntigravity
	case strings.Contains(lower, "gemini.app") || agyHubCommand(command, base):
		return hubPriorityGemini
	default:
		return hubPriorityUnknown
	}
}

func agyHubCommand(command, base string) bool {
	if base != "agy" {
		return false
	}
	fields := strings.Fields(command)
	for _, arg := range fields[1:] {
		arg = strings.ToLower(arg)
		switch {
		case arg == "--hub", strings.HasPrefix(arg, "--hub="):
			return true
		case arg == "--hub-port", strings.HasPrefix(arg, "--hub-port="):
			return true
		}
	}
	return false
}

func commandBase(command string) string {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return ""
	}
	base := strings.TrimSuffix(filepath.Base(fields[0]), ".exe")
	return strings.ToLower(base)
}

// readProcessCommand 读取 pid 的命令行。只在 darwin 上调用 ps，并限制等待时间。
// 其它平台、无效 PID 或 ps 失败都返回错误；发现逻辑据此把 hub 留在未知优先级。
func readProcessCommand(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("invalid pid")
	}
	if runtime.GOOS != "darwin" {
		return "", errors.New("process command lookup is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandLookupTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-w", "-w", "-p", strconv.Itoa(pid), "-o", "command=")
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Stdin = nil
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return "", err
	}
	out := stdout.String()
	if len(out) > 64<<10 {
		out = out[:64<<10]
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", errors.New("empty process command")
	}
	return line, nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
