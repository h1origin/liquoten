package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

const rpcService = "/exa.language_server_pb.LanguageServerService/"

const localTimeout = 5 * time.Second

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
	hubs := discoverHubs(p.home)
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

func discoverHubs(home string) []hub {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	dir := filepath.Join(home, ".gemini", "antigravity", "daemon")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var hubs []hub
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
		if json.Unmarshal(raw, &doc) != nil || doc.PID <= 0 || !processAlive(doc.PID) {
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
		hubs = append(hubs, hub{PID: doc.PID, Port: port, CSRF: csrf})
	}
	return hubs
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
