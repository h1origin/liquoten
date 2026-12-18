package antigravity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

const (
	cmdAntigravityApp = "/Applications/Antigravity.app/Contents/Resources/bin/language_server --override_ide_version 2.41.3"
	cmdGeminiAgyHub   = "/Applications/Gemini.app/Contents/Helpers/agy --hub --hub-port=55785 --app_data_dir=antigravity"
)

func TestClassifyCommand(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want int
	}{
		{name: "antigravity app language server", cmd: cmdAntigravityApp, want: hubPriorityAntigravity},
		{name: "language server outside the bundle", cmd: "/opt/bin/language_server --override_ide_version 2.41.3", want: hubPriorityAntigravity},
		{name: "gemini app agy hub", cmd: cmdGeminiAgyHub, want: hubPriorityGemini},
		{name: "standalone agy hub", cmd: "/usr/local/bin/agy --hub --hub-port=55785", want: hubPriorityGemini},
		{name: "agy hub-port flag", cmd: "agy --hub-port=55785", want: hubPriorityGemini},
		{name: "agy not running a hub", cmd: "/usr/local/bin/agy models", want: hubPriorityUnknown},
		{name: "empty", cmd: "  ", want: hubPriorityUnknown},
		{name: "unrelated process", cmd: "/bin/sleep 30", want: hubPriorityUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyCommand(tc.cmd); got != tc.want {
				t.Fatalf("priority = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLocalPrefersAntigravityHubOverNewerLowerPortGeminiHub(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 2)
	gemini := hubs[0]
	app := hubs[1]
	gemini.remaining = 1 // 100% full, the quota Gemini.app was showing
	app.remaining = 0.25
	writeRankedHub(t, home, gemini, 71001, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, app, 71002, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	stubHubProcesses(p, map[int]bool{71001: true, 71002: true}, map[int]string{
		71001: cmdGeminiAgyHub,
		71002: cmdAntigravityApp,
	}, nil)

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, app.remaining)
	if gemini.calls != 0 {
		t.Fatalf("gemini hub calls = %d", gemini.calls)
	}
	if app.calls == 0 {
		t.Fatal("antigravity hub was not contacted")
	}
}

func TestLocalPrefersNewestHubWithinSamePriority(t *testing.T) {
	home := t.TempDir()
	// Hubs are ordered by listening port. The newest hub file is the middle port.
	byPort := sortedQuotaHubs(t, 3)
	lowPort, midPort, highPort := byPort[0], byPort[1], byPort[2]
	lowPort.remaining = 0.25
	midPort.remaining = 0.5
	highPort.remaining = 0.75
	writeRankedHub(t, home, lowPort, 72001, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, midPort, 72002, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, highPort, 72003, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	stubHubProcesses(p, map[int]bool{72001: true, 72002: true, 72003: true}, map[int]string{
		72001: cmdAntigravityApp,
		72002: "/opt/bin/language_server --override_ide_version 2.41.3",
		72003: cmdAntigravityApp,
	}, nil)

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, midPort.remaining)
	if lowPort.calls != 0 || highPort.calls != 0 {
		t.Fatalf("non-newest hub calls = low %d high %d", lowPort.calls, highPort.calls)
	}
	if midPort.calls == 0 {
		t.Fatal("newest hub was not contacted")
	}
}

func TestLocalUsesGeminiHubWhenAntigravityAppIsAbsent(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 2)
	deadApp := hubs[0]
	gemini := hubs[1]
	deadApp.remaining = 1
	gemini.remaining = 0.5
	writeRankedHub(t, home, deadApp, 73001, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, gemini, 73002, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	stubHubProcesses(p, map[int]bool{73002: true}, map[int]string{
		73001: cmdAntigravityApp,
		73002: cmdGeminiAgyHub,
	}, nil)

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, gemini.remaining)
	if deadApp.calls != 0 {
		t.Fatalf("dead antigravity hub calls = %d", deadApp.calls)
	}
}

func TestLocalFallsBackToGeminiHubWhenAntigravityReturnsNoQuota(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 2)
	gemini := hubs[0]
	app := hubs[1]
	gemini.remaining = 0.5
	app.empty = true
	writeRankedHub(t, home, gemini, 74001, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, app, 74002, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	stubHubProcesses(p, map[int]bool{74001: true, 74002: true}, map[int]string{
		74001: cmdGeminiAgyHub,
		74002: cmdAntigravityApp,
	}, nil)

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, gemini.remaining)
	if app.calls == 0 {
		t.Fatal("antigravity hub was not tried before the gemini fallback")
	}
	if gemini.calls == 0 {
		t.Fatal("gemini fallback hub was not contacted")
	}
}

func TestLocalKeepsHubWhenCommandLookupFails(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 2)
	older := hubs[0]
	newer := hubs[1]
	older.remaining = 0.25
	newer.remaining = 0.5
	writeRankedHub(t, home, older, 75001, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, newer, 75002, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	lookupErr := errors.New("ps: operation not permitted")
	stubHubProcesses(p, map[int]bool{75001: true, 75002: true}, nil, map[int]error{
		75001: lookupErr,
		75002: lookupErr,
	})

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, newer.remaining)
	if older.calls != 0 {
		t.Fatalf("older hub calls = %d", older.calls)
	}
}

func TestUnclassifiedHubOutranksGeminiHub(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 2)
	gemini := hubs[0]
	unknown := hubs[1]
	gemini.remaining = 1
	unknown.remaining = 0.5
	writeRankedHub(t, home, gemini, 76001, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, unknown, 76002, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	p := testProvider(t, home)
	stubHubProcesses(p, map[int]bool{76001: true, 76002: true}, map[int]string{
		76001: cmdGeminiAgyHub,
	}, map[int]error{
		76002: errors.New("ps: operation not permitted"),
	})

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, unknown.remaining)
	if gemini.calls != 0 {
		t.Fatalf("gemini hub calls = %d", gemini.calls)
	}
}

func TestCommandLookupSkipsDeadHubAndRepeatsOncePerPID(t *testing.T) {
	home := t.TempDir()
	hubs := sortedQuotaHubs(t, 3)
	liveOlder, liveNewer, dead := hubs[0], hubs[1], hubs[2]
	liveOlder.remaining = 0.25
	liveNewer.remaining = 0.5
	dead.remaining = 1
	const pid = 77001
	writeRankedHub(t, home, liveOlder, pid, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, liveNewer, pid, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	writeRankedHub(t, home, dead, 77002, time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))

	lookups := 0
	p := testProvider(t, home)
	p.pidAlive = func(got int) bool { return got == pid }
	p.pidCommand = func(got int) (string, error) {
		lookups++
		if got != pid {
			t.Errorf("lookup pid = %d", got)
		}
		return cmdAntigravityApp, nil
	}

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	requireGeminiUsed(t, bal.Sections, liveNewer.remaining)
	if lookups != 1 {
		t.Fatalf("command lookups = %d, want 1", lookups)
	}
	if dead.calls != 0 || liveOlder.calls != 0 {
		t.Fatalf("dead calls = %d older calls = %d", dead.calls, liveOlder.calls)
	}
}

func TestReadProcessCommandRejectsInvalidPID(t *testing.T) {
	if _, err := readProcessCommand(0); err == nil {
		t.Fatal("expected error")
	}
	if _, err := readProcessCommand(-5); err == nil {
		t.Fatal("expected error")
	}
}

func TestReadProcessCommandUnavailableOffDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("darwin looks up the command line with ps")
	}
	if _, err := readProcessCommand(os.Getpid()); err == nil {
		t.Fatal("expected error")
	}
}

type quotaHub struct {
	srv       *httptest.Server
	port      int
	remaining float64
	calls     int
	empty     bool
}

func newQuotaHub(t *testing.T) *quotaHub {
	t.Helper()
	h := &quotaHub{remaining: 1}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.calls++
		w.Header().Set("Content-Type", "application/json")
		if h.empty {
			_, _ = w.Write([]byte(`{"groups":[]}`))
			return
		}
		if r.URL.Path != rpcService+"RetrieveUserQuotaSummary" {
			http.NotFound(w, r)
			return
		}
		body := fmt.Sprintf(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":%s,"resetTime":"2026-12-04T08:00:00Z"}]}]}`, strconv.FormatFloat(h.remaining, 'f', -1, 64))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(h.srv.Close)
	h.port = portOf(t, h.srv)
	return h
}

func sortedQuotaHubs(t *testing.T, n int) []*quotaHub {
	t.Helper()
	hubs := make([]*quotaHub, n)
	for i := range hubs {
		hubs[i] = newQuotaHub(t)
	}
	sort.Slice(hubs, func(i, j int) bool { return hubs[i].port < hubs[j].port })
	return hubs
}

func writeRankedHub(t *testing.T, home string, h *quotaHub, pid int, mtime time.Time) {
	t.Helper()
	writeHub(t, home, h.port, pid, "csrf-test-token")
	path := filepath.Join(home, ".gemini", "antigravity", "daemon", "hub_"+strconv.Itoa(h.port)+".json")
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func stubHubProcesses(p *Provider, alive map[int]bool, commands map[int]string, fail map[int]error) {
	p.pidAlive = func(pid int) bool { return alive[pid] }
	p.pidCommand = func(pid int) (string, error) {
		if err, ok := fail[pid]; ok {
			return "", err
		}
		cmd, ok := commands[pid]
		if !ok {
			return "", errors.New("missing command")
		}
		return cmd, nil
	}
}

func requireGeminiUsed(t *testing.T, sections []providers.Section, remaining float64) {
	t.Helper()
	want := (1 - remaining) * 100
	if len(sections) != 1 || sections[0].Name != "gemini 5-hour quota" {
		t.Fatalf("sections = %+v", sections)
	}
	got := sections[0].UsedPct
	if got < want-0.05 || got > want+0.05 {
		t.Fatalf("used = %v, want %v", got, want)
	}
}
