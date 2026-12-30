package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseDeps(t *testing.T) {
	cases := []struct {
		body string
		want []string
	}{
		{"Follows #3600.", []string{"o/r#3600"}},
		{"Waits for #5228 and for the owner's choice recorded in the design", []string{"o/r#5228"}},
		{"Waiting on #7", []string{"o/r#7"}},
		{"waits on o/x#9", []string{"o/x#9"}},
		{"Needs #3594, #3595, #3596 and #3597", []string{"o/r#3594", "o/r#3595", "o/r#3596", "o/r#3597"}},
		{"Blocked on #4211", []string{"o/r#4211"}},
		{"Depends on #12", []string{"o/r#12"}},
		{"Needs #1, #2, and #3 first", []string{"o/r#1", "o/r#2", "o/r#3"}},
		{"DEPENDS ON #3", []string{"o/r#3"}},
		{"Depends on: #3", []string{"o/r#3"}},
		{"blocked by other/x#7", []string{"other/x#7"}},
		{"Requires https://github.com/other/x/pull/9 to merge", []string{"other/x#9"}},
		{"requires https://github.com/o/r/issues/8.", []string{"o/r#8"}},
		{"Do this after #4 lands.", []string{"o/r#4"}},
		{"Needs #2.\nAlso blocked by #2 and #6", []string{"o/r#2", "o/r#6"}},
		{"Blocked on #4211\nNeeds o/r#4211", []string{"o/r#4211"}},
		// Negatives.
		{"see #5 for context", nil},
		{"fixes #5", nil},
		{"closes #5", nil},
		{"#5", nil},
		{"Depends on nothing", nil},
		{"needs review", nil},
		{"needs review before #5", nil},
		{"unblocked by #5", nil},
		{"afterwards #5", nil},
		{"Needs #77", nil}, // self-reference
		{"Needs https://github.com/o/r/issues/77", nil},
		{"```\nneeds #5\n```", nil},
		{"~~~sh\nblocked on #5\n~~~\nfollows #6", []string{"o/r#6"}},
		{"run `needs #5` in a shell", nil},
		{"```\nunterminated fence, needs #5", nil},
	}
	for _, c := range cases {
		var got []string
		for _, d := range parseDeps(c.body, "o/r", 77) {
			got = append(got, fmt.Sprintf("%s#%d", d.Repo, d.Number))
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseDeps(%q) = %v, want %v", c.body, got, c.want)
		}
	}
}

func TestResolveBlocker(t *testing.T) {
	ref := depRef{"o/r", 5}
	cases := []struct {
		name, json string
		err        error
		resolved   bool
		state      string
		reason     string
	}{
		{"open issue", `{"number":5,"state":"open"}`, nil, false, "open", ""},
		{"completed issue", `{"number":5,"state":"closed","state_reason":"completed"}`, nil, true, "", ""},
		{"duplicate issue", `{"number":5,"state":"closed","state_reason":"duplicate"}`, nil, true, "", ""},
		{"not planned issue", `{"number":5,"state":"closed","state_reason":"not_planned"}`, nil, false, "closed not planned",
			"#5 was closed without being done; decide whether this still applies"},
		{"open PR", `{"number":5,"state":"open","pull_request":{"merged_at":null}}`, nil, false, "open", ""},
		{"merged PR", `{"number":5,"state":"closed","pull_request":{"merged_at":"2026-01-01T00:00:00Z"}}`, nil, true, "", ""},
		{"closed unmerged PR", `{"number":5,"state":"closed","pull_request":{"merged_at":null}}`, nil, false, "closed unmerged",
			"#5 was closed without being done; decide whether this still applies"},
		{"fetch error", ``, errors.New("HTTP 404"), false, "check failed", "could not check #5: HTTP 404"},
	}
	for _, c := range cases {
		var d depIssue
		if c.json != "" {
			if err := jsonUnmarshal(c.json, &d); err != nil {
				t.Fatal(err)
			}
		}
		b, ok := resolve("o/r", ref, d, c.err)
		if ok != c.resolved || (!ok && (b.State != c.state || b.Reason != c.reason || b.Ref != "#5" ||
			b.URL != "https://github.com/o/r/issues/5")) {
			t.Errorf("%s: resolve = %+v, %v; want resolved=%v state=%q reason=%q", c.name, b, ok, c.resolved, c.state, c.reason)
		}
	}
	// A cross-repo blocker keeps its repo in the ref and the reason.
	b, _ := resolve("o/r", depRef{"other/x", 3}, depIssue{}, errors.New("boom"))
	if b.Ref != "other/x#3" || b.Reason != "could not check other/x#3: boom" {
		t.Fatalf("cross-repo blocker: %+v", b)
	}
}

// depHarness is harness plus a mutable table of exact command responses that take precedence.
// A value starting with "ERR " is returned as an error.
func depHarness(t *testing.T, issues []Issue, routes map[string]string) (*Factory, *fakeRun, *strings.Builder) {
	t.Helper()
	f, fr, _ := harness(t, issues, nil, nil)
	out := &strings.Builder{}
	f.Out = out
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if v, ok := routes[cmd]; ok {
			if e, bad := strings.CutPrefix(v, "ERR "); bad {
				return "", errors.New(e)
			}
			return v, nil
		}
		return prev(cmd)
	}
	return f, fr, out
}

const (
	listReady = "gh api repos/o/r/issues?labels=ready&per_page=100&state=open --paginate"
	listAll   = "gh api repos/o/r/issues?per_page=100&state=open --paginate"
)

func blockedBy(n int) string {
	return fmt.Sprintf("gh api repos/o/r/issues/%d/dependencies/blocked_by?per_page=100", n)
}

func body(s string) func(*Issue) { return func(i *Issue) { i.Body = s } }

func depCalls(fr *fakeRun) []string {
	var hits []string
	for _, c := range fr.called("gh api") {
		if !strings.HasPrefix(c, "gh api repos/o/r/issues?") && !strings.HasPrefix(c, "gh api graphql") {
			hits = append(hits, c)
		}
	}
	return hits
}

func TestTickHoldsUntilBlockerResolves(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/1": `{"number":1,"state":"open","html_url":"https://github.com/o/r/issues/1"}`}
	a, b := issue(1), issue(2, body("Depends on #1"))
	f, fr, out := depHarness(t, []Issue{a, b}, routes)
	routes[listReady] = string(mustJSON([]Issue{a, b}))
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dispatched != 1 || len(fr.called("gh issue edit 1 ")) != 1 || len(fr.called("gh issue edit 2 ")) != 0 {
		t.Fatalf("want only #1 dispatched: %v\n%s", fr.calls, out)
	}
	if !strings.Contains(out.String(), "hold o/r#2: waiting on #1 (open)\n") {
		t.Fatalf("hold line missing:\n%s", out)
	}
	// #1 merges and closes; the next tick releases #2 with no label change in between.
	routes[listReady] = string(mustJSON([]Issue{b}))
	routes["gh api repos/o/r/issues/1"] = `{"number":1,"state":"closed","state_reason":"completed"}`
	res, _ = f.Tick(context.Background(), false)
	if res.Dispatched != 1 || len(fr.called("gh issue edit 2 ")) != 1 {
		t.Fatalf("#2 should dispatch once #1 is closed: %v\n%s", fr.calls, out)
	}
	for _, c := range fr.called("gh issue edit") {
		if strings.Contains(c, "deps-ok") || strings.Contains(c, "blocked") {
			t.Fatalf("holding must not label anything: %s", c)
		}
	}
}

func TestTickHeldIssueTakesNoSlot(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/9": `{"number":9,"state":"open"}`}
	f, fr, out := depHarness(t, []Issue{issue(1, body("Needs #9")), issue(2)}, routes)
	f.Config.MaxConcurrent = 1
	res, _ := f.Tick(context.Background(), false)
	if res.Dispatched != 1 || len(fr.called("gh issue edit 2 ")) != 1 {
		t.Fatalf("#2 should take the only slot: %v\n%s", fr.calls, out)
	}
	if strings.Contains(out.String(), "defer") || !strings.Contains(out.String(), "hold o/r#1: waiting on #9 (open)") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestTickDryRunPrintsHold(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/9": "ERR HTTP 502"}
	f, fr, out := depHarness(t, []Issue{issue(1, body("Blocked on #9"))}, routes)
	if _, err := f.Tick(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "hold o/r#1: waiting on #9 (check failed)") || strings.Contains(out.String(), "would dispatch") {
		t.Fatalf("a failed check must hold (fail closed):\n%s", out)
	}
	if len(fr.called("gh issue")) != 0 {
		t.Fatalf("dry run mutated: %v", fr.calls)
	}
}

func TestTickDepsOKBypass(t *testing.T) {
	f, fr, out := depHarness(t, []Issue{issue(2, labels("ready", "deps-ok"), body("Needs #1"))}, nil)
	res, _ := f.Tick(context.Background(), false)
	if res.Dispatched != 1 || len(depCalls(fr)) != 0 {
		t.Fatalf("deps-ok should skip the check: %v\n%s", fr.calls, out)
	}
}

func TestTickNativeAndTextBlockersDeduplicated(t *testing.T) {
	routes := map[string]string{blockedBy(2): `[{"number":1,"state":"open","html_url":"https://github.com/o/r/issues/1","repository_url":"https://api.github.com/repos/o/r"}]`}
	f, fr, out := depHarness(t, []Issue{issue(2, body("Blocked on #1"))}, routes)
	f.Tick(context.Background(), true)
	if !strings.Contains(out.String(), "hold o/r#2: waiting on #1 (open)\n") {
		t.Fatalf("want one #1 blocker:\n%s", out)
	}
	if len(fr.called("gh api repos/o/r/issues/1")) != 0 {
		t.Fatalf("a native blocker carries its state; no extra lookup: %v", fr.calls)
	}
}

func TestTickCrossRepoBlockers(t *testing.T) {
	routes := map[string]string{
		blockedBy(2):                    `[{"number":4,"state":"open","html_url":"https://github.com/other/y/issues/4","repository_url":"https://api.github.com/repos/other/y"}]`,
		"gh api repos/other/x/issues/3": `{"number":3,"state":"open","html_url":"https://github.com/other/x/issues/3"}`,
	}
	f, _, out := depHarness(t, []Issue{issue(2, body("Needs other/x#3"))}, routes)
	f.Tick(context.Background(), true)
	if !strings.Contains(out.String(), "hold o/r#2: waiting on other/y#4 (open), other/x#3 (open)\n") {
		t.Fatalf("cross-repo hold:\n%s", out)
	}
}

func TestNoDependencyCallsForNonCandidates(t *testing.T) {
	const deps = "Needs #1"
	issues := []Issue{
		issue(2, body(deps), func(i *Issue) { i.AuthorAssociation = "NONE" }),
		issue(3, body(deps), func(i *Issue) { i.Assignees = []User{{Login: "sam"}} }),
		issue(4, body(deps), labels("ready", "in-progress")),
		issue(5, body(deps), labels("ready", "blocked")),
		issue(6, body(deps), labels("bug")),
	}
	f, fr, _ := depHarness(t, issues, nil)
	f.Tick(context.Background(), true)
	f.BuildState(context.Background())
	if c := depCalls(fr); len(c) != 0 {
		t.Fatalf("dependency calls for non-candidates: %v", c)
	}
}

func TestDependencyCache(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/1": `{"number":1,"state":"open"}`}
	f, fr, _ := depHarness(t, []Issue{issue(2, body("Needs #1")), issue(3, body("Needs #1"))}, routes)
	ctx := context.Background()
	count := func(c string) int { return len(fr.called(c)) }
	f.BuildState(ctx)
	f.BuildState(ctx)
	if count("gh api repos/o/r/issues/1") != 1 || count(blockedBy(2)) != 1 || count(blockedBy(3)) != 1 {
		t.Fatalf("lookups should be cached: %v", depCalls(fr))
	}
	f.imu.Lock()
	for k, e := range f.dcache {
		e.at = time.Now().Add(-issueTTL - time.Second)
		f.dcache[k] = e
	}
	f.imu.Unlock()
	f.BuildState(ctx)
	if count("gh api repos/o/r/issues/1") != 2 || count(blockedBy(2)) != 2 {
		t.Fatalf("expired lookups should refetch: %v", depCalls(fr))
	}
	f.InvalidateIssues()
	f.BuildState(ctx)
	if count("gh api repos/o/r/issues/1") != 3 || count(blockedBy(3)) != 3 {
		t.Fatalf("invalidate should drop dependency lookups: %v", depCalls(fr))
	}
	// Errors are not cached: both dependents retry #1 on each build.
	routes["gh api repos/o/r/issues/1"] = "ERR down"
	f.InvalidateIssues()
	f.BuildState(ctx)
	f.BuildState(ctx)
	if count("gh api repos/o/r/issues/1") != 7 {
		t.Fatalf("errors must not be cached: %v", depCalls(fr))
	}
}

func TestStateHeldIssues(t *testing.T) {
	routes := map[string]string{
		"gh api repos/o/r/issues/1": `{"number":1,"state":"open","html_url":"https://github.com/o/r/issues/1","title":"base"}`,
		"gh api repos/o/r/issues/7": `{"number":7,"state":"closed","state_reason":"not_planned","html_url":"https://github.com/o/r/issues/7"}`,
	}
	issues := []Issue{issue(1), issue(2, body("Needs #1 and #7")), issue(3, labels("ready", "deps-ok"), body("needs #1"))}
	f, _, _ := depHarness(t, issues, routes)
	q := f.BuildState(context.Background()).Repos[0]
	if len(q.Ready) != 2 || q.Ready[0].Number != 1 || q.Ready[1].Number != 3 {
		t.Fatalf("ready should hold only dispatchable issues: %+v", q.Ready)
	}
	if len(q.Held) != 1 {
		t.Fatalf("held: %+v", q.Held)
	}
	h := q.Held[0]
	want := []Blocker{
		{Ref: "#1", URL: "https://github.com/o/r/issues/1", Title: "base", State: "open"},
		{Ref: "#7", URL: "https://github.com/o/r/issues/7", State: "closed not planned", Reason: "#7 was closed without being done; decide whether this still applies"},
	}
	if h.Number != 2 || h.URL == "" || !reflect.DeepEqual(h.Blockers, want) {
		t.Fatalf("held issue wrong:\n got %+v\nwant %+v", h, want)
	}
	// Empty, not null, so the page can iterate.
	f2, _, _ := depHarness(t, nil, nil)
	if f2.BuildState(context.Background()).Repos[0].Held == nil {
		t.Fatal("held must be an empty list")
	}
}

func TestDepsOKEndpoint(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/1": `{"number":1,"state":"open"}`}
	f, fr, _ := depHarness(t, []Issue{issue(1), issue(2, body("Needs #1")), issue(4, labels("bug"), body("Needs #1"))}, routes)
	srv := NewServer(f)
	for _, c := range []struct{ body, want string }{
		{`{"repo":"o/r","number":1}`, "not a held ready issue"},
		{`{"repo":"o/r","number":4}`, "not a held ready issue"},
		{`{"repo":"o/r","number":99}`, "not an open issue"},
		{`{"repo":"o/x","number":2}`, "not an active repo"},
		{`nope`, "JSON"},
	} {
		code, out := post(t, srv, "/api/deps-ok", c.body)
		if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %v, want 400 containing %q", c.body, code, out, c.want)
		}
	}
	r := local("POST", "/api/deps-ok", `{"repo":"o/r","number":2}`)
	r.Header.Del("X-Ergasterion")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, r)
	if rec.Code != 403 {
		t.Fatalf("missing header: %d", rec.Code)
	}
	r = local("POST", "/api/deps-ok", `{"repo":"o/r","number":2}`)
	r.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, r)
	if rec.Code != 403 {
		t.Fatalf("cross origin: %d", rec.Code)
	}
	if len(fr.called("gh issue")) != 0 {
		t.Fatalf("rejected requests changed something: %v", fr.calls)
	}
	code, out := post(t, srv, "/api/deps-ok", `{"repo":"o/r","number":2}`)
	if code != 200 || out["ok"] != true || !strings.Contains(out["message"].(string), "next tick") {
		t.Fatalf("deps-ok: %d %v", code, out)
	}
	if e := fr.called("gh issue edit"); len(e) != 1 || e[0] != "gh issue edit 2 -R o/r --add-label deps-ok" {
		t.Fatalf("edit call: %v", e)
	}
}

func TestDepsOKLabelInSetupAndPrompt(t *testing.T) {
	f, fr, _ := harness(t, nil, nil, nil)
	fr.respond = func(cmd string) (string, error) {
		return `[{"name":"ready"},{"name":"in-progress"},{"name":"blocked"}]`, nil
	}
	missing, err := f.MissingLabels(context.Background(), f.Config.Repos[0])
	if err != nil || !reflect.DeepEqual(missing, []string{"deps-ok"}) {
		t.Fatalf("missing = %v, %v", missing, err)
	}
	p, _ := WorkerPrompt(f.Config.Repos[0], issue(1), "1_x")
	if !strings.Contains(p, "prerequisite") || !strings.Contains(p, "--add-label blocked") {
		t.Fatalf("prompt lacks the prerequisite rule:\n%s", p)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
