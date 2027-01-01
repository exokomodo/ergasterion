package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestBuildBoardAllSevenColumns(t *testing.T) {
	issues := []Issue{
		issue(1, labels()),        // backlog
		issue(2, labels("ready")), // ready #1 (pinned)
		issue(3, labels("ready")), // ready #2 (unpinned)
		issue(4, labels("ready"), func(i *Issue) { i.Assignees = []User{{Login: "alice"}} }), // ready skipped
		issue(5, labels("blocked")),      // blocked
		issue(6, labels("ready")),        // held on dep -> blocked
		issue(7, labels("needs-design")), // needs-design -> blocked
		issue(8, labels("in-progress")),  // in_progress (no PR)
		issue(9, labels("in-progress")),  // in_progress (draft PR)
		issue(10, labels("in-progress")), // in_review (open PR)
		issue(11, labels("in-progress")), // merging (merge queue)
		issue(12, labels("in-progress")), // merging (auto merge)
		issue(13, labels("in-progress")), // merging (CLEAN)
	}
	threads := []Thread{
		{ThreadID: "t8", Title: "[ergasterion] o/r#8: working", Status: "running", UpdatedAt: "2026-12-29T10:00:00Z"},
		{ThreadID: "t9", Title: "[ergasterion] o/r#9: draft", Status: "waiting", UpdatedAt: "2026-12-29T10:01:00Z"},
		{ThreadID: "t10", Title: "[ergasterion] o/r#10: review", Status: "waiting", UpdatedAt: "2026-12-29T10:02:00Z"},
		{ThreadID: "t99", Title: "[ergasterion] o/r#99: Shipped feature", Status: "completed", UpdatedAt: "2026-12-29T09:00:00Z",
			PullRequests: json.RawMessage(`[{"repository":"o/r","number":990,"url":"https://github.com/o/r/pull/990","state":"merged"}]`)},
		// Completed thread for still-open issue #1 must not appear in Done.
		{ThreadID: "t1old", Title: "[ergasterion] o/r#1: old attempt", Status: "completed", UpdatedAt: "2026-12-28T09:00:00Z"},
	}
	prs := []PRInfo{
		{Number: 90, URL: "https://github.com/o/r/pull/90", State: "open", Draft: true, HeadRefName: "9_draft"},
		{Number: 100, URL: "https://github.com/o/r/pull/100", State: "open", Draft: false, ReviewDecision: "CHANGES_REQUESTED", ClosingIssues: []int{10}},
		{Number: 110, URL: "https://github.com/o/r/pull/110", State: "open", Draft: false, InMergeQueue: true, MergeQueuePosition: 2, HeadRefName: "11_queue"},
		{Number: 120, URL: "https://github.com/o/r/pull/120", State: "open", Draft: false, AutoMerge: true, Body: "Closes #12"},
		{Number: 130, URL: "https://github.com/o/r/pull/130", State: "open", Draft: false, MergeStateStatus: "CLEAN", ClosingIssues: []int{13}},
	}
	held := map[int][]Blocker{
		6: {{Ref: "#5", URL: "https://github.com/o/r/issues/5", State: "open"}},
	}
	queue := []QueueEntry{
		{Repo: "o/r", Number: 2, Title: "Fix the thing", URL: "https://github.com/o/r/issues/2", Position: 1, Pinned: true},
		{Repo: "o/r", Number: 3, Title: "Fix the thing", URL: "https://github.com/o/r/issues/3", Position: 2, Pinned: false},
	}

	b := buildBoard([]boardRepoData{{
		repo:    Repo{Name: "o/r", Label: "ready"},
		issues:  issues,
		threads: threads,
		prs:     prs,
		held:    held,
	}}, queue, 1)

	nums := func(cs []BoardCard) []int {
		out := make([]int, len(cs))
		for i, c := range cs {
			out[i] = c.Number
		}
		return out
	}
	if got := nums(b.Backlog); len(got) != 1 || got[0] != 1 {
		t.Fatalf("backlog = %v, want [1]", got)
	}
	if got := nums(b.Ready); len(got) != 3 || got[0] != 2 || got[1] != 3 || got[2] != 4 {
		t.Fatalf("ready = %v, want [2 3 4]", got)
	}
	if !b.Ready[0].Pinned || !b.Ready[0].Next || b.Ready[1].Next || b.Ready[2].Substatus != "skipped" {
		t.Fatalf("ready flags wrong: %+v", b.Ready)
	}
	if got := nums(b.Blocked); len(got) != 3 || got[0] != 5 || got[1] != 6 || got[2] != 7 {
		t.Fatalf("blocked = %v, want [5 6 7]", got)
	}
	if b.Blocked[0].Substatus != "blocked" || b.Blocked[1].Substatus != "held" || b.Blocked[2].Substatus != "needs-design" {
		t.Fatalf("blocked substatuses wrong: %+v", b.Blocked)
	}
	if got := nums(b.InProgress); len(got) != 2 || got[0] != 8 || got[1] != 9 {
		t.Fatalf("inProgress = %v, want [8 9]", got)
	}
	if b.InProgress[0].Substatus != "working" || b.InProgress[1].PR == nil || !b.InProgress[1].PR.Draft {
		t.Fatalf("inProgress details wrong: %+v", b.InProgress)
	}
	if got := nums(b.InReview); len(got) != 1 || got[0] != 10 || b.InReview[0].Substatus != "changes-requested" {
		t.Fatalf("inReview wrong: %+v", b.InReview)
	}
	if got := nums(b.Merging); len(got) != 3 || got[0] != 11 || got[1] != 12 || got[2] != 13 {
		t.Fatalf("merging = %v, want [11 12 13]", got)
	}
	if b.Merging[0].Substatus != "merge-queue" || b.Merging[1].Substatus != "auto-merge" || b.Merging[2].Substatus != "ready-to-merge" {
		t.Fatalf("merging substatuses wrong: %+v", b.Merging)
	}
	if got := nums(b.Done); len(got) != 1 || got[0] != 99 || b.Done[0].PR == nil || b.Done[0].PR.Number != 990 {
		t.Fatalf("done wrong: %+v", b.Done)
	}
	emptyJSON, err := json.Marshal(buildBoard(nil, nil, 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(emptyJSON), "null") {
		t.Fatalf("empty board must serialize empty arrays, not null: %s", emptyJSON)
	}
}

func TestBoardGraphQLFallbackToThreadPRs(t *testing.T) {
	issues := []Issue{issue(14, labels("in-progress"))}
	threads := []Thread{{
		ThreadID:     "t14",
		Title:        "[ergasterion] o/r#14: Fallback test",
		Status:       "waiting",
		PullRequests: json.RawMessage(`[{"repository":"o/r","number":140,"url":"https://github.com/o/r/pull/140","state":"open"}]`),
	}}
	f, _, _ := harness(t, issues, threads, nil)
	st := f.BuildState(context.Background())
	if len(st.Board.InReview) != 1 || st.Board.InReview[0].Number != 14 || st.Board.InReview[0].PR == nil || st.Board.InReview[0].PR.Number != 140 {
		t.Fatalf("expected GraphQL fallback to classify #14 into inReview with PR #140, got %+v", st.Board)
	}
}

func TestDashboardHTMLColumnsAndNoViewportHeightUnits(t *testing.T) {
	f, _, _ := harness(t, []Issue{issue(1, labels())}, nil, nil)
	st := f.BuildState(context.Background())
	var buf bytes.Buffer
	if err := WriteSnapshot(&buf, st); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{"Backlog", "Ready", "Blocked / Needs Design", "In Progress", "In Review", "Merging / In Queue", "Done"} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard HTML missing column title %q", want)
		}
	}
	if vhRe := regexp.MustCompile(`\b\d+(?:\.\d+)?[sdl]?v(?:h|b|max)\b`); vhRe.MatchString(html) {
		t.Errorf("dashboard HTML must not use viewport-height CSS units: %v", vhRe.FindAllString(html, -1))
	}
	if strings.Contains(html, "height:100%") || strings.Contains(html, "height: 100%") {
		t.Errorf("dashboard HTML must not use height:100%%")
	}
}

func TestBoardActiveCardsOmitSkipNote(t *testing.T) {
	assigned := func(i *Issue) { i.Assignees = []User{{Login: "jamesaorson"}} }
	issues := []Issue{
		issue(1, labels("in-progress"), assigned),
		issue(2, labels("in-progress"), assigned),
		issue(3, labels("in-progress"), assigned),
		issue(4, labels("ready"), assigned),
		issue(5, labels(), assigned),
	}
	threads := []Thread{
		{ThreadID: "t1", Title: "[ergasterion] o/r#1: wip", Status: "running"},
		{ThreadID: "t2", Title: "[ergasterion] o/r#2: review", Status: "waiting"},
		{ThreadID: "t3", Title: "[ergasterion] o/r#3: merge", Status: "waiting"},
	}
	prs := []PRInfo{
		{Number: 20, URL: "https://github.com/o/r/pull/20", State: "open", Draft: false, ClosingIssues: []int{2}},
		{Number: 30, URL: "https://github.com/o/r/pull/30", State: "open", Draft: false, InMergeQueue: true, ClosingIssues: []int{3}},
	}
	b := buildBoard([]boardRepoData{{
		repo:    Repo{Name: "o/r", Label: "ready"},
		issues:  issues,
		threads: threads,
		prs:     prs,
	}}, nil, 1)

	if len(b.InProgress) != 1 || b.InProgress[0].Note != "" {
		t.Fatalf("inProgress card should omit skip note: %+v", b.InProgress)
	}
	if len(b.InReview) != 1 || b.InReview[0].Note != "" {
		t.Fatalf("inReview card should omit skip note: %+v", b.InReview)
	}
	if len(b.Merging) != 1 || b.Merging[0].Note != "" {
		t.Fatalf("merging card should omit skip note: %+v", b.Merging)
	}
	if len(b.Ready) != 1 || b.Ready[0].Note == "" {
		t.Fatalf("skipped ready card should keep skip note: %+v", b.Ready)
	}
	if len(b.Backlog) != 1 || b.Backlog[0].Note == "" {
		t.Fatalf("backlog card should keep skip note: %+v", b.Backlog)
	}
}
