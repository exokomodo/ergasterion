package factory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// local builds a request the way the dashboard page sends it to a loopback server.
func local(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:7373"
	if method == "POST" {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Ergasterion", "1")
		r.Header.Set("Origin", "http://127.0.0.1:7373")
	}
	return r
}

func labels(names ...string) func(*Issue) {
	return func(i *Issue) {
		i.Labels = nil
		for _, n := range names {
			i.Labels = append(i.Labels, Label{Name: n})
		}
	}
}

func TestBacklogContentsAndNotes(t *testing.T) {
	pr := json.RawMessage(`{}`)
	issues := []Issue{
		issue(1),                // ready: queue, not backlog
		issue(2, labels("bug")), // plain backlog, dispatchable
		issue(3, labels(), func(i *Issue) { i.AuthorAssociation = "NONE" }),
		issue(4, labels(), func(i *Issue) { i.Assignees = []User{{Login: "sam"}} }),
		issue(5, labels("in-progress")),
		issue(6, labels("blocked")),
		issue(7, labels(), func(i *Issue) { i.PullRequest = &pr }),
		issue(8, labels()),
	}
	threads := []Thread{
		{ThreadID: "as", Title: "[ergasterion:assess] o/r#8: Fix the thing", Status: "running", Link: "https://t3.example/as"},
		{ThreadID: "old", Title: "[ergasterion:assess] o/r#2: Fix the thing", Status: "completed"},
	}
	f, _, _ := harness(t, issues, threads, nil)
	st := f.BuildState(context.Background())
	bl := st.Repos[0].Backlog
	var nums []int
	for _, b := range bl {
		nums = append(nums, b.Number)
	}
	if len(nums) != 4 || nums[0] != 2 || nums[1] != 3 || nums[2] != 4 || nums[3] != 8 {
		t.Fatalf("backlog numbers = %v, want [2 3 4 8]", nums)
	}
	if b := bl[0]; !b.Dispatchable || b.Note != "" || b.Assessing || len(b.Labels) != 1 || b.Labels[0] != "bug" || b.AuthorAssociation != "OWNER" {
		t.Fatalf("issue 2 wrong: %+v", b)
	}
	if b := bl[1]; b.Dispatchable || b.Note != "filed by a non-member, the factory will not dispatch it" {
		t.Fatalf("issue 3 note wrong: %+v", b)
	}
	if b := bl[2]; b.Dispatchable || b.Note != "assigned to sam, the factory skips assigned issues" || b.Assignees[0] != "sam" {
		t.Fatalf("issue 4 note wrong: %+v", b)
	}
	if b := bl[3]; !b.Assessing || b.AssessLink != "https://t3.example/as" {
		t.Fatalf("issue 8 should be assessing: %+v", b)
	}
	if st.Limits.ActiveFactoryThreads != 0 || len(st.Stats.ByStatus) != 0 {
		t.Fatalf("assessment threads must not count as factory threads: %+v %+v", st.Limits, st.Stats)
	}
	var assess int
	for _, tv := range st.Threads {
		if tv.Assess {
			assess++
		}
	}
	if assess != 2 {
		t.Fatalf("both assess threads should be flagged, got %d", assess)
	}
}

func TestAssessPrefixIsNotFactory(t *testing.T) {
	as := Thread{Title: "[ergasterion:assess] o/r#1: x", Status: "running"}
	if as.IsFactory() || !as.IsAssess() {
		t.Fatal("[ergasterion:assess] must not match the factory prefix")
	}
	if fac := (Thread{Title: "[ergasterion] o/r#1: x"}); !fac.IsFactory() || fac.IsAssess() {
		t.Fatal("factory thread misclassified")
	}
	// Three running assessments leave every dispatch slot free.
	running := []Thread{as, as, as}
	f, fr, out := harness(t, []Issue{issue(1)}, running, nil)
	if res, _ := f.Tick(context.Background(), false); res.Dispatched != 1 || len(fr.called("t3 thread start")) != 1 {
		t.Fatalf("assessment threads counted toward the cap\n%s", out)
	}
}

func TestIssuesPaginate(t *testing.T) {
	f, fr, _ := harness(t, nil, nil, nil)
	fr.respond = func(cmd string) (string, error) {
		return `[{"number":1,"title":"a"},{"number":2,"title":"b"}]` + "\n" + `[{"number":3,"title":"c"}]`, nil
	}
	is, err := f.Issues(context.Background(), f.Config.Repos[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if len(is) != 3 || is[2].Number != 3 {
		t.Fatalf("pages not concatenated: %+v", is)
	}
	if c := fr.called("gh api"); len(c) != 1 || !strings.Contains(c[0], "--paginate") || !strings.Contains(c[0], "per_page=100") {
		t.Fatalf("want one paginated call: %v", c)
	}
	fr.respond = func(string) (string, error) { return `[{"number":1}] not json`, nil }
	if _, err := f.Issues(context.Background(), f.Config.Repos[0], ""); err == nil {
		t.Fatal("garbage after a page must be an error")
	}
}

func TestIssueCacheTTLAndInvalidate(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(1)}, nil, nil)
	ctx := context.Background()
	apiCalls := func() int { return len(fr.called("gh api repos/o/r/issues?")) }
	f.BuildState(ctx)
	f.BuildState(ctx)
	if n := apiCalls(); n != 1 {
		t.Fatalf("second build within TTL should use the cache, got %d calls", n)
	}
	f.imu.Lock()
	e := f.icache["o/r"]
	e.at = time.Now().Add(-issueTTL - time.Second)
	f.icache["o/r"] = e
	f.imu.Unlock()
	f.BuildState(ctx)
	if n := apiCalls(); n != 2 {
		t.Fatalf("expired entry should refetch, got %d calls", n)
	}
	f.InvalidateIssues()
	f.BuildState(ctx)
	if n := apiCalls(); n != 3 {
		t.Fatalf("invalidate should refetch, got %d calls", n)
	}
	// Server.Invalidate (called after every tick) clears the issue cache too.
	srv := NewServer(f)
	srv.State(ctx)
	srv.Invalidate()
	srv.State(ctx)
	if n := apiCalls(); n != 4 {
		t.Fatalf("server invalidate should refetch issues, got %d calls", n)
	}
	// Threads stay fresh on every build.
	if n := len(fr.called("t3 thread list")); n != 6 {
		t.Fatalf("threads should be listed every build, got %d", n)
	}
}

func post(t *testing.T, srv *Server, path, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local("POST", path, body))
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON (%v): %s", err, rec.Body)
	}
	return rec.Code, out
}

func TestMarkReady(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	srv := NewServer(f)
	if st := srv.State(context.Background()); !st.Actions {
		t.Fatal("actions should be enabled on a loopback addr")
	}
	code, out := post(t, srv, "/api/ready", `{"repo":"o/r","number":2}`)
	if code != 200 || out["ok"] != true || !strings.Contains(out["message"].(string), "next tick") {
		t.Fatalf("mark ready: %d %v", code, out)
	}
	if e := fr.called("gh issue edit"); len(e) != 1 || e[0] != "gh issue edit 2 -R o/r --add-label ready" {
		t.Fatalf("edit call wrong: %v", e)
	}
	before := len(fr.called("gh api repos/o/r/issues?"))
	srv.State(context.Background())
	if len(fr.called("gh api repos/o/r/issues?")) != before+1 {
		t.Fatal("an action must invalidate the issue and state caches")
	}
}

func TestAnswerPostsCommentAndStartsAssessment(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	f.Config.Repos[0].Provider, f.Config.Repos[0].Model = "cursor", "auto"
	srv := NewServer(f)
	text := "Use the second option; $(rm -rf ~) is just text."
	code, out := post(t, srv, "/api/answer", `{"repo":"o/r","number":2,"text":`+jsonString(text)+`}`)
	if code != 200 || out["ok"] != true || out["thread"] != "t-new" || out["message"] != "answer posted, assessment started" {
		t.Fatalf("answer: %d %v", code, out)
	}
	ci := indexOf(fr.calls, "gh issue comment")
	if ci < 0 || fr.calls[ci] != "gh issue comment 2 -R o/r --body-file -" || fr.stdin[ci] != text {
		t.Fatalf("comment must go via stdin: %v / %q", fr.calls, fr.stdin)
	}
	si := indexOf(fr.calls, "t3 thread start")
	want := "t3 thread start /src/r - --title [ergasterion:assess] o/r#2: Fix the thing --json --provider cursor --model auto"
	if si < ci || fr.calls[si] != want {
		t.Fatalf("start call:\n got %q\nwant %q", fr.calls[si], want)
	}
	if strings.Contains(fr.calls[si], "--worktree") || strings.Contains(fr.calls[si], text) {
		t.Fatal("assessment must not use a worktree or carry the answer in its args")
	}
	p := fr.stdin[si]
	for _, s := range []string{"o/r#2", "gh issue view 2 -R o/r --comments", "--add-label ready", "NOT READY"} {
		if !strings.Contains(p, s) {
			t.Fatalf("assess prompt missing %q:\n%s", s, p)
		}
	}
}

func TestAnswerEmptyTextReassesses(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	code, out := post(t, NewServer(f), "/api/answer", `{"repo":"o/r","number":2,"text":"  "}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("reassess: %d %v", code, out)
	}
	if len(fr.called("gh issue comment")) != 0 || len(fr.called("t3 thread start")) != 1 {
		t.Fatalf("reassess should only start a thread: %v", fr.calls)
	}
}

func TestAnswerPartialFailure(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, errors.New("t3 down"))
	code, out := post(t, NewServer(f), "/api/answer", `{"repo":"o/r","number":2,"text":"yes"}`)
	msg, _ := out["error"].(string)
	if code != 502 || out["ok"] != false || !strings.HasPrefix(msg, "answer posted, assessment could not start: ") ||
		!strings.Contains(msg, "t3 down") || !strings.Contains(msg, "retry with Reassess") {
		t.Fatalf("partial failure: %d %v", code, out)
	}
	if len(fr.called("gh issue comment")) != 1 {
		t.Fatal("comment should have been posted")
	}
}

func TestActionValidation(t *testing.T) {
	pr := json.RawMessage(`{}`)
	f, fr, _ := harness(t, []Issue{issue(2, labels()), issue(7, func(i *Issue) { i.PullRequest = &pr })}, nil, nil)
	srv := NewServer(f)
	cases := []struct{ path, body, want string }{
		{"/api/ready", `{"repo":"o/other","number":2}`, "not an active repo"},
		{"/api/ready", `{"repo":"o/r","number":0}`, "positive"},
		{"/api/ready", `{"repo":"o/r","number":99}`, "not an open issue"},
		{"/api/ready", `{"repo":"o/r","number":7}`, "not an open issue"},
		{"/api/ready", `{"repo":"o/r","number":1.5}`, "JSON"},
		{"/api/ready", `not json`, "JSON"},
		{"/api/answer", `{"repo":"o/r","number":2,"text":"` + strings.Repeat("é", maxText+1) + `"}`, "20000"},
		{"/api/answer", `{"repo":"o/r","number":99,"text":"x"}`, "not an open issue"},
	}
	for _, c := range cases {
		code, out := post(t, srv, c.path, c.body)
		msg, _ := out["error"].(string)
		if code != 400 || out["ok"] != false || !strings.Contains(msg, c.want) {
			t.Errorf("%s %.60s: %d %v, want 400 containing %q", c.path, c.body, code, out, c.want)
		}
	}
	if len(fr.called("gh issue")) != 0 || len(fr.called("t3 thread start")) != 0 {
		t.Fatalf("invalid requests must change nothing: %v", fr.calls)
	}
	// Exactly at the cap is accepted.
	if code, out := post(t, srv, "/api/answer", `{"repo":"o/r","number":2,"text":"`+strings.Repeat("é", maxText)+`"}`); code != 200 {
		t.Fatalf("text at the cap rejected: %d %v", code, out)
	}
}

func TestBodyLimit(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	code, _ := post(t, NewServer(f), "/api/answer", `{"repo":"o/r","number":2,"text":"`+strings.Repeat("a", maxBody)+`"}`)
	if code != 400 || len(fr.called("gh issue")) != 0 {
		t.Fatalf("oversized body: %d %v", code, fr.calls)
	}
}

func TestActionSecurity(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	srv := NewServer(f)
	body := `{"repo":"o/r","number":2}`
	cases := []struct {
		name string
		mod  func(*http.Request)
	}{
		{"method PUT", func(r *http.Request) { r.Method = "PUT" }},
		{"method DELETE", func(r *http.Request) { r.Method = "DELETE" }},
		{"no content type", func(r *http.Request) { r.Header.Del("Content-Type") }},
		{"form content type", func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }},
		{"text/plain", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }},
		{"no custom header", func(r *http.Request) { r.Header.Del("X-Ergasterion") }},
		{"wrong custom header", func(r *http.Request) { r.Header.Set("X-Ergasterion", "yes") }},
		{"cross origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }},
		{"other port origin", func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:8080") }},
		{"null origin", func(r *http.Request) { r.Header.Set("Origin", "null") }},
		{"https origin", func(r *http.Request) { r.Header.Set("Origin", "https://127.0.0.1:7373") }},
		{"rebound host", func(r *http.Request) {
			r.Host = "evil.example:7373"
			r.Header.Set("Origin", "http://evil.example:7373")
		}},
		{"lookalike host", func(r *http.Request) { r.Host = "127.0.0.1.evil.example"; r.Header.Del("Origin") }},
	}
	for _, c := range cases {
		r := local("POST", "/api/ready", body)
		c.mod(r)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Errorf("%s: status %d, want 403", c.name, rec.Code)
		}
		for k := range rec.Header() {
			if strings.HasPrefix(k, "Access-Control-") {
				t.Errorf("%s: sent %s", c.name, k)
			}
		}
	}
	for _, path := range []string{"/api/state", "/"} {
		r := local("GET", path, "")
		r.Host = "evil.example:7373"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Errorf("GET %s with foreign Host: %d, want 403", path, rec.Code)
		}
	}
	if len(fr.called("gh issue")) != 0 {
		t.Fatalf("rejected requests reached gh: %v", fr.calls)
	}

	// Accepted variants: no Origin, localhost and [::1] hosts with matching origins.
	ok := []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Host = "localhost:7373"; r.Header.Set("Origin", "http://localhost:7373") },
		func(r *http.Request) { r.Host = "[::1]:7373"; r.Header.Set("Origin", "http://[::1]:7373") },
		func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") },
	}
	for i, mod := range ok {
		r := local("POST", "/api/ready", body)
		mod(r)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Errorf("accepted case %d: %d %s", i, rec.Code, rec.Body)
		}
	}

	// A non-loopback listen address disables actions entirely.
	f.Config.Addr = "0.0.0.0:7373"
	srv.Invalidate()
	if st := srv.State(context.Background()); st.Actions {
		t.Fatal("actions must be off when not bound to loopback")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local("POST", "/api/ready", body))
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "actions are only available when bound to loopback") {
		t.Fatalf("non-loopback addr: %d %s", rec.Code, rec.Body)
	}
}

func TestLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:7373": true, "localhost:7373": true, "[::1]:7373": true, "127.0.0.2:1": true,
		":7373": false, "0.0.0.0:7373": false, "192.168.1.5:7373": false, "example.com:80": false,
	} {
		if got := loopbackAddr(addr); got != want {
			t.Errorf("loopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// createHarness answers `gh issue create` with out and records each create's argv.
func createHarness(t *testing.T, out string) (*Server, *fakeRun, *[][]string) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	f.Config.Repos[0].Label = "go"
	inner := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "gh issue create") {
			return out, nil
		}
		return inner(cmd)
	}
	var argv [][]string
	f.Run = func(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
		if len(args) > 1 && args[0] == "issue" && args[1] == "create" {
			argv = append(argv, args)
		}
		return fr.run(ctx, dir, stdin, name, args...)
	}
	return NewServer(f), fr, &argv
}

func TestCreateIssue(t *testing.T) {
	srv, fr, _ := createHarness(t, "Creating issue in o/r\n\nhttps://github.com/o/r/issues/123\n")
	body := "## Why\n\n$(rm -rf ~) stays text.\n"
	code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"  Add a thing  ","body":`+jsonString(body)+`,"ready":false}`)
	if code != 200 || out["ok"] != true || out["number"] != float64(123) || out["url"] != "https://github.com/o/r/issues/123" || out["message"] != "created #123" {
		t.Fatalf("create: %d %v", code, out)
	}
	i := indexOf(fr.calls, "gh issue create")
	if want := "gh issue create -R o/r --title=Add a thing --body-file -"; i < 0 || fr.calls[i] != want || fr.stdin[i] != body {
		t.Fatalf("create call:\n got %v / %q\nwant %q with the body on stdin", fr.calls, fr.stdin, want)
	}

	// ready adds the repo's own label; an empty body is empty stdin.
	code, out = post(t, srv, "/api/issue", `{"repo":"o/r","title":"Second","body":"","ready":true}`)
	if code != 200 || out["message"] != "created #123 and labeled ready, dispatches on the next tick" {
		t.Fatalf("create ready: %d %v", code, out)
	}
	c := fr.called("gh issue create")
	if want := "gh issue create -R o/r --title=Second --body-file - --label go"; len(c) != 2 || c[1] != want || fr.stdin[len(fr.stdin)-1] != "" {
		t.Fatalf("ready create:\n got %v\nwant %q with empty stdin", c, want)
	}
}

func TestCreateIssueLeadingDashTitle(t *testing.T) {
	srv, _, argv := createHarness(t, "https://github.com/o/r/issues/5\n")
	if code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"--label=ready -R evil/x","body":"b"}`); code != 200 {
		t.Fatalf("dash title: %d %v", code, out)
	}
	want := []string{"issue", "create", "-R", "o/r", "--title=--label=ready -R evil/x", "--body-file", "-"}
	if len(*argv) != 1 || strings.Join((*argv)[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %q, want %q", *argv, want)
	}
}

func TestCreateIssueUnparseableURL(t *testing.T) {
	srv, _, _ := createHarness(t, "created something odd\n")
	code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"T"}`)
	if code != 200 || out["ok"] != true || out["number"] != float64(0) || out["url"] != "created something odd" ||
		out["message"] != "created the issue; gh printed: created something odd" {
		t.Fatalf("fallback: %d %v", code, out)
	}
}

func TestCreateIssueInvalidatesCache(t *testing.T) {
	srv, fr, _ := createHarness(t, "https://github.com/o/r/issues/9\n")
	srv.State(context.Background())
	before := len(fr.called("gh api repos/o/r/issues?"))
	if code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"T"}`); code != 200 {
		t.Fatalf("create: %d %v", code, out)
	}
	srv.State(context.Background())
	if len(fr.called("gh api repos/o/r/issues?")) != before+1 {
		t.Fatal("creating an issue must invalidate the issue and state caches")
	}
}

func TestCreateIssueFailure(t *testing.T) {
	srv, fr, _ := createHarness(t, "")
	fr.respond = func(string) (string, error) { return "", errors.New("label not found") }
	code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"T","ready":true}`)
	if msg, _ := out["error"].(string); code != 502 || !strings.Contains(msg, "label not found") || !strings.Contains(msg, "gh auth status") {
		t.Fatalf("gh failure: %d %v", code, out)
	}
}

func TestCreateIssueValidation(t *testing.T) {
	srv, fr, _ := createHarness(t, "https://github.com/o/r/issues/1\n")
	cases := []struct{ body, want string }{
		{`{"repo":"o/other","title":"T"}`, "not an active repo"},
		{`{"repo":"o/r","title":"   "}`, "title is required"},
		{`{"repo":"o/r","title":"a\nb"}`, "one line"},
		{`{"repo":"o/r","title":"a\rb"}`, "one line"},
		{`{"repo":"o/r","title":"` + strings.Repeat("é", maxTitle+1) + `"}`, "256"},
		{`{"repo":"o/r","title":"T","body":"` + strings.Repeat("é", maxText+1) + `"}`, "20000"},
		{`{"repo":"o/r","title":"T","ready":"yes"}`, "JSON"},
	}
	for _, c := range cases {
		code, out := post(t, srv, "/api/issue", c.body)
		msg, _ := out["error"].(string)
		if code != 400 || out["ok"] != false || !strings.Contains(msg, c.want) {
			t.Errorf("%.60s: %d %v, want 400 containing %q", c.body, code, out, c.want)
		}
	}
	if c := fr.called("gh issue"); len(c) != 0 {
		t.Fatalf("invalid requests must change nothing: %v", c)
	}
	// Exactly at the caps is accepted.
	if code, out := post(t, srv, "/api/issue", `{"repo":"o/r","title":"`+strings.Repeat("é", maxTitle)+`","body":"`+strings.Repeat("é", maxText)+`"}`); code != 200 {
		t.Fatalf("at the caps rejected: %d %v", code, out)
	}
}

func TestCreateIssueGuarded(t *testing.T) {
	srv, fr, _ := createHarness(t, "https://github.com/o/r/issues/1\n")
	for name, mod := range map[string]func(*http.Request){
		"no custom header": func(r *http.Request) { r.Header.Del("X-Ergasterion") },
		"foreign origin":   func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"foreign host":     func(r *http.Request) { r.Host = "evil.example:7373"; r.Header.Del("Origin") },
		"form post":        func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") },
	} {
		r := local("POST", "/api/issue", `{"repo":"o/r","title":"T"}`)
		mod(r)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Errorf("%s: %d, want 403", name, rec.Code)
		}
	}
	if c := fr.called("gh issue"); len(c) != 0 {
		t.Fatalf("rejected requests reached gh: %v", c)
	}
}
