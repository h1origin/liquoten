package antigravity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/h1origin/liquoten/internal/providers"
)

func fixedNow() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }

func testProvider(t *testing.T, home string) *Provider {
	t.Helper()
	p := New(home, providers.Options{Timeout: 2 * time.Second})
	p.now = fixedNow
	p.readLogin = func() (string, time.Time, error) { return "", time.Time{}, errNoLogin }
	p.renew = func(context.Context) error { return errors.New("agy disabled in test") }
	return p
}

func TestParseSummaryFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "retrieve-user-quota-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseSummary(raw, fixedNow())
	if err != nil {
		t.Fatal(err)
	}
	want := []providers.Section{
		{Name: "gemini 5-hour quota", UsedPct: 20, Remaining: -1, ResetAt: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)},
		{Name: "gemini 1-week quota", UsedPct: (1 - 0.95554763) * 100, Remaining: -1, ResetAt: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
		{Name: "claude 5-hour quota", UsedPct: 75, Remaining: -1, ResetAt: time.Date(2026, 12, 4, 9, 30, 0, 0, time.UTC)},
		{Name: "claude 1-week quota", UsedPct: 0, Remaining: -1, ResetAt: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)},
		{Name: "argon 1-week quota", UsedPct: 60, Remaining: -1, ResetAt: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)},
	}
	if len(got) != len(want) {
		t.Fatalf("sections = %+v", got)
	}
	for i := range want {
		if got[i].Name != want[i].Name || got[i].Remaining != -1 || !got[i].ResetAt.Equal(want[i].ResetAt) {
			t.Fatalf("section[%d] = %+v, want %+v", i, got[i], want[i])
		}
		if delta := got[i].UsedPct - want[i].UsedPct; delta > 1e-6 || delta < -1e-6 {
			t.Fatalf("section[%d] used = %v, want %v", i, got[i].UsedPct, want[i].UsedPct)
		}
	}
	shown := geminiSections(got)
	if len(shown) != 2 || shown[0].Name != "gemini 5-hour quota" || shown[1].Name != "gemini 1-week quota" {
		t.Fatalf("card sections = %+v", shown)
	}
}

func TestParseSnakeAndWrappedSummary(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "retrieve-user-quota-summary-snake.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseSummary(raw, fixedNow())
	if err != nil || len(got) != 2 || got[0].Name != "gemini 5-hour quota" || got[0].UsedPct != 50 || got[1].Name != "claude 1-week quota" || got[1].UsedPct != 80 {
		t.Fatalf("snake = %+v %v", got, err)
	}

	wrapped := append([]byte(`{"response":`), append(raw, '}')...)
	got, err = parseSummary(wrapped, fixedNow())
	if err != nil || len(got) != 2 || got[0].Name != "gemini 5-hour quota" {
		t.Fatalf("wrapped = %+v %v", got, err)
	}
}

func TestParseEdgeBuckets(t *testing.T) {
	now := fixedNow()
	past := now.Add(-time.Hour).Format(time.RFC3339)
	future := now.Add(time.Hour).Format(time.RFC3339)
	raw := []byte(`{"groups":[{"displayName":"Gemini Models","buckets":[
		{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.5,"resetTime":"` + past + `"},
		{"bucketId":"gemini-weekly","window":"weekly","resetTime":"` + future + `"},
		{"bucketId":"gemini-weekly","window":"weekly","disabled":"yes","remainingFraction":0.1,"resetTime":"` + future + `"}
	]}]}`)
	got, err := parseSummary(raw, now)
	if err != nil || len(got) != 2 {
		t.Fatalf("sections = %+v %v", got, err)
	}
	if got[0].Name != "gemini 5-hour quota" || got[0].UsedPct != 0 || !got[0].ResetAt.IsZero() {
		t.Fatalf("past reset = %+v", got[0])
	}
	if got[1].Name != "gemini 1-week quota" || got[1].UsedPct != 100 {
		t.Fatalf("omitted fraction should be exhausted, tighter of the two buckets wins: %+v", got[1])
	}
}

func TestParseUserStatusFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "get-user-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseUserStatus(raw, fixedNow())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("sections = %+v, want gemini 5h + claude 5h + argon week", got)
	}
	if got[0].Name != "gemini 5-hour quota" || got[0].UsedPct != 60 || !got[0].ResetAt.Equal(time.Date(2026, 12, 4, 8, 30, 0, 0, time.UTC)) {
		t.Fatalf("gemini = %+v", got[0])
	}
	if got[1].Name != "claude 5-hour quota" || got[1].UsedPct != 75 {
		t.Fatalf("claude = %+v", got[1])
	}
	if got[2].Name != "argon 1-week quota" || got[2].UsedPct != 40 {
		t.Fatalf("argon = %+v", got[2])
	}
	shown := geminiSections(got)
	if len(shown) != 1 || shown[0].Name != "gemini 5-hour quota" || shown[0].UsedPct != 60 {
		t.Fatalf("card sections = %+v", shown)
	}
}

func TestWeeklyOnlySummary(t *testing.T) {
	raw := []byte(`{"groups":[
		{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2026-12-08T00:00:00Z"}]},
		{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-weekly","window":"weekly","remainingFraction":1,"resetTime":"2026-12-08T00:00:00Z"}]}
	]}`)
	got, err := parseSummary(raw, fixedNow())
	if err != nil || len(got) != 2 || got[0].Name != "gemini 1-week quota" || got[1].Name != "claude 1-week quota" {
		t.Fatalf("weekly only = %+v %v", got, err)
	}
	shown := geminiSections(got)
	if len(shown) != 1 || shown[0].Name != "gemini 1-week quota" {
		t.Fatalf("card sections = %+v", shown)
	}
}

func TestLocalSummaryPreferredOverCloudAndUserStatus(t *testing.T) {
	var statusCalls, cloudCalls int
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-codeium-csrf-token") != "csrf-test-token" {
			http.Error(w, "missing csrf", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case rpcService + "RetrieveUserQuotaSummary":
			http.ServeFile(w, r, filepath.Join("testdata", "retrieve-user-quota-summary.json"))
		case rpcService + "GetUserStatus":
			statusCalls++
			http.Error(w, "should not be called", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(local.Close)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudCalls++
		http.Error(w, "cloud should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(cloud.Close)

	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("stale hub was contacted: %s", r.URL.Path)
	}))
	t.Cleanup(stale.Close)
	home := t.TempDir()
	writeHub(t, home, portOf(t, local), os.Getpid(), "csrf-test-token")
	writeHub(t, home, portOf(t, stale), 1<<30, "stale-csrf-token")
	p := testProvider(t, home)
	p.baseURLs = []string{cloud.URL}

	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal.Sections) != 2 || bal.Sections[0].Name != "gemini 5-hour quota" || bal.Sections[1].Name != "gemini 1-week quota" {
		t.Fatalf("sections = %+v", bal.Sections)
	}
	if !bal.Sections[0].ResetAt.Equal(time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)) || !bal.Sections[1].ResetAt.Equal(time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("gemini reset times = %+v", bal.Sections)
	}
	assertGeminiOnly(t, bal.Sections)
	if statusCalls != 0 || cloudCalls != 0 {
		t.Fatalf("status calls = %d, cloud calls = %d", statusCalls, cloudCalls)
	}
}

func TestLocalFallsBackToUserStatus(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Connect-Protocol-Version"); got != "1" {
			t.Errorf("protocol = %q", got)
		}
		switch r.URL.Path {
		case rpcService + "RetrieveUserQuotaSummary":
			w.Write([]byte(`{"groups":[]}`))
		case rpcService + "GetUserStatus":
			http.ServeFile(w, r, filepath.Join("testdata", "get-user-status.json"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(local.Close)
	home := t.TempDir()
	writeHub(t, home, portOf(t, local), os.Getpid(), "csrf-test-token")
	p := testProvider(t, home)
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal.Sections) != 1 || bal.Sections[0].Name != "gemini 5-hour quota" || bal.Sections[0].UsedPct != 60 {
		t.Fatalf("sections = %+v", bal.Sections)
	}
	assertGeminiOnly(t, bal.Sections)
}

func TestLocalUnauthorizedFallsBackToCloud(t *testing.T) {
	const token = "ya29.cloud-token"
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
	}))
	t.Cleanup(local.Close)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"p"}`))
			return
		}
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.8,"resetTime":"2026-12-04T08:00:00Z"}]}]}`))
	}))
	t.Cleanup(cloud.Close)
	home := t.TempDir()
	writeHub(t, home, portOf(t, local), os.Getpid(), "csrf-test-token")
	p := testProvider(t, home)
	p.baseURLs = []string{cloud.URL}
	p.readLogin = func() (string, time.Time, error) {
		return token, fixedNow().Add(time.Hour), nil
	}
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal.Sections) != 1 || bal.Sections[0].Name != "gemini 5-hour quota" || bal.Sections[0].UsedPct < 19.9 || bal.Sections[0].UsedPct > 20.1 {
		t.Fatalf("sections = %+v", bal.Sections)
	}
}

func TestStillValidTokenRenewsAfterUnauthorized(t *testing.T) {
	const stale = "ya29.rejected-token"
	const fresh = "ya29.renewed-token"
	renews := 0
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED","message":"`+stale+`"}}`, http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"p"}`))
			return
		}
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2026-12-08T00:00:00Z"}]}]}`))
	}))
	t.Cleanup(cloud.Close)
	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{cloud.URL}
	using := stale
	p.readLogin = func() (string, time.Time, error) {
		return using, fixedNow().Add(time.Hour), nil
	}
	p.renew = func(context.Context) error {
		renews++
		using = fresh
		return nil
	}
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if renews != 1 || len(bal.Sections) != 1 || bal.Sections[0].Name != "gemini 1-week quota" {
		t.Fatalf("renews = %d sections = %+v", renews, bal.Sections)
	}
}

func TestDeadHubIsIgnored(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("dead hub was contacted: %s", r.URL.Path)
	}))
	t.Cleanup(local.Close)
	home := t.TempDir()
	dead := 1 << 30
	if processAlive(dead) {
		t.Fatal("expected unused pid")
	}
	writeHub(t, home, portOf(t, local), dead, "csrf-test-token")
	p := testProvider(t, home)
	_, err := p.Query(context.Background())
	if !errors.Is(err, errNoLogin) {
		t.Fatalf("err = %v", err)
	}
}

func TestLocalErrorRedactsCSRFAndFallsThroughWhenLoginMissing(t *testing.T) {
	const csrf = "csrf-SECRET-VALUE"
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "leaked "+csrf+" bearer ya29.SECRETTOKEN", http.StatusInternalServerError)
	}))
	t.Cleanup(local.Close)
	home := t.TempDir()
	writeHub(t, home, portOf(t, local), os.Getpid(), csrf)
	p := testProvider(t, home)
	_, err := p.Query(context.Background())
	if err == nil || !strings.Contains(err.Error(), "本地 Antigravity") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), csrf) || strings.Contains(err.Error(), "SECRET") || strings.Contains(strings.ToLower(err.Error()), "ya29") {
		t.Fatalf("error leaked secret: %s", err)
	}
}

func TestClosedAppUsesCloudCode(t *testing.T) {
	const token = "ya29.cloud-token"
	const project = "cloud-ai-project"
	var sawLoad, sawSummary bool
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "antigravity/2.38.0") {
			t.Errorf("user agent = %q", ua)
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			sawLoad = true
			if !strings.Contains(string(body), `"ideType":"ANTIGRAVITY"`) {
				t.Errorf("load body = %s", body)
			}
			w.Write([]byte(`{"cloudaicompanionProject":"` + project + `","paidTier":{"id":"g1-pro-tier"}}`))
		case "/v1internal:retrieveUserQuotaSummary":
			sawSummary = true
			var req struct {
				Project string `json:"project"`
			}
			if json.Unmarshal(body, &req) != nil || req.Project != project {
				t.Errorf("summary body = %s", body)
			}
			http.ServeFile(w, r, filepath.Join("testdata", "retrieve-user-quota-summary.json"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(cloud.Close)

	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}
	bait := []byte(`{"access_token":"ya29.stale-gemini-cli"}`)
	if err := os.WriteFile(filepath.Join(home, ".gemini", "oauth_creds.json"), bait, 0o600); err != nil {
		t.Fatal(err)
	}
	p := testProvider(t, home)
	p.baseURLs = []string{cloud.URL}
	p.readLogin = func() (string, time.Time, error) {
		return token, fixedNow().Add(time.Hour), nil
	}
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !sawLoad || !sawSummary || len(bal.Sections) != 2 || bal.Sections[0].Name != "gemini 5-hour quota" || bal.Sections[1].Name != "gemini 1-week quota" {
		t.Fatalf("load=%v summary=%v sections=%+v", sawLoad, sawSummary, bal.Sections)
	}
	assertGeminiOnly(t, bal.Sections)
	if _, err := os.ReadFile(filepath.Join(home, ".gemini", "oauth_creds.json")); err != nil {
		t.Fatal(err)
	}
}

func TestCloudFallsBackToProductionWhenDailyIsEmpty(t *testing.T) {
	prodHits := 0
	prod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:retrieveUserQuotaSummary" && r.URL.Path != "/v1internal:loadCodeAssist" {
			http.NotFound(w, r)
			return
		}
		prodHits++
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"from-prod"}`))
			return
		}
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.5,"resetTime":"2026-12-08T00:00:00Z"}]}]}`))
	}))
	t.Cleanup(prod.Close)
	daily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"from-daily"}`))
			return
		}
		w.Write([]byte(`{"groups":[]}`))
	}))
	t.Cleanup(daily.Close)

	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{daily.URL, prod.URL}
	p.readLogin = func() (string, time.Time, error) { return "ya29.cloud-token", time.Time{}, nil }
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(bal.Sections) != 1 || bal.Sections[0].Name != "gemini 1-week quota" || bal.Sections[0].UsedPct != 50 {
		t.Fatalf("sections = %+v", bal.Sections)
	}
	if prodHits == 0 {
		t.Fatal("expected production fallback")
	}
}

func TestCloudKeepsDailyBuckets(t *testing.T) {
	prodSummary := 0
	prod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "retrieveUserQuotaSummary") {
			prodSummary++
		}
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":1,"resetTime":"2026-12-04T08:00:00Z"}]}]}`))
	}))
	t.Cleanup(prod.Close)
	daily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"from-daily"}`))
			return
		}
		w.Write([]byte(`{"groups":[{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","window":"5h","remainingFraction":0.25,"resetTime":"2026-12-04T09:00:00Z"}]}]}`))
	}))
	t.Cleanup(daily.Close)
	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{daily.URL, prod.URL}
	p.readLogin = func() (string, time.Time, error) { return "ya29.cloud-token", time.Time{}, nil }
	_, err := p.Query(context.Background())
	if !errors.Is(err, errNoGemini) {
		t.Fatalf("err = %v, want no Gemini quota", err)
	}
	if prodSummary != 0 {
		t.Fatalf("production summary calls = %d", prodSummary)
	}
}

func assertGeminiOnly(t *testing.T, sections []providers.Section) {
	t.Helper()
	if len(sections) == 0 {
		t.Fatal("expected Gemini sections")
	}
	for _, s := range sections {
		if !strings.HasPrefix(s.Name, "gemini ") {
			t.Fatalf("section %q should not be shown: %+v", s.Name, sections)
		}
	}
}

func TestCloudCacheAndRefresh(t *testing.T) {
	calls := 0
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"p"}`))
			return
		}
		calls++
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.8,"resetTime":"2026-12-04T08:00:00Z"}]}]}`))
	}))
	t.Cleanup(cloud.Close)
	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{cloud.URL}
	p.readLogin = func() (string, time.Time, error) { return "ya29.cloud-token", time.Time{}, nil }
	if _, err := p.Query(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Query(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("summary calls = %d, want 1", calls)
	}
	p.RefreshNow()
	if _, err := p.Query(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("summary calls after refresh = %d, want 2", calls)
	}
}

func TestExpiredTokenRenewsOnce(t *testing.T) {
	const stale = "ya29.stale-token"
	const fresh = "ya29.fresh-token"
	current := stale
	renews := 0
	var seen []string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED","message":"token `+stale+`"}}`, http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			w.Write([]byte(`{"cloudaicompanionProject":"p"}`))
			return
		}
		w.Write([]byte(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.8,"resetTime":"2026-12-04T08:00:00Z"}]}]}`))
	}))
	t.Cleanup(cloud.Close)
	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{cloud.URL}
	p.readLogin = func() (string, time.Time, error) {
		return current, fixedNow().Add(-time.Hour), nil
	}
	p.renew = func(context.Context) error {
		renews++
		current = fresh
		p.readLogin = func() (string, time.Time, error) {
			return fresh, fixedNow().Add(time.Hour), nil
		}
		return nil
	}
	bal, err := p.Query(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if renews != 1 || len(bal.Sections) != 1 {
		t.Fatalf("renews = %d sections = %+v", renews, bal.Sections)
	}
	for _, header := range seen {
		if strings.Contains(header, stale) {
			t.Fatalf("stale token was sent: %q", header)
		}
	}
}

func TestAuthFailureRedactsToken(t *testing.T) {
	const token = "ya29.secret-token"
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"status":"PERMISSION_DENIED","message":"nope `+token+` bearer `+token+`"}}`, http.StatusForbidden)
	}))
	t.Cleanup(cloud.Close)
	p := testProvider(t, t.TempDir())
	p.baseURLs = []string{cloud.URL}
	p.readLogin = func() (string, time.Time, error) { return token, fixedNow().Add(time.Hour), nil }
	_, err := p.Query(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "ya29") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked token: %s", err)
	}
	if !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseLoginKeyring(t *testing.T) {
	inner := `{"auth_method":"oauth","token":{"access_token":"ya29.keyring-token","refresh_token":"1//refresh","expiry":"2026-12-04T02:00:00Z","token_type":"Bearer"}}`
	wrapped := keyringPrefix + base64.StdEncoding.EncodeToString([]byte(inner))
	token, exp, err := parseLogin(wrapped)
	if err != nil || token != "ya29.keyring-token" || !exp.Equal(time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("keyring = %q %v %v", token, exp, err)
	}
	token, _, err = parseLogin(`{"access_token":"ya29.raw-token"}`)
	if err != nil || token != "ya29.raw-token" {
		t.Fatalf("raw = %q %v", token, err)
	}
	if _, _, err := parseLogin("not-json"); !errors.Is(err, errNoLogin) {
		t.Fatalf("err = %v", err)
	}
}

func TestPollInterval(t *testing.T) {
	p := New(t.TempDir(), providers.Options{})
	if got := p.PollInterval(); got != 15*time.Minute {
		t.Fatalf("PollInterval = %v, want 15m", got)
	}
	var _ providers.Scheduled = p
}

func TestRegisteredWithoutAPIKey(t *testing.T) {
	p, err := providers.New(Name, providers.Options{})
	if err != nil || p.Name() != Name {
		t.Fatalf("New: %v %v", p, err)
	}
	if _, ok := p.(providers.KeyRequired); ok {
		t.Fatal("不应要求 API Key")
	}
	if _, ok := p.(providers.Refresher); !ok {
		t.Fatal("应支持立即刷新")
	}
}

func TestRenewWithAgyBlocksBrowserOpen(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	script := filepath.Join(dir, "agy")
	text := fmt.Sprintf("#!/bin/sh\nopen_path=$(command -v open || true)\nxdg_path=$(command -v xdg-open || true)\nprintf '%%s\\n%%s\\n' \"$open_path\" \"$xdg_path\" > %q\necho ya29.leak-me\nexit 0\n", marker)
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_CLI_PATH", script)
	if err := renewWithAgy(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		t.Fatalf("marker = %q", got)
	}
	for _, line := range lines {
		if strings.Contains(line, "/usr/bin/") || strings.Contains(line, "ya29") {
			t.Fatalf("browser opener or token leaked: %q", got)
		}
	}
	if !strings.HasSuffix(lines[0], "/open") || !strings.HasSuffix(lines[1], "/xdg-open") {
		t.Fatalf("marker = %q", got)
	}
}

func TestScrub(t *testing.T) {
	err := scrub(errors.New("Bearer ya29.secret-token go-keyring-base64:YWI= csrf-SECRET-VALUE"), "csrf-SECRET-VALUE")
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "csrf-SECRET") || strings.Contains(err.Error(), "ya29") || strings.Contains(err.Error(), "YWI") {
		t.Fatalf("scrubbed = %s", err)
	}
}

func writeHub(t *testing.T, home string, port, pid int, csrf string) {
	t.Helper()
	dir := filepath.Join(home, ".gemini", "antigravity", "daemon")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(hubFile{PID: pid, HTTPPort: port, CSRF: csrf})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hub_"+strconv.Itoa(port)+".json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func portOf(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}
