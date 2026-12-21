package factory

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestOrderQueue(t *testing.T) {
	repos := []Repo{{Name: "o/a"}, {Name: "o/b"}, {Name: "o/c"}}
	c := func(repo string, n int) candidate { return candidate{Repo{Name: repo}, issue(n)} } // created on day n
	// Deliberately not in config or creation order.
	multi := []candidate{c("o/c", 6), c("o/a", 5), c("o/b", 4), c("o/a", 3), c("o/b", 2), c("o/a", 1)}
	cases := []struct {
		name  string
		cands []candidate
		saved []string
		want  []string // "*" marks a pinned entry
	}{
		{"empty order: round-robin in config order, oldest first per repo", multi, nil,
			[]string{"o/a#1", "o/b#2", "o/c#6", "o/a#3", "o/b#4", "o/a#5"}},
		{"saved order first, rest round-robin", multi, []string{"o/b#4", "o/a#5"},
			[]string{"o/b#4*", "o/a#5*", "o/a#1", "o/b#2", "o/c#6", "o/a#3"}},
		{"stale and duplicate refs ignored", multi, []string{"o/a#99", "x/y#1", "o/c#6", "o/c#6", "o/a#3"},
			[]string{"o/c#6*", "o/a#3*", "o/a#1", "o/b#2", "o/a#5", "o/b#4"}},
		{"everything placed", multi, []string{"o/a#5", "o/a#3", "o/a#1", "o/b#4", "o/b#2", "o/c#6"},
			[]string{"o/a#5*", "o/a#3*", "o/a#1*", "o/b#4*", "o/b#2*", "o/c#6*"}},
		{"single repo is oldest first", []candidate{c("o/b", 9), c("o/b", 2), c("o/b", 5)}, nil,
			[]string{"o/b#2", "o/b#5", "o/b#9"}},
		{"no candidates", nil, []string{"o/a#1"}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := []string{}
			for _, q := range orderQueue(tc.cands, tc.saved, repos) {
				s := fmt.Sprintf("%s#%d", q.repo.Name, q.issue.Number)
				if q.pinned {
					s += "*"
				}
				got = append(got, s)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %v\nwant %v", got, tc.want)
			}
		})
	}
}

// twoRepos is harness plus a second repo o/s with its own issues; StateDir is a temp dir.
func twoRepos(t *testing.T, r, s []Issue, routes map[string]string) (*Factory, *fakeRun, *strings.Builder) {
	t.Helper()
	f, fr, out := depHarness(t, r, routes)
	f.StateDir = t.TempDir()
	f.Config.Repos = append(f.Config.Repos, Repo{Path: "/src/s", Name: "o/s", DefaultBranch: "main", Label: "ready"})
	sJSON := string(mustJSON(s))
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "gh api repos/o/s/issues?") {
			return sJSON, nil
		}
		return prev(cmd)
	}
	return f, fr, out
}

func writeOrder(t *testing.T, f *Factory, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.StateDir, "queue-order.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// started returns "repo#N" for each `t3 thread start`, in call order.
func started(fr *fakeRun) []string {
	var got []string
	for _, c := range fr.called("t3 thread start") {
		_, rest, _ := strings.Cut(c, "--title [ergasterion] ")
		ref, _, _ := strings.Cut(rest, ":")
		got = append(got, ref)
	}
	return got
}

func TestTickDispatchesInSavedOrderUnderCap(t *testing.T) {
	f, fr, out := twoRepos(t, []Issue{issue(1), issue(2), issue(3)}, []Issue{issue(4), issue(5)}, nil)
	f.Config.MaxConcurrent = 3
	writeOrder(t, f, `["o/s#5","o/r#3"]`)
	res, err := f.Tick(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"o/s#5", "o/r#3", "o/r#1"}; res.Dispatched != 3 || !reflect.DeepEqual(started(fr), want) {
		t.Fatalf("starts = %v, want %v\n%s", started(fr), want, out)
	}
	for _, ref := range []string{"o/s#4", "o/r#2"} {
		if !strings.Contains(out.String(), "defer "+ref+": working limit (3) reached") {
			t.Fatalf("%s should be deferred:\n%s", ref, out)
		}
	}
	// The tick reads the file but never rewrites it.
	if b, _ := os.ReadFile(filepath.Join(f.StateDir, "queue-order.json")); string(b) != `["o/s#5","o/r#3"]` {
		t.Fatalf("tick rewrote the order file: %s", b)
	}
}

func TestTickRoundRobinWithoutOrder(t *testing.T) {
	f, fr, out := twoRepos(t, []Issue{issue(1), issue(2), issue(3)}, []Issue{issue(4), issue(5)}, nil)
	f.Config.MaxConcurrent = 10
	f.Tick(context.Background(), false)
	if want := []string{"o/r#1", "o/s#4", "o/r#2", "o/s#5", "o/r#3"}; !reflect.DeepEqual(started(fr), want) {
		t.Fatalf("starts = %v, want %v\n%s", started(fr), want, out)
	}
}

func TestTickPinnedHeldIssueStaysHeld(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/9": `{"number":9,"state":"open"}`}
	f, fr, out := twoRepos(t, []Issue{issue(1, body("Needs #9")), issue(2)}, []Issue{issue(3)}, routes)
	f.Config.MaxConcurrent = 1
	writeOrder(t, f, `["o/r#1","o/s#3"]`)
	res, _ := f.Tick(context.Background(), false)
	if want := []string{"o/s#3"}; res.Dispatched != 1 || !reflect.DeepEqual(started(fr), want) {
		t.Fatalf("starts = %v, want %v\n%s", started(fr), want, out)
	}
	if !strings.Contains(out.String(), "hold o/r#1: waiting on #9 (open)") || !strings.Contains(out.String(), "defer o/r#2") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestTickToleratesCorruptOrderFile(t *testing.T) {
	f, fr, out := twoRepos(t, []Issue{issue(1)}, []Issue{issue(2)}, nil)
	writeOrder(t, f, `{not json`)
	res, err := f.Tick(context.Background(), false)
	if err != nil || res.Dispatched != 2 || !reflect.DeepEqual(started(fr), []string{"o/r#1", "o/s#2"}) {
		t.Fatalf("corrupt order must fall back to the default order: %v %v\n%s", err, started(fr), out)
	}
	if strings.Count(out.String(), "queue-order.json") != 1 {
		t.Fatalf("want one warning naming the file:\n%s", out)
	}
}

func TestStateQueueMatchesDispatch(t *testing.T) {
	routes := map[string]string{"gh api repos/o/r/issues/9": `{"number":9,"state":"open"}`}
	f, _, out := twoRepos(t,
		[]Issue{issue(1), issue(2, body("Needs #9")), issue(3), issue(6, labels("bug")), issue(7, labels("ready", "in-progress"))},
		[]Issue{issue(4), issue(5)}, routes)
	f.Config.MaxConcurrent = 100
	writeOrder(t, f, `["o/r#3","o/r#2","o/r#99"]`)
	st := f.BuildState(context.Background())
	var fromState []string
	for i, q := range st.Queue {
		if q.Position != i+1 || q.URL == "" || q.Title == "" {
			t.Fatalf("entry %d wrong: %+v", i, q)
		}
		fromState = append(fromState, fmt.Sprintf("%s#%d", q.Repo, q.Number))
	}
	if want := []string{"o/r#3", "o/r#1", "o/s#4", "o/s#5"}; !reflect.DeepEqual(fromState, want) {
		t.Fatalf("state queue = %v, want %v", fromState, want)
	}
	if !st.Queue[0].Pinned || st.Queue[1].Pinned {
		t.Fatalf("pinned flags wrong: %+v", st.Queue)
	}
	f.Tick(context.Background(), true)
	var fromTick []string
	for _, l := range strings.Split(out.String(), "\n") {
		if rest, ok := strings.CutPrefix(l, "would dispatch "); ok {
			ref, _, _ := strings.Cut(rest, ":")
			fromTick = append(fromTick, ref)
		}
	}
	if !reflect.DeepEqual(fromState, fromTick) {
		t.Fatalf("dashboard and dispatch disagree:\nstate %v\ntick  %v", fromState, fromTick)
	}
	// Empty list, not null, and a corrupt file is reported once without breaking the build.
	writeOrder(t, f, `nope`)
	st = f.BuildState(context.Background())
	if len(st.Queue) != 4 || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "queue-order.json") {
		t.Fatalf("corrupt file: %d entries, errors %v", len(st.Queue), st.Errors)
	}
	f2, _, _ := harness(t, nil, nil, nil)
	if f2.BuildState(context.Background()).Queue == nil {
		t.Fatal("queue must be an empty list")
	}
}

func TestOrderFileRoundTrip(t *testing.T) {
	f := &Factory{StateDir: filepath.Join(t.TempDir(), "state")}
	if o, err := f.loadOrder(); o != nil || err != nil {
		t.Fatalf("missing file: %v %v", o, err)
	}
	if err := f.saveOrder([]string{"o/r#2", "o/s#1"}); err != nil {
		t.Fatal(err)
	}
	if err := f.saveOrder([]string{"o/s#1", "o/r#2"}); err != nil {
		t.Fatal(err)
	}
	o, err := f.loadOrder()
	if err != nil || !reflect.DeepEqual(o, []string{"o/s#1", "o/r#2"}) {
		t.Fatalf("round trip: %v %v", o, err)
	}
	// Atomic write: only the final file remains, no temp files.
	ents, _ := os.ReadDir(f.StateDir)
	if len(ents) != 1 || ents[0].Name() != "queue-order.json" {
		t.Fatalf("state dir holds %v", ents)
	}
	if err := f.saveOrder(nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.StateDir, "queue-order.json")); strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("empty order should be [], got %s", b)
	}
	if err := os.WriteFile(filepath.Join(f.StateDir, "queue-order.json"), []byte(`[1,2]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if o, err := f.loadOrder(); o != nil || err == nil {
		t.Fatalf("corrupt file: %v %v", o, err)
	}
	if err := (&Factory{}).saveOrder([]string{"o/r#1"}); err == nil {
		t.Fatal("saving without a state dir must fail")
	}
}

func TestQueueOrderEndpoint(t *testing.T) {
	f, fr, _ := twoRepos(t, []Issue{issue(1), issue(2), issue(3, labels("bug"))}, []Issue{issue(4)}, nil)
	srv := NewServer(f)
	srv.State(context.Background())
	before := len(fr.called("gh api repos/o/r/issues?"))
	// o/r#3 is not ready and o/r#99 does not exist: both dropped silently.
	code, out := post(t, srv, "/api/queue-order", `{"order":["o/s#4","o/r#3","o/r#99","o/r#2"]}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("save: %d %v", code, out)
	}
	var got []string
	for _, e := range out["queue"].([]any) {
		m := e.(map[string]any)
		got = append(got, fmt.Sprintf("%v#%v pos=%v pinned=%v", m["repo"], m["number"], m["position"], m["pinned"]))
	}
	want := []string{"o/s#4 pos=1 pinned=true", "o/r#2 pos=2 pinned=true", "o/r#1 pos=3 pinned=false"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queue = %v\nwant %v", got, want)
	}
	if o, _ := f.loadOrder(); !reflect.DeepEqual(o, []string{"o/s#4", "o/r#2"}) {
		t.Fatalf("stored order should be pruned: %v", o)
	}
	if st := srv.State(context.Background()); len(fr.called("gh api repos/o/r/issues?")) != before+1 || len(st.Queue) != 3 || !st.Queue[0].Pinned {
		t.Fatalf("saving must invalidate the state cache: %+v", st.Queue)
	}
	// Reset: an empty list clears the order.
	if code, out := post(t, srv, "/api/queue-order", `{"order":[]}`); code != 200 || out["queue"].([]any)[0].(map[string]any)["pinned"] != false {
		t.Fatalf("reset: %d %v", code, out)
	}
	if o, _ := f.loadOrder(); len(o) != 0 {
		t.Fatalf("reset should store an empty order: %v", o)
	}
	if len(fr.called("gh issue")) != 0 || len(fr.called("t3 thread start")) != 0 {
		t.Fatalf("saving an order must not touch GitHub or T3: %v", fr.calls)
	}
}

func TestQueueOrderValidation(t *testing.T) {
	f, _, _ := twoRepos(t, []Issue{issue(1)}, nil, nil)
	writeOrder(t, f, `["o/r#1"]`)
	srv := NewServer(f)
	many := make([]string, maxOrder+1)
	for i := range many {
		many[i] = jsonString(fmt.Sprintf("o/r#%d", i+1))
	}
	for _, c := range []struct{ body, want string }{
		{`{"order":[` + strings.Join(many, ",") + `]}`, "at most 500"},
		{`{"order":["o/r#1","o/r"]}`, "owner/name#N"},
		{`{"order":["o/r#0"]}`, "owner/name#N"},
		{`{"order":["o/r#-1"]}`, "owner/name#N"},
		{`{"order":["o/r #1"]}`, "owner/name#N"},
		{`{"order":["o/x#1"]}`, "not an active repo"},
		{`{"order":["o/r#1","o/s#2","o/r#1"]}`, "more than once"},
		{`{"order":"o/r#1"}`, "JSON"},
		{`{"order":[1]}`, "JSON"},
	} {
		code, out := post(t, srv, "/api/queue-order", c.body)
		if msg, _ := out["error"].(string); code != 400 || out["ok"] != false || !strings.Contains(msg, c.want) {
			t.Errorf("%.60s: %d %v, want 400 containing %q", c.body, code, out, c.want)
		}
	}
	if o, _ := f.loadOrder(); !reflect.DeepEqual(o, []string{"o/r#1"}) {
		t.Fatalf("rejected requests must not change the order: %v", o)
	}
	// Exactly at the cap is accepted.
	if code, out := post(t, srv, "/api/queue-order", `{"order":[`+strings.Join(many[:maxOrder], ",")+`]}`); code != 200 {
		t.Fatalf("at the cap rejected: %d %v", code, out)
	}
}

func TestQueueOrderGuarded(t *testing.T) {
	f, _, _ := twoRepos(t, []Issue{issue(1)}, nil, nil)
	writeOrder(t, f, `["o/r#1"]`)
	srv := NewServer(f)
	for name, mod := range map[string]func(*http.Request){
		"no custom header": func(r *http.Request) { r.Header.Del("X-Ergasterion") },
		"foreign origin":   func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"foreign host":     func(r *http.Request) { r.Host = "evil.example:7373"; r.Header.Del("Origin") },
		"form post":        func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") },
		"method PUT":       func(r *http.Request) { r.Method = "PUT" },
	} {
		r := local("POST", "/api/queue-order", `{"order":[]}`)
		mod(r)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 403 {
			t.Errorf("%s: %d, want 403", name, rec.Code)
		}
	}
	f.Config.Addr = "0.0.0.0:7373"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local("POST", "/api/queue-order", `{"order":[]}`))
	if rec.Code != 403 {
		t.Errorf("non-loopback addr: %d, want 403", rec.Code)
	}
	if o, _ := f.loadOrder(); !reflect.DeepEqual(o, []string{"o/r#1"}) {
		t.Fatalf("rejected requests changed the order: %v", o)
	}
}
