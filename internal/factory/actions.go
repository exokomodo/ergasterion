package factory

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"
)

// issueTTL is longer than the state cache because issue lists cost one GitHub API call per page
// per repo, and the dashboard polls every few seconds.
const issueTTL = 60 * time.Second

type issueEntry struct {
	at     time.Time
	issues []Issue
}

// openIssues returns the repo's open issues, cached for issueTTL. Errors are not cached.
func (f *Factory) openIssues(ctx context.Context, r Repo) ([]Issue, error) {
	f.imu.Lock()
	e, ok := f.icache[r.Name]
	f.imu.Unlock()
	if ok && time.Since(e.at) < issueTTL {
		return e.issues, nil
	}
	is, err := f.Issues(ctx, r, "")
	if err != nil {
		return nil, err
	}
	f.imu.Lock()
	if f.icache == nil {
		f.icache = map[string]issueEntry{}
	}
	f.icache[r.Name] = issueEntry{time.Now(), is}
	f.imu.Unlock()
	return is, nil
}

// InvalidateIssues drops cached issue lists, permission lookups, PR lookups, and dependency lookups (after a tick or an action changed labels).
func (f *Factory) InvalidateIssues() {
	f.imu.Lock()
	f.icache, f.dcache, f.pcache, f.prcache = nil, nil, nil, nil
	f.imu.Unlock()
}

// titleNumber extracts N from "<prefix> owner/name#N: title" for the given repo.
func titleNumber(title, prefix, repo string) (int, bool) {
	rest, ok := strings.CutPrefix(title, prefix+" "+repo+"#")
	if !ok {
		return 0, false
	}
	num, _, _ := strings.Cut(rest, ":")
	n, err := strconv.Atoi(num)
	return n, err == nil
}

// InputError is a request the caller should fix; the server answers it with 400.
type InputError string

func (e InputError) Error() string { return string(e) }

const (
	maxText  = 20000 // characters, for answers and issue bodies
	maxTitle = 256
)

// activeRepo returns the configured repo named repo.
func (f *Factory) activeRepo(repo string) (Repo, error) {
	for _, c := range f.Config.Repos {
		if c.Name == repo {
			return c, nil
		}
	}
	return Repo{}, InputError(fmt.Sprintf("%q is not an active repo: reload the dashboard, or run `ergasterion repo add <path>`", repo))
}

// target validates that repo is active and number is one of its open issues, using the cached list.
func (f *Factory) target(ctx context.Context, repo string, number int) (Repo, Issue, error) {
	r, err := f.activeRepo(repo)
	if err != nil {
		return r, Issue{}, err
	}
	if number <= 0 {
		return r, Issue{}, InputError("number must be a positive issue number")
	}
	issues, err := f.openIssues(ctx, r)
	if err != nil {
		return r, Issue{}, fmt.Errorf("cannot list issues for %s (%v): run `gh auth status`, then retry", repo, err)
	}
	for _, is := range issues {
		if is.Number == number && is.PullRequest == nil {
			return r, is, nil
		}
	}
	return r, Issue{}, InputError(fmt.Sprintf("%s#%d is not an open issue: it may have been closed; reload the dashboard", repo, number))
}

// MarkReady adds the repo's ready label to an open issue so the next tick can dispatch it.
// If the issue is currently labeled blocked, blocked is removed in the same edit.
func (f *Factory) MarkReady(ctx context.Context, repo string, number int) error {
	_, err := f.markReady(ctx, repo, number)
	return err
}

func (f *Factory) markReady(ctx context.Context, repo string, number int) (unblocked bool, err error) {
	r, is, err := f.target(ctx, repo, number)
	if err != nil {
		return false, err
	}
	args := []string{"issue", "edit", strconv.Itoa(number), "-R", r.Name, "--add-label", r.Label}
	if is.has(labelBlocked) {
		args = append(args, "--remove-label", labelBlocked)
		unblocked = true
	}
	if _, err := f.ghRun(ctx, "", "", args...); err != nil {
		return false, fmt.Errorf("could not add %s (%v): check `gh auth status` and retry", r.Label, err)
	}
	return unblocked, nil
}

// Unready removes ready, deps-ok, and blocked labels from a non-in-progress issue to return it to Backlog.
func (f *Factory) Unready(ctx context.Context, repo string, number int) ([]string, error) {
	r, is, err := f.target(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if is.has(labelInProgress) {
		return nil, InputError(fmt.Sprintf("%s#%d is in progress: use Kick out to stop it and return it to the backlog", repo, number))
	}
	var remove []string
	for _, lbl := range []string{r.Label, labelDepsOK, labelBlocked} {
		if is.has(lbl) {
			remove = append(remove, lbl)
		}
	}
	if len(remove) == 0 {
		return nil, InputError(fmt.Sprintf("%s#%d is already in the backlog", repo, number))
	}
	args := []string{"issue", "edit", strconv.Itoa(number), "-R", r.Name}
	for _, lbl := range remove {
		args = append(args, "--remove-label", lbl)
	}
	if _, err := f.ghRun(ctx, "", "", args...); err != nil {
		return nil, fmt.Errorf("could not remove labels (%v): check `gh auth status` and retry", err)
	}
	return remove, nil
}

// KickResult reports what KickOut changed and any non-fatal warnings from follow-up steps.
type KickResult struct {
	RemovedLabels  []string `json:"removedLabels"`
	StoppedThreads []string `json:"stoppedThreads"`
	SettledThreads []string `json:"settledThreads,omitempty"`
	ClosedPRs      []int    `json:"closedPRs"`
	Warnings       []string `json:"warnings,omitempty"`
	Message        string   `json:"message"`
}

// KickOut removes an issue from active work/queue, optionally posts a reason comment, closes open
// factory-owned pull requests, and tells active factory T3 threads to stop and settle.
func (f *Factory) KickOut(ctx context.Context, repo string, number int, reason string, closePR bool) (KickResult, error) {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > maxText {
		return KickResult{}, InputError(fmt.Sprintf("reason is longer than %d characters: shorten it", maxText))
	}
	r, is, err := f.target(ctx, repo, number)
	if err != nil {
		return KickResult{}, err
	}
	res := KickResult{
		RemovedLabels:  []string{},
		StoppedThreads: []string{},
		ClosedPRs:      []int{},
	}

	threads, terr := f.Threads(ctx, r.Path)
	var matchedThreads []Thread
	hasActiveThread := false
	if terr == nil {
		for _, t := range threads {
			if n, ok := titleNumber(t.Title, TitlePrefix, r.Name); ok && n == number {
				matchedThreads = append(matchedThreads, t)
				if t.IsActive() || t.WaitingForInput {
					hasActiveThread = true
				}
			}
		}
	}
	if !is.has(labelInProgress) && !is.has(r.Label) && !hasActiveThread {
		if terr != nil {
			return KickResult{}, fmt.Errorf("cannot check threads for %s#%d (%v)", repo, number, terr)
		}
		return KickResult{}, InputError(fmt.Sprintf("%s#%d is not in progress or ready: reload the dashboard", repo, number))
	}
	if terr != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("could not list threads: %v", terr))
	}

	// Step 1: Remove labels first so the next tick cannot re-dispatch while follow-up runs.
	var remove []string
	for _, lbl := range []string{labelInProgress, r.Label, labelDepsOK} {
		if is.has(lbl) {
			remove = append(remove, lbl)
		}
	}
	if len(remove) > 0 {
		args := []string{"issue", "edit", strconv.Itoa(number), "-R", r.Name}
		for _, lbl := range remove {
			args = append(args, "--remove-label", lbl)
		}
		if _, err := f.ghRun(ctx, "", "", args...); err != nil {
			return KickResult{}, fmt.Errorf("could not remove labels (%v): nothing was changed; check `gh auth status` and retry", err)
		}
		res.RemovedLabels = remove
	}

	// Step 2: Optional reason comment via stdin.
	if reason != "" {
		if _, err := f.ghRun(ctx, "", reason, "issue", "comment", strconv.Itoa(number), "-R", r.Name, "--body-file", "-"); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not post comment: %v", err))
		}
	}

	// Step 3: Close matched open factory-owned PRs (removing them from review / merge queues).
	if closePR {
		prNums := map[int]bool{}
		for _, t := range matchedThreads {
			for _, p := range parseThreadPRs(t.PullRequests) {
				if strings.EqualFold(p.Repository, r.Name) && strings.EqualFold(p.State, "open") && p.Number > 0 {
					prNums[p.Number] = true
				}
			}
		}
		if prs, perr := f.openPRs(ctx, r); perr == nil {
			prefix := strconv.Itoa(number) + "_"
			for _, p := range prs {
				if strings.HasPrefix(p.HeadRefName, prefix) && p.Number > 0 {
					prNums[p.Number] = true
				}
			}
		} else {
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not inspect open PRs: %v", perr))
		}
		var nums []int
		for n := range prNums {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		for _, n := range nums {
			if _, err := f.ghRun(ctx, "", "", "pr", "close", strconv.Itoa(n), "-R", r.Name, "--comment", "Closed: kicked out and unreadied from ergasterion."); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("could not close PR #%d: %v", n, err))
				continue
			}
			res.ClosedPRs = append(res.ClosedPRs, n)
		}
	}

	// Step 4: Instruct active factory threads to stop and settle; settle completed/inactive unsettled ones.
	stopMsg := fmt.Sprintf("Stop work on %s#%d immediately: this issue was kicked out and unreadied from ergasterion. Do not make further edits, commits, pushes, or merges. Unwatch any pull request you were watching, then settle this thread with t3_thread_organize (action \"settle\", no thread id).", r.Name, number)
	for _, t := range matchedThreads {
		if t.IsActive() || t.WaitingForInput {
			if _, err := f.Run(ctx, "", stopMsg, f.T3, "thread", "send", t.ThreadID, "-"); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("could not notify thread %s: %v", t.ThreadID, err))
				continue
			}
			res.StoppedThreads = append(res.StoppedThreads, t.ThreadID)
		} else if !t.Settled {
			if _, err := f.Run(ctx, "", "", f.T3, "thread", "settle", t.ThreadID); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("could not settle thread %s: %v", t.ThreadID, err))
				continue
			}
			res.SettledThreads = append(res.SettledThreads, t.ThreadID)
		}
	}

	var parts []string
	if len(res.RemovedLabels) > 0 {
		parts = append(parts, "removed "+strings.Join(res.RemovedLabels, ", "))
	}
	if len(res.ClosedPRs) > 0 {
		prStrs := make([]string, len(res.ClosedPRs))
		for i, n := range res.ClosedPRs {
			prStrs[i] = fmt.Sprintf("#%d", n)
		}
		parts = append(parts, "closed PR "+strings.Join(prStrs, ", "))
	}
	if len(res.StoppedThreads) > 0 {
		parts = append(parts, fmt.Sprintf("stopped %d thread(s)", len(res.StoppedThreads)))
	}
	if len(parts) == 0 {
		parts = append(parts, "kicked out")
	}
	res.Message = strings.Join(parts, "; ")
	if len(res.Warnings) > 0 {
		res.Message += " (warnings: " + strings.Join(res.Warnings, "; ") + ")"
	}
	return res, nil
}

// Answer posts text as a comment on the issue (skipped when text is blank) and starts an
// assessment thread that decides whether the issue is now ready. It returns the new thread.
func (f *Factory) Answer(ctx context.Context, repo string, number int, text string) (Started, error) {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > maxText {
		return Started{}, InputError(fmt.Sprintf("answer is longer than %d characters: shorten it", maxText))
	}
	r, is, err := f.target(ctx, repo, number)
	if err != nil {
		return Started{}, err
	}
	num := strconv.Itoa(number)
	if text != "" {
		// The body goes on stdin so nothing the user typed ever becomes an argument.
		if _, err := f.ghRun(ctx, "", text, "issue", "comment", num, "-R", r.Name, "--body-file", "-"); err != nil {
			return Started{}, fmt.Errorf("could not post the answer (%v): nothing was changed; retry", err)
		}
	}
	s, err := f.startAssess(ctx, r, is)
	if err != nil {
		if text != "" {
			return Started{}, fmt.Errorf("answer posted, assessment could not start: %v; retry with Reassess", err)
		}
		return Started{}, fmt.Errorf("assessment could not start: %v; run `ergasterion doctor`, then retry", err)
	}
	return s, nil
}

// Created is a new issue; when gh's output had no issue URL, Number is 0 and URL is what gh printed.
type Created struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

var issueURL = regexp.MustCompile(`^https?://\S+/issues/(\d+)$`)

// CreateIssue opens an issue in an active repo, adding its ready label when ready is set.
func (f *Factory) CreateIssue(ctx context.Context, repo, title, body string, ready bool) (Created, error) {
	r, err := f.activeRepo(repo)
	if err != nil {
		return Created{}, err
	}
	title = strings.TrimSpace(title)
	switch {
	case title == "":
		return Created{}, InputError("title is required: type a short summary of the issue")
	case strings.ContainsAny(title, "\r\n"):
		return Created{}, InputError("title must be one line: move the details into the description")
	case utf8.RuneCountInString(title) > maxTitle:
		return Created{}, InputError(fmt.Sprintf("title is longer than %d characters: shorten it and put the rest in the description", maxTitle))
	case utf8.RuneCountInString(body) > maxText:
		return Created{}, InputError(fmt.Sprintf("description is longer than %d characters: shorten it", maxText))
	}
	// --title= keeps a title starting with "-" from parsing as a flag; the body goes on stdin.
	args := []string{"issue", "create", "-R", r.Name, "--title=" + title, "--body-file", "-"}
	if ready {
		args = append(args, "--label", r.Label)
	}
	out, err := f.ghRun(ctx, "", body, args...)
	if err != nil {
		return Created{}, fmt.Errorf("could not create the issue (%v): nothing was created; check `gh auth status` and that the %s label exists, then retry", err, r.Label)
	}
	f.InvalidateIssues()
	printed := strings.TrimSpace(string(out))
	lines := strings.Split(printed, "\n")
	if m := issueURL.FindStringSubmatch(strings.TrimSpace(lines[len(lines)-1])); m != nil {
		n, _ := strconv.Atoi(m[1])
		return Created{Number: n, URL: m[0]}, nil
	}
	return Created{URL: printed}, nil
}

// Started is a thread `t3 thread start --json` reported; Link is empty if t3 did not print one.
type Started struct {
	ThreadID string `json:"threadId"`
	Link     string `json:"link"`
}

func (f *Factory) startAssess(ctx context.Context, r Repo, is Issue) (Started, error) {
	ghUser := ""
	if f.Config != nil {
		ghUser = f.Config.GHUser
	}
	var b strings.Builder
	if err := assessTmpl.Execute(&b, map[string]any{"Repo": r.Name, "Number": is.Number, "Label": r.Label, "GHUser": ghUser}); err != nil {
		return Started{}, err
	}
	// No --worktree: the assessor writes no code.
	args := []string{"thread", "start", r.Path, "-", "--title", fmt.Sprintf("%s %s#%d: %s", AssessPrefix, r.Name, is.Number, is.Title), "--json"}
	if provider, model := f.Config.RepoModel(r); provider != "" {
		args = append(args, "--provider", provider, "--model", model)
	}
	out, err := f.Run(ctx, r.Path, b.String(), f.T3, args...)
	if err != nil {
		return Started{}, err
	}
	var s Started
	_ = json.Unmarshal(out, &s)
	s.ThreadID = threadID(out)
	return s, nil
}

//go:embed assess.tmpl
var assessText string

var assessTmpl = template.Must(template.New("assess").Parse(assessText))

// loopbackHost reports whether a Host header names this machine: 127.0.0.1, localhost, or [::1].
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

// loopbackAddr reports whether a listen address binds only to loopback.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
