package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRun records calls and answers them from a handler keyed on the joined command line.
type fakeRun struct {
	mu      sync.Mutex
	calls   []string
	stdin   []string
	respond func(cmd string) (string, error)
}

func (f *fakeRun) run(_ context.Context, _ string, stdin string, name string, args ...string) ([]byte, error) {
	cmd := filepath.Base(name) + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	f.stdin = append(f.stdin, stdin)
	f.mu.Unlock()
	if f.respond == nil {
		return nil, nil
	}
	out, err := f.respond(cmd)
	return []byte(out), err
}

func (f *fakeRun) called(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var hits []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			hits = append(hits, c)
		}
	}
	return hits
}

func issue(n int, mods ...func(*Issue)) Issue {
	is := Issue{
		Number:            n,
		Title:             "Fix the thing",
		HTMLURL:           "https://github.com/o/r/issues/1",
		AuthorAssociation: "OWNER",
		CreatedAt:         time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC),
		Labels:            []Label{{Name: "ready"}},
	}
	for _, m := range mods {
		m(&is)
	}
	return is
}

func TestSkipReason(t *testing.T) {
	pr := json.RawMessage(`{}`)
	cases := []struct {
		name string
		is   Issue
		want string
	}{
		{"eligible owner", issue(1), ""},
		{"eligible member", issue(1, func(i *Issue) { i.AuthorAssociation = "MEMBER" }), ""},
		{"eligible collaborator", issue(1, func(i *Issue) { i.AuthorAssociation = "COLLABORATOR" }), ""},
		{"closed", issue(1, func(i *Issue) { i.State = "closed" }), "not open"},
		{"no ready label", issue(1, func(i *Issue) { i.Labels = nil }), "missing label ready"},
		{"in progress", issue(1, func(i *Issue) { i.Labels = append(i.Labels, Label{Name: "in-progress"}) }), "already in-progress"},
		{"blocked", issue(1, func(i *Issue) { i.Labels = append(i.Labels, Label{Name: "blocked"}) }), "blocked"},
		{"pull request", issue(1, func(i *Issue) { i.PullRequest = &pr }), "is a pull request"},
		{"assigned", issue(1, func(i *Issue) { i.Assignees = []User{{Login: "x"}} }), "assigned to x"},
		{"untrusted contributor", issue(1, func(i *Issue) { i.AuthorAssociation = "CONTRIBUTOR" }), "author association CONTRIBUTOR is not trusted"},
		{"untrusted none", issue(1, func(i *Issue) { i.AuthorAssociation = "NONE" }), "author association NONE is not trusted"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SkipReason(c.is, "ready"); got != c.want {
				t.Fatalf("SkipReason = %q, want %q", got, c.want)
			}
		})
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"Fix the thing":                  "fix-the-thing",
		"  Add: OAuth/OIDC support!! ":   "add-oauth-oidc-support",
		"ünïcode & stuff":                "n-code-stuff",
		"":                               "issue",
		strings.Repeat("abcdefghij ", 8): "abcdefghij-abcdefghij-abcdefghij-abcdefg",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxConcurrent != 3 || c.UsageCeilingPercent != 90 || c.TickInterval != "5m" || c.Addr != "127.0.0.1:7373" {
		t.Fatalf("defaults not applied: %+v", c)
	}
	c.Upsert(Repo{Path: "/src/a", Name: "o/a", DefaultBranch: "main", Label: "ready"})
	c.Upsert(Repo{Path: "/src/b", Name: "o/b", DefaultBranch: "main", Label: "ready"})
	c.Upsert(Repo{Path: "/src/a", Name: "o/a", DefaultBranch: "trunk", Label: "go"})
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	c2, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c2.Repos) != 2 || c2.Repos[0].DefaultBranch != "trunk" || c2.Repos[0].Label != "go" {
		t.Fatalf("upsert/round trip wrong: %+v", c2.Repos)
	}
	if !c2.Remove("o/b") || !c2.Remove("/src/a") || c2.Remove("o/missing") {
		t.Fatal("remove by name/path failed")
	}
	if len(c2.Repos) != 0 {
		t.Fatalf("repos left: %+v", c2.Repos)
	}
}

// harness builds a factory with one repo, the given issues and threads, and optional provider caches.
func harness(t *testing.T, issues []Issue, threads []Thread, startErr error) (*Factory, *fakeRun, *bytes.Buffer) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "caches"), 0o755); err != nil {
		t.Fatal(err)
	}
	issuesJSON, _ := json.Marshal(issues)
	threadsJSON, _ := json.Marshal(threads)
	fr := &fakeRun{respond: func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "gh api repos/o/r/issues?"):
			return string(issuesJSON), nil
		case strings.HasPrefix(cmd, "gh repo view"):
			return `{"viewerPermission":"ADMIN"}`, nil
		case strings.Contains(cmd, "/dependencies/blocked_by"):
			return "[]", nil
		case strings.HasPrefix(cmd, "t3 thread list"):
			return string(threadsJSON), nil
		case strings.HasPrefix(cmd, "t3 thread start"):
			if startErr != nil {
				return "", startErr
			}
			return `{"threadId":"t-new"}`, nil
		}
		return "", nil
	}}
	out := &bytes.Buffer{}
	cfg := &Config{}
	cfg.applyDefaults()
	cfg.Repos = []Repo{{Path: "/src/r", Name: "o/r", DefaultBranch: "main", Label: "ready"}}
	f := &Factory{Config: cfg, Run: fr.run, T3: "t3", GH: "gh", T3Home: home, Out: out}
	return f, fr, out
}

func writeProvider(t *testing.T, f *Factory, id string, used float64) {
	t.Helper()
	body := fmt.Sprintf(`{"displayName":%q,"enabled":true,"status":"ready","usageLimits":{"checkedAt":"2026-01-01T00:00:00Z",`+
		`"windows":[{"id":"w","kind":"session","label":"5h","usedPercent":%g,"resetsAt":"2026-01-01T05:00:00Z","windowDurationMins":300}]}}`, id, used)
	if err := os.WriteFile(filepath.Join(f.T3Home, "caches", id+".json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTickDispatchesOldestFirstAndClaims(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(5), issue(2, func(i *Issue) { i.AuthorAssociation = "NONE" }), issue(3)}, nil, nil)
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 2 {
		t.Fatalf("dispatched %d, want 2\n%s", res.Dispatched, out)
	}
	edits := fr.called("gh issue edit")
	if len(edits) != 2 || !strings.Contains(edits[0], "edit 3 ") || !strings.Contains(edits[0], "--add-label in-progress") {
		t.Fatalf("claims wrong or not oldest first: %v", edits)
	}
	starts := fr.called("t3 thread start")
	if len(starts) != 2 || !strings.Contains(starts[0], "--title [ergasterion] o/r#3: Fix the thing") ||
		!strings.Contains(starts[0], "--worktree main") || !strings.Contains(starts[0], "--branch 3_fix-the-thing") {
		t.Fatalf("start args wrong: %v", starts)
	}
	if !strings.Contains(out.String(), "skip o/r#2: author association NONE is not trusted") {
		t.Fatalf("skip reason not printed:\n%s", out)
	}
	// The claim must come before the thread start.
	ci, si := indexOf(fr.calls, "gh issue edit 3"), indexOf(fr.calls, "t3 thread start")
	if ci < 0 || si < 0 || ci > si {
		t.Fatalf("claim must precede start: %v", fr.calls)
	}
	if p := fr.stdin[si]; !strings.Contains(p, "o/r#3") || !strings.Contains(p, "Closes #3") {
		t.Fatalf("prompt missing issue reference:\n%s", p)
	}
}

func indexOf(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestCapacity(t *testing.T) {
	cases := []struct {
		name                         string
		working, waiting, maxC, maxA int
		want                         Capacity
	}{
		{"working at limit", 5, 0, 5, 10, Capacity{5, 0, 5, 10, 0, "working"}},
		{"waiting only frees working slots", 0, 4, 5, 10, Capacity{0, 4, 5, 10, 5, "working"}},
		{"total limit binds", 2, 7, 5, 10, Capacity{2, 7, 5, 10, 1, "total"}},
		{"total limit reached", 3, 7, 5, 10, Capacity{3, 7, 5, 10, 0, "total"}},
		{"maxActive defaults to twice maxConcurrent", 0, 8, 5, 0, Capacity{0, 8, 5, 10, 2, "total"}},
		{"negative maxActive defaults too", 1, 0, 3, -4, Capacity{1, 0, 3, 6, 2, "working"}},
		{"maxActive below maxConcurrent is clamped", 0, 2, 5, 3, Capacity{0, 2, 5, 5, 3, "total"}},
		{"over both limits floors at zero", 7, 6, 5, 10, Capacity{7, 6, 5, 10, 0, "total"}},
		{"zero limits", 0, 0, 0, 0, Capacity{0, 0, 0, 0, 0, "working"}},
		{"negative maxConcurrent", 0, 0, -2, 0, Capacity{0, 0, -2, -2, 0, "working"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := capacity(c.working, c.waiting, c.maxC, c.maxA); got != c.want {
				t.Fatalf("capacity(%d, %d, %d, %d) = %+v, want %+v", c.working, c.waiting, c.maxC, c.maxA, got, c.want)
			}
		})
	}
}

func factoryThreads(status string, n int) []Thread {
	var ts []Thread
	for i := 0; i < n; i++ {
		ts = append(ts, Thread{ThreadID: fmt.Sprint(status, i), Title: fmt.Sprintf("[ergasterion] o/r#%d: x", 100+i), Status: status})
	}
	return ts
}

// Waiting threads (CI, merge queue, or input) do not use working slots; others, finished, and manual threads count for nothing.
func TestTickWaitingThreadsLeaveWorkingSlots(t *testing.T) {
	threads := append(factoryThreads("waiting", 4), Thread{ThreadID: "in", Title: "[ergasterion] o/r#50: q", Status: "waiting", WaitingForInput: true},
		Thread{ThreadID: "c", Title: "[ergasterion] o/r#12: z", Status: "completed"}, Thread{ThreadID: "d", Title: "manual thread", Status: "running"})
	for i := 0; i < 3; i++ {
		threads = append(threads, Thread{ThreadID: fmt.Sprint("as", i), Title: fmt.Sprintf("[ergasterion:assess] o/r#%d: a", 60+i), Status: "running"})
	}
	f, fr, out := harness(t, []Issue{issue(1), issue(2), issue(3)}, threads, nil)
	f.Config.MaxConcurrent, f.Config.MaxActive = 2, 10
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 2 || len(fr.called("t3 thread start")) != 2 {
		t.Fatalf("want 2 dispatches (0 of 2 working, 5 of 10 total), got %d\n%s", res.Dispatched, out)
	}
	for _, want := range []string{"0 working, 5 waiting on CI or input, limits 2 working / 10 total, 3 eligible issue(s)", "defer o/r#3: working limit (2) reached"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestTickWorkingLimit(t *testing.T) {
	threads := append(append(factoryThreads("starting", 1), factoryThreads("queued", 1)...), factoryThreads("waiting", 3)...)
	f, fr, out := harness(t, []Issue{issue(1), issue(2)}, threads, nil)
	f.Config.MaxConcurrent, f.Config.MaxActive = 2, 10
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 0 || len(fr.called("t3 thread start")) != 0 {
		t.Fatalf("working limit reached, nothing should start\n%s", out)
	}
	if !strings.Contains(out.String(), "defer o/r#1: working limit (2) reached") || !strings.Contains(out.String(), "defer o/r#2: working limit (2) reached") {
		t.Fatalf("working limit not reported:\n%s", out)
	}
}

func TestTickTotalLimit(t *testing.T) {
	threads := append(factoryThreads("running", 1), factoryThreads("waiting", 7)...)
	f, fr, out := harness(t, []Issue{issue(1), issue(2), issue(3), issue(4)}, threads, nil)
	f.Config.MaxConcurrent = 5 // maxActive absent: defaults to 10
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 2 || len(fr.called("t3 thread start")) != 2 {
		t.Fatalf("want 2 dispatches (8 of 10 total)\n%s", out)
	}
	for _, want := range []string{"1 working, 7 waiting on CI or input, limits 5 working / 10 total, 4 eligible issue(s)",
		"defer o/r#3: total limit (10) reached", "defer o/r#4: total limit (10) reached"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
}

func TestConfigMaxActiveRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"maxConcurrent":5}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxActive != 0 || c.Capacity(0, 0).MaxActive != 10 {
		t.Fatalf("absent maxActive should load as 0 and mean 2 * maxConcurrent: %+v %+v", c, c.Capacity(0, 0))
	}
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "maxActive") {
		t.Fatalf("an absent maxActive must stay absent on save:\n%s", b)
	}
	c.MaxActive = 8
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	if c2, err := LoadConfig(path); err != nil || c2.MaxActive != 8 || c2.Capacity(0, 0).MaxActive != 8 {
		t.Fatalf("maxActive round trip: %v %+v", err, c2)
	}
}

func TestDoctorWarnsMaxActiveBelowMaxConcurrent(t *testing.T) {
	f, _, _ := harness(t, nil, nil, nil)
	find := func() *Check {
		for _, c := range f.Doctor(context.Background(), nil, nil) {
			if c.Name == "limits" {
				return &c
			}
		}
		return nil
	}
	f.Config.MaxConcurrent, f.Config.MaxActive = 5, 0
	if c := find(); c != nil {
		t.Fatalf("default limits should not warn: %+v", c)
	}
	f.Config.MaxActive = 3
	c := find()
	if c == nil || !c.Warn || !strings.Contains(c.Err.Error(), "maxActive (3) is below maxConcurrent (5)") || !strings.Contains(c.Fix, "maxActive") {
		t.Fatalf("want a limits warning with a fix: %+v", c)
	}
}

func TestStateWorkingAndWaiting(t *testing.T) {
	threads := append(append(factoryThreads("running", 1), factoryThreads("waiting", 2)...),
		Thread{ThreadID: "as", Title: "[ergasterion:assess] o/r#9: a", Status: "running"}, Thread{ThreadID: "c", Title: "[ergasterion] o/r#8: c", Status: "completed"})
	f, _, _ := harness(t, nil, threads, nil)
	l := f.BuildState(context.Background()).Limits
	if want := (Capacity{Working: 1, Waiting: 2, MaxConcurrent: 3, MaxActive: 6, FreeSlots: 2, Binding: "working"}); l.Capacity != want || l.ActiveFactoryThreads != 3 {
		t.Fatalf("limits = %+v, want %+v with 3 active", l, want)
	}
	b, _ := json.Marshal(l)
	for _, k := range []string{`"working":1`, `"waiting":2`, `"maxConcurrent":3`, `"maxActive":6`, `"freeSlots":2`, `"binding":"working"`} {
		if !strings.Contains(string(b), k) {
			t.Fatalf("state JSON missing %s: %s", k, b)
		}
	}
}

func TestTickUsageCeiling(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, nil)
	writeProvider(t, f, "claudeAgent", 95)
	writeProvider(t, f, "cursor", 10)
	// No provider configured: any provider over the ceiling blocks.
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 0 || len(fr.called("gh issue edit")) != 0 {
		t.Fatalf("dispatched despite usage ceiling\n%s", out)
	}
	if !strings.Contains(out.String(), "usage ceiling") {
		t.Fatalf("ceiling not reported:\n%s", out)
	}
	// Configured provider under the ceiling: dispatch proceeds.
	f.Config.Repos[0].Provider, f.Config.Repos[0].Model = "cursor", "auto"
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 1 {
		t.Fatalf("configured provider under ceiling should dispatch\n%s", out)
	}
	if s := fr.called("t3 thread start"); len(s) != 1 || !strings.Contains(s[0], "--provider cursor --model auto") {
		t.Fatalf("provider flags missing: %v", s)
	}
}

func TestDefaultProviderAndModel(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, nil)
	f.Config.DefaultProvider = "claudeAgent"
	f.Config.DefaultModel = "claude-opus-5-6"
	writeProvider(t, f, "claudeAgent", 10)
	writeProvider(t, f, "cursor", 95)

	// Repo without per-repo override inherits factory defaults (and ignores unrelated provider at ceiling).
	if p, m := f.Config.RepoModel(f.Config.Repos[0]); p != "claudeAgent" || m != "claude-opus-5-6" {
		t.Fatalf("expected default provider/model, got %q/%q", p, m)
	}
	st := f.BuildState(context.Background())
	if len(st.Repos) != 1 || st.Repos[0].Provider != "claudeAgent" || st.Repos[0].Model != "claude-opus-5-6" {
		t.Fatalf("state repo did not inherit default provider/model: %+v", st.Repos)
	}
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 1 {
		t.Fatalf("expected dispatch with default provider under ceiling\n%s", out)
	}
	if s := fr.called("t3 thread start"); len(s) != 1 || !strings.Contains(s[0], "--provider claudeAgent --model claude-opus-5-6") {
		t.Fatalf("default provider/model flags missing: %v", s)
	}
	if _, err := f.startAssess(context.Background(), f.Config.Repos[0], issue(2)); err != nil {
		t.Fatal(err)
	}
	if s := fr.called("t3 thread start"); len(s) != 2 || !strings.Contains(s[1], "--provider claudeAgent --model claude-opus-5-6") {
		t.Fatalf("assess did not use default provider/model flags: %v", s)
	}

	// Per-repo override takes precedence over factory default.
	f.Config.Repos[0].Provider, f.Config.Repos[0].Model = "cursor", "auto"
	if p, m := f.Config.RepoModel(f.Config.Repos[0]); p != "cursor" || m != "auto" {
		t.Fatalf("expected repo override, got %q/%q", p, m)
	}
}

func TestTickRollsBackClaimWhenStartFails(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, errors.New("boom"))
	res, _ := f.Tick(context.Background(), false)
	if res.Dispatched != 0 {
		t.Fatal("should not count a failed start")
	}
	edits := fr.called("gh issue edit 1")
	if len(edits) != 2 || !strings.Contains(edits[1], "--remove-label in-progress") {
		t.Fatalf("claim not rolled back: %v", edits)
	}
	if !strings.Contains(out.String(), "boom") {
		t.Fatalf("failure not reported:\n%s", out)
	}
}

func TestTickDryRunChangesNothing(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, nil)
	res, err := f.Tick(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 0 || len(fr.called("gh issue edit")) != 0 || len(fr.called("t3 thread start")) != 0 {
		t.Fatalf("dry run mutated: %v", fr.calls)
	}
	if !strings.Contains(out.String(), "would dispatch o/r#1") {
		t.Fatalf("dry run output:\n%s", out)
	}
}

func TestTickNoRepos(t *testing.T) {
	f, _, _ := harness(t, nil, nil, nil)
	f.Config.Repos = nil
	if _, err := f.Tick(context.Background(), true); err == nil || !strings.Contains(err.Error(), "ergasterion repo add") {
		t.Fatalf("want guiding error, got %v", err)
	}
}

func TestStateHandlerAndSnapshot(t *testing.T) {
	threads := []Thread{
		{ThreadID: "a", Title: "[ergasterion] o/r#1: x", Status: "completed", UpdatedAt: "2026-01-02T00:00:00Z"},
		{ThreadID: "b", Title: "manual", Status: "running", UpdatedAt: "2026-01-01T00:00:00Z"},
	}
	f, _, _ := harness(t, []Issue{issue(1), issue(2, func(i *Issue) { i.Labels = []Label{{Name: "blocked"}}; i.Title = "</script><b>x</b>" })}, threads, nil)
	writeProvider(t, f, "cursor", 42)
	srv := NewServer(f)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local("GET", "/api/state", ""))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var st State
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Threads) != 2 || st.Threads[0].ThreadID != "b" || !st.Threads[1].Factory {
		t.Fatalf("threads not grouped active-first: %+v", st.Threads)
	}
	if len(st.Repos) != 1 || len(st.Repos[0].Ready) != 1 || len(st.Repos[0].Blocked) != 1 {
		t.Fatalf("queue wrong: %+v", st.Repos)
	}
	if len(st.Providers) != 1 || st.Providers[0].UsageLimits.Windows[0].UsedPercent != 42 {
		t.Fatalf("providers wrong: %+v", st.Providers)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, local("GET", "/", ""))
	if !strings.Contains(rec.Body.String(), "/api/state") {
		t.Fatal("index should poll /api/state")
	}

	var buf bytes.Buffer
	if err := WriteSnapshot(&buf, st); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if strings.Contains(html, "</script><b>") || !strings.Contains(html, `</script>`) {
		t.Fatal("untrusted title must be escaped inside embedded JSON")
	}
}

func TestStateStats(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	threads := []Thread{
		{ThreadID: "run", Title: "[ergasterion] o/r#1: a", Status: "running", UpdatedAt: ago(time.Minute)},
		{ThreadID: "done1h", Title: "[ergasterion] o/r#2: b", Status: "completed", UpdatedAt: ago(time.Hour)},
		{ThreadID: "done3d", Title: "[ergasterion] o/r#3: c", Status: "completed", UpdatedAt: ago(72 * time.Hour)},
		{ThreadID: "done9d", Title: "[ergasterion] o/r#4: d", Status: "completed", UpdatedAt: ago(9 * 24 * time.Hour)},
		{ThreadID: "fail2d", Title: "[ergasterion] o/r#5: e", Status: "failed", UpdatedAt: ago(48 * time.Hour)},
		{ThreadID: "intr1h", Title: "[ergasterion] o/r#6: f", Status: "interrupted", UpdatedAt: ago(time.Hour)},
		{ThreadID: "manual", Title: "manual", Status: "completed", UpdatedAt: ago(time.Minute)},
	}
	f, _, _ := harness(t, nil, threads, nil)
	f.Config.Repos[0].Provider, f.Config.Repos[0].Model = "cursor", "auto"
	st := f.BuildState(context.Background())
	s := st.Stats
	if s.Completed24h != 1 || s.Completed7d != 2 || s.Failed7d != 2 {
		t.Fatalf("completed/failed counts wrong: %+v", s)
	}
	if s.ByStatus["completed"] != 3 || s.ByStatus["running"] != 1 || s.ByStatus["failed"] != 1 || len(s.ByStatus) != 4 {
		t.Fatalf("byStatus should count factory threads only: %+v", s.ByStatus)
	}
	if s.ByRepo["o/r"] != 6 {
		t.Fatalf("byRepo wrong: %+v", s.ByRepo)
	}
	if q := st.Repos[0]; q.Provider != "cursor" || q.Model != "auto" {
		t.Fatalf("repo provider/model missing: %+v", q)
	}
}

func TestStateStatsCountBeforeThreadCap(t *testing.T) {
	var threads []Thread
	for i := 0; i < maxThreads+10; i++ {
		threads = append(threads, Thread{ThreadID: fmt.Sprint(i), Title: "[ergasterion] o/r#1: x", Status: "completed", UpdatedAt: time.Now().UTC().Format(time.RFC3339)})
	}
	f, _, _ := harness(t, nil, threads, nil)
	st := f.BuildState(context.Background())
	if len(st.Threads) != maxThreads || st.Stats.Completed24h != maxThreads+10 {
		t.Fatalf("stats must count all threads, got %d of %d listed", st.Stats.Completed24h, len(st.Threads))
	}
}

// A browser that goes away mid-request must not poison the cached state with "context canceled" errors.
func TestStateSurvivesCanceledRequest(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(1)}, nil, nil)
	f.Run = func(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return fr.run(ctx, dir, stdin, name, args...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st := NewServer(f).State(ctx)
	if len(st.Errors) != 0 || st.Repos[0].Error != "" {
		t.Fatalf("canceled request leaked into state: %v / %q", st.Errors, st.Repos[0].Error)
	}
}

func TestTickPicksUnusedBranchFromLocalAndRemoteRefs(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, nil)
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "git for-each-ref") {
			return "refs/heads/1_fix-the-thing\nrefs/remotes/origin/1_fix-the-thing-2\nrefs/remotes/origin/HEAD\n", nil
		}
		return prev(cmd)
	}
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 1 {
		t.Fatalf("dispatched %d, want 1\n%s", res.Dispatched, out)
	}
	si := indexOf(fr.calls, "t3 thread start")
	if si < 0 || !strings.Contains(fr.calls[si], "--branch 1_fix-the-thing-3") {
		t.Fatalf("expected unused branch 1_fix-the-thing-3, got: %v", fr.calls)
	}
	if !strings.Contains(fr.stdin[si], "1_fix-the-thing-3") {
		t.Fatalf("prompt missing chosen branch:\n%s", fr.stdin[si])
	}
}

func TestTickRetriesOnBranchExistsError(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, nil)
	attempts := 0
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "t3 thread start") {
			attempts++
			if attempts == 1 {
				return "", errors.New(`Branch "1_fix-the-thing" already exists in project "r". No thread was created.`)
			}
			return `{"threadId":"t-retry"}`, nil
		}
		return prev(cmd)
	}
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 1 || attempts != 2 {
		t.Fatalf("dispatched=%d attempts=%d, want 1/2\n%s", res.Dispatched, attempts, out)
	}
	edits := fr.called("gh issue edit 1")
	if len(edits) != 1 || !strings.Contains(edits[0], "--add-label in-progress") {
		t.Fatalf("claim should not be rolled back after retry succeeds: %v", edits)
	}
	starts := fr.called("t3 thread start")
	if len(starts) != 2 || !strings.Contains(starts[0], "--branch 1_fix-the-thing") || !strings.Contains(starts[1], "--branch 1_fix-the-thing-2") {
		t.Fatalf("unexpected start calls: %v", starts)
	}
	lastStart := -1
	for i, c := range fr.calls {
		if strings.HasPrefix(c, "t3 thread start") {
			lastStart = i
		}
	}
	if !strings.Contains(fr.stdin[lastStart], "1_fix-the-thing-2") {
		t.Fatalf("second prompt missing retry branch:\n%s", fr.stdin[lastStart])
	}
}

func TestTickRollsBackAfterMaxBranchRetries(t *testing.T) {
	f, fr, out := harness(t, []Issue{issue(1)}, nil, errors.New(`Branch "x" already exists in project "r"`))
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 0 {
		t.Fatalf("dispatched %d, want 0\n%s", res.Dispatched, out)
	}
	if got := len(fr.called("t3 thread start")); got != maxBranchAttempts {
		t.Fatalf("got %d attempts, want %d", got, maxBranchAttempts)
	}
	edits := fr.called("gh issue edit 1")
	if len(edits) != 2 || !strings.Contains(edits[1], "--remove-label in-progress") {
		t.Fatalf("claim not rolled back after max retries: %v", edits)
	}
}

func TestGHUserPinningAndTokenCache(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(1), issue(2, labels())}, nil, nil)
	f.Config.GHUser = "jamesaorson"
	var envs []struct {
		cmd string
		env []string
	}
	var tokenCalls int
	f.Run = func(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
		cmd := filepath.Base(name) + " " + strings.Join(args, " ")
		envs = append(envs, struct {
			cmd string
			env []string
		}{cmd: cmd, env: envFrom(ctx)})
		if cmd == "gh auth token --user jamesaorson" {
			tokenCalls++
			return []byte("tok-secret-123\n"), nil
		}
		return fr.run(ctx, dir, stdin, name, args...)
	}
	if _, err := f.Tick(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Answer(context.Background(), "o/r", 2, "yes"); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 1 {
		t.Fatalf("gh auth token called %d times, want 1 (cached)", tokenCalls)
	}
	for _, e := range envs {
		hasTok := false
		for _, kv := range e.env {
			if kv == "GH_TOKEN=tok-secret-123" {
				hasTok = true
			}
		}
		if e.cmd == "gh auth token --user jamesaorson" || strings.HasPrefix(e.cmd, "t3 ") || strings.HasPrefix(e.cmd, "git ") {
			if hasTok {
				t.Errorf("%s should not receive GH_TOKEN", e.cmd)
			}
		} else if strings.HasPrefix(e.cmd, "gh ") && !hasTok {
			t.Errorf("%s missing pinned GH_TOKEN", e.cmd)
		}
	}
	starts := fr.called("t3 thread start")
	if len(starts) != 2 {
		t.Fatalf("expected worker and assess starts, got %v", starts)
	}
	for i, c := range fr.calls {
		if strings.HasPrefix(c, "t3 thread start") {
			if !strings.Contains(fr.stdin[i], `GH_TOKEN="$(gh auth token --user jamesaorson)"`) {
				t.Errorf("prompt for %s missing gh account instruction:\n%s", c, fr.stdin[i])
			}
		}
	}
}

func TestDoctorAndStateWarnOnReadOnlyPermission(t *testing.T) {
	f, fr, _ := harness(t, nil, nil, nil)
	f.Config.Repos[0].Path = t.TempDir()
	f.Config.GHUser = "jamz-rws"
	perm := "READ"
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if cmd == "gh auth token --user jamz-rws" {
			return "tok-ro\n", nil
		}
		if strings.HasPrefix(cmd, "gh repo view") {
			return fmt.Sprintf(`{"viewerPermission":%q}`, perm), nil
		}
		return prev(cmd)
	}
	findLabelAccess := func() *Check {
		for _, c := range f.Doctor(context.Background(), nil, nil) {
			if c.Name == "o/r: label access" {
				return &c
			}
		}
		return nil
	}
	c := findLabelAccess()
	if c == nil || !c.Warn || c.Err == nil || !strings.Contains(c.Err.Error(), "jamz-rws has read access and cannot label issues") {
		t.Fatalf("expected read-only warning from doctor, got %+v", c)
	}
	st := f.BuildState(context.Background())
	if st.GHUser != "jamz-rws" || !strings.Contains(st.Repos[0].Warning, "jamz-rws has read access and cannot label issues") {
		t.Fatalf("expected state warning and ghUser, got ghUser=%q warning=%q", st.GHUser, st.Repos[0].Warning)
	}
	for _, okPerm := range []string{"WRITE", "TRIAGE", "MAINTAIN", "ADMIN"} {
		perm = okPerm
		f.InvalidateIssues()
		if c := findLabelAccess(); c == nil || c.Err != nil || c.Warn {
			t.Errorf("permission %s should pass without warning, got %+v", okPerm, c)
		}
		if w := f.BuildState(context.Background()).Repos[0].Warning; w != "" {
			t.Errorf("permission %s should not warn in state, got %q", okPerm, w)
		}
	}
}

func TestConfigGHUserRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "ghUser") {
		t.Fatalf("absent ghUser must stay omitted:\n%s", b)
	}
	c.GHUser = "jamesaorson"
	if err := c.Save(path); err != nil {
		t.Fatal(err)
	}
	c2, err := LoadConfig(path)
	if err != nil || c2.GHUser != "jamesaorson" {
		t.Fatalf("ghUser round trip failed: %v %+v", err, c2)
	}
}
