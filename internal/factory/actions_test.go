package factory

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMarkReadyClearsBlockedLabel(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(6, labels("blocked"))}, nil, nil)
	srv := NewServer(f)
	code, out := post(t, srv, "/api/ready", `{"repo":"o/r","number":6}`)
	if code != 200 || out["ok"] != true || out["unblocked"] != true || !strings.Contains(out["message"].(string), "unblocked") {
		t.Fatalf("mark ready blocked: %d %v", code, out)
	}
	e := fr.called("gh issue edit")
	if len(e) != 1 || e[0] != "gh issue edit 6 -R o/r --add-label ready --remove-label blocked" {
		t.Fatalf("edit call wrong: %v", e)
	}
}

func TestUnready(t *testing.T) {
	issues := []Issue{
		issue(1, labels("ready")),
		issue(2, labels("ready", "deps-ok")),
		issue(3, labels("blocked")),
		issue(4, labels("in-progress")),
		issue(5, labels()),
	}
	f, fr, _ := harness(t, issues, nil, nil)
	srv := NewServer(f)

	code, out := post(t, srv, "/api/unready", `{"repo":"o/r","number":1}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("unready ready: %d %v", code, out)
	}
	code, out = post(t, srv, "/api/unready", `{"repo":"o/r","number":2}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("unready held+deps-ok: %d %v", code, out)
	}
	code, out = post(t, srv, "/api/unready", `{"repo":"o/r","number":3}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("unready blocked: %d %v", code, out)
	}
	edits := fr.called("gh issue edit")
	if len(edits) != 3 ||
		edits[0] != "gh issue edit 1 -R o/r --remove-label ready" ||
		edits[1] != "gh issue edit 2 -R o/r --remove-label ready --remove-label deps-ok" ||
		edits[2] != "gh issue edit 3 -R o/r --remove-label blocked" {
		t.Fatalf("unexpected edits: %v", edits)
	}

	// Reject in-progress and plain backlog issues.
	code, out = post(t, srv, "/api/unready", `{"repo":"o/r","number":4}`)
	if code != 400 || !strings.Contains(out["error"].(string), "Kick out") {
		t.Fatalf("unready in-progress should be 400: %d %v", code, out)
	}
	code, out = post(t, srv, "/api/unready", `{"repo":"o/r","number":5}`)
	if code != 400 || !strings.Contains(out["error"].(string), "already in the backlog") {
		t.Fatalf("unready backlog should be 400: %d %v", code, out)
	}
}

func TestKickOutRemovesLabelsClosesFactoryPRsAndStopsThreads(t *testing.T) {
	issues := []Issue{issue(10, labels("ready", "in-progress", "deps-ok"))}
	threads := []Thread{
		{
			ThreadID:     "t-active",
			Title:        "[ergasterion] o/r#10: Fix the thing",
			Status:       "running",
			PullRequests: json.RawMessage(`[{"repository":"o/r","number":101,"url":"https://github.com/o/r/pull/101","state":"open"},{"repository":"o/r","number":99,"url":"https://github.com/o/r/pull/99","state":"merged"}]`),
		},
		{
			ThreadID: "t-done",
			Title:    "[ergasterion] o/r#10: Fix the thing",
			Status:   "completed",
			Settled:  false,
		},
		{
			ThreadID: "t-other",
			Title:    "[ergasterion] o/r#11: Unrelated",
			Status:   "running",
		},
	}
	f, fr, _ := harness(t, issues, threads, nil)
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "gh api graphql") {
			return `{"data":{"repository":{"pullRequests":{"nodes":[
				{"number":102,"title":"factory branch pr","url":"https://github.com/o/r/pull/102","isDraft":false,"state":"OPEN","headRefName":"10_fix-the-thing"},
				{"number":103,"title":"human pr","url":"https://github.com/o/r/pull/103","isDraft":false,"state":"OPEN","headRefName":"feat/manual"}
			]}}}}`, nil
		}
		return prev(cmd)
	}
	srv := NewServer(f)
	code, out := post(t, srv, "/api/kick", `{"repo":"o/r","number":10,"text":"Pausing for redesign"}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("kick out: %d %v", code, out)
	}

	// Labels must be removed before comment, PR close, or thread send.
	ei := indexOf(fr.calls, "gh issue edit 10")
	ci := indexOf(fr.calls, "gh issue comment 10")
	pi := indexOf(fr.calls, "gh pr close 101")
	pi2 := indexOf(fr.calls, "gh pr close 102")
	si := indexOf(fr.calls, "t3 thread send t-active")
	sti := indexOf(fr.calls, "t3 thread settle t-done")
	if ei < 0 || ci < 0 || pi < 0 || pi2 < 0 || si < 0 || sti < 0 {
		t.Fatalf("missing expected calls: %v", fr.calls)
	}
	if !(ei < ci && ei < pi && ei < si) {
		t.Fatalf("label removal must happen first: %v", fr.calls)
	}
	if fr.calls[ei] != "gh issue edit 10 -R o/r --remove-label in-progress --remove-label ready --remove-label deps-ok" {
		t.Fatalf("label edit call wrong: %s", fr.calls[ei])
	}
	if fr.stdin[ci] != "Pausing for redesign" {
		t.Fatalf("comment stdin wrong: %q", fr.stdin[ci])
	}
	if !strings.Contains(fr.stdin[si], "Stop work on o/r#10") {
		t.Fatalf("stop message wrong: %q", fr.stdin[si])
	}
	// Human PR #103, merged PR #99, and unrelated thread t-other must not be touched.
	if len(fr.called("gh pr close 103")) != 0 || len(fr.called("gh pr close 99")) != 0 || len(fr.called("t3 thread send t-other")) != 0 {
		t.Fatalf("unexpected calls on unrelated PR/thread: %v", fr.calls)
	}
}

func TestKickOutClosePRFalseAndPartialFailure(t *testing.T) {
	issues := []Issue{issue(12, labels("in-progress"))}
	threads := []Thread{
		{
			ThreadID:     "t-active",
			Title:        "[ergasterion] o/r#12: Something",
			Status:       "waiting",
			PullRequests: json.RawMessage(`[{"repository":"o/r","number":120,"state":"open"}]`),
		},
	}
	f, fr, _ := harness(t, issues, threads, nil)
	prev := fr.respond
	fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "t3 thread send") {
			return "", errors.New("t3 offline")
		}
		return prev(cmd)
	}
	srv := NewServer(f)
	code, out := post(t, srv, "/api/kick", `{"repo":"o/r","number":12,"closePR":false}`)
	if code != 200 || out["ok"] != true {
		t.Fatalf("kick out partial failure should still report ok with warnings: %d %v", code, out)
	}
	if len(fr.called("gh pr close")) != 0 {
		t.Fatalf("closePR=false must not close PRs: %v", fr.calls)
	}
	if !strings.Contains(out["message"].(string), "t3 offline") {
		t.Fatalf("expected warning in message: %v", out)
	}

	// Label edit failure aborts before closing PRs or messaging threads.
	f2, fr2, _ := harness(t, issues, threads, nil)
	prev2 := fr2.respond
	fr2.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "gh issue edit") {
			return "", errors.New("gh denied")
		}
		return prev2(cmd)
	}
	code, out = post(t, NewServer(f2), "/api/kick", `{"repo":"o/r","number":12}`)
	if code != 502 || !strings.Contains(out["error"].(string), "nothing was changed") {
		t.Fatalf("label edit failure should return 502: %d %v", code, out)
	}
	if len(fr2.called("gh pr close")) != 0 || len(fr2.called("t3 thread send")) != 0 {
		t.Fatalf("failed label removal must not close PRs or stop threads: %v", fr2.calls)
	}
}

func TestUnreadyAndKickValidationAndGuards(t *testing.T) {
	f, fr, _ := harness(t, []Issue{issue(2, labels())}, nil, nil)
	srv := NewServer(f)

	// Plain backlog issue cannot be kicked out.
	code, out := post(t, srv, "/api/kick", `{"repo":"o/r","number":2}`)
	if code != 400 || !strings.Contains(out["error"].(string), "not in progress or ready") {
		t.Fatalf("kick backlog should return 400: %d %v", code, out)
	}
	for _, path := range []string{"/api/unready", "/api/kick"} {
		for name, mod := range map[string]func(*http.Request){
			"no custom header": func(r *http.Request) { r.Header.Del("X-Ergasterion") },
			"foreign origin":   func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
			"foreign host":     func(r *http.Request) { r.Host = "evil.example:7373"; r.Header.Del("Origin") },
		} {
			r := local("POST", path, `{"repo":"o/r","number":2}`)
			mod(r)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, r)
			if rec.Code != 403 {
				t.Errorf("%s %s: status %d, want 403", path, name, rec.Code)
			}
		}
	}
	if len(fr.called("gh issue edit")) != 0 {
		t.Fatalf("rejected requests reached gh: %v", fr.calls)
	}
}
