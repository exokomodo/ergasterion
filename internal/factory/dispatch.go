package factory

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"
)

// Runner runs an external command in dir with stdin and returns its stdout.
// Every gh and t3 call goes through one of these so tests can fake it.
type Runner func(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error)

// ExecRunner is the real Runner. Errors include the command's stderr.
func ExecRunner(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %v: %s", filepath.Base(name), strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Factory holds everything a command needs.
type Factory struct {
	Config   *Config
	Run      Runner
	T3       string // path to the t3 binary
	GH       string // path to the gh binary
	T3Home   string // T3 Code data dir
	StateDir string // where last-tick.json and queue-order.json live; empty disables persistence
	Out      io.Writer

	mu   sync.Mutex
	last *TickResult

	imu    sync.Mutex
	icache map[string]issueEntry // open issues by repo name, see openIssues
	dcache map[string]rawEntry   // gh api dependency lookups by path, see ghCached
}

// FindT3 locates the t3 binary.
func FindT3() (string, error) {
	if p, err := exec.LookPath("t3"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".t3", "bin", "t3")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("t3 not found: install T3 Code or add ~/.t3/bin to PATH")
}

// FindGH locates the gh binary.
func FindGH() (string, error) {
	if p, err := exec.LookPath("gh"); err == nil {
		return p, nil
	}
	return "", errors.New("gh not found: install the GitHub CLI from https://cli.github.com, then run `gh auth login`")
}

// T3Home returns $T3CODE_HOME or ~/.t3.
func T3Home() string {
	if h := os.Getenv("T3CODE_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".t3")
}

// Label is a GitHub issue label.
type Label struct {
	Name string `json:"name"`
}

// User is a GitHub user reference.
type User struct {
	Login string `json:"login"`
}

// Issue is the subset of the GitHub REST issue object the factory uses.
type Issue struct {
	Number            int              `json:"number"`
	Title             string           `json:"title"`
	Body              string           `json:"body"`
	State             string           `json:"state"`
	HTMLURL           string           `json:"html_url"`
	CreatedAt         time.Time        `json:"created_at"`
	UpdatedAt         time.Time        `json:"updated_at"`
	Labels            []Label          `json:"labels"`
	Assignees         []User           `json:"assignees"`
	User              User             `json:"user"`
	AuthorAssociation string           `json:"author_association"`
	PullRequest       *json.RawMessage `json:"pull_request,omitempty"`
}

func (is Issue) has(label string) bool {
	for _, l := range is.Labels {
		if l.Name == label {
			return true
		}
	}
	return false
}

// Thread is one entry of `t3 thread list --json`.
type Thread struct {
	ThreadID             string          `json:"threadId"`
	ProjectID            string          `json:"projectId"`
	Title                string          `json:"title"`
	Link                 string          `json:"link"`
	Status               string          `json:"status"`
	ProviderInstanceID   string          `json:"providerInstanceId"`
	Model                string          `json:"model"`
	PullRequests         json.RawMessage `json:"pullRequests,omitempty"`
	OpenPullRequestCount int             `json:"openPullRequestCount"`
	Settled              bool            `json:"settled"`
	WaitingForInput      bool            `json:"waitingForInput"`
	CreatedAt            string          `json:"createdAt"`
	UpdatedAt            string          `json:"updatedAt"`
}

// TitlePrefix marks threads the factory started. AssessPrefix marks triage threads started from
// the dashboard; it deliberately does not match TitlePrefix, so assessments never take dispatch slots.
const (
	TitlePrefix  = "[ergasterion]"
	AssessPrefix = "[ergasterion:assess]"
)

// activeStatus is every status that holds a slot; "waiting" (on CI, the merge queue, or input) counts
// toward maxActive only, the rest are working and count toward maxConcurrent too.
var activeStatus = map[string]bool{"preparing": true, "queued": true, "starting": true, "running": true, "waiting": true}

// IsFactory reports whether the factory started this thread.
func (t Thread) IsFactory() bool { return strings.HasPrefix(t.Title, TitlePrefix) }

// IsAssess reports whether the thread is a dashboard-started assessment.
func (t Thread) IsAssess() bool { return strings.HasPrefix(t.Title, AssessPrefix) }

// IsActive reports whether the thread is still doing or waiting on work.
func (t Thread) IsActive() bool { return activeStatus[t.Status] }

// IsWaiting reports whether an active thread is idle, waiting on CI, the merge queue, or input.
func (t Thread) IsWaiting() bool { return t.Status == "waiting" }

const (
	labelInProgress = "in-progress"
	labelBlocked    = "blocked"
)

// trustedAssociations is a security boundary: the agents run with full access on public repos
// and merge their own PRs, so only issues filed by people with write access may be dispatched.
var trustedAssociations = map[string]bool{"OWNER": true, "MEMBER": true, "COLLABORATOR": true}

// SkipReason returns why an issue is not eligible for dispatch, or "" if it is.
func SkipReason(is Issue, readyLabel string) string {
	switch {
	case is.State != "" && is.State != "open":
		return "not open"
	case is.PullRequest != nil:
		return "is a pull request"
	case !is.has(readyLabel):
		return "missing label " + readyLabel
	case is.has(labelInProgress):
		return "already in-progress"
	case is.has(labelBlocked):
		return "blocked"
	case len(is.Assignees) > 0:
		return "assigned to " + is.Assignees[0].Login
	case !trustedAssociations[is.AuthorAssociation]:
		return "author association " + is.AuthorAssociation + " is not trusted"
	}
	return ""
}

// Slug turns an issue title into a branch-safe fragment of at most 40 characters.
func Slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "-")
	}
	if out == "" {
		return "issue"
	}
	return out
}

func (f *Factory) ghJSON(ctx context.Context, v any, args ...string) error {
	out, err := f.Run(ctx, "", "", f.GH, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// Issues lists all open issues for a repo, optionally filtered by one label. PRs are included; callers filter.
func (f *Factory) Issues(ctx context.Context, r Repo, label string) ([]Issue, error) {
	q := url.Values{"state": {"open"}, "per_page": {"100"}}
	if label != "" {
		q.Set("labels", label)
	}
	out, err := f.Run(ctx, "", "", f.GH, "api", "repos/"+r.Name+"/issues?"+q.Encode(), "--paginate")
	if err != nil {
		return nil, err
	}
	// --paginate prints one JSON array per page, back to back.
	var issues []Issue
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var page []Issue
		if err := dec.Decode(&page); err != nil {
			return nil, fmt.Errorf("gh api returned unexpected issue output (%v): check `gh api repos/%s/issues` by hand", err, r.Name)
		}
		issues = append(issues, page...)
	}
	return issues, nil
}

// Threads lists the T3 threads of the project at path.
func (f *Factory) Threads(ctx context.Context, path string) ([]Thread, error) {
	out, err := f.Run(ctx, "", "", f.T3, "thread", "list", "--project", path, "--json")
	if err != nil {
		return nil, err
	}
	var ts []Thread
	if err := json.Unmarshal(out, &ts); err != nil {
		return nil, fmt.Errorf("t3 thread list returned unexpected output (%v): check `t3 thread list --json` by hand", err)
	}
	return ts, nil
}

// TickResult summarizes one dispatch pass.
type TickResult struct {
	At         time.Time `json:"at"`
	DryRun     bool      `json:"dryRun"`
	Dispatched int       `json:"dispatched"`
	Lines      []string  `json:"lines"`
	Error      string    `json:"error,omitempty"`
}

type candidate struct {
	repo  Repo
	issue Issue
}

// Tick runs one dispatch pass. With dryRun it only reports what it would do.
func (f *Factory) Tick(ctx context.Context, dryRun bool) (*TickResult, error) {
	res := &TickResult{At: time.Now().UTC(), DryRun: dryRun}
	say := func(format string, a ...any) {
		line := fmt.Sprintf(format, a...)
		res.Lines = append(res.Lines, line)
		fmt.Fprintln(f.Out, line)
	}
	defer f.remember(res)
	// Dispatch decisions use fresh dependency state; lookups are still shared within the tick.
	f.InvalidateIssues()

	if len(f.Config.Repos) == 0 {
		err := errors.New("no active repos: run `ergasterion repo add <path>`")
		res.Error = err.Error()
		return res, err
	}
	providers, perr := LoadProviders(f.T3Home)
	if perr != nil {
		say("warning: cannot read provider usage (%v); usage ceiling not enforced", perr)
	}

	working, waiting := 0, 0
	var cands []candidate
	for _, r := range f.Config.Repos {
		threads, err := f.Threads(ctx, r.Path)
		if err != nil {
			say("%s: cannot list threads, skipping repo (%v); run `ergasterion doctor`", r.Name, err)
			continue
		}
		for _, t := range threads {
			if t.IsFactory() && t.IsActive() {
				if t.IsWaiting() {
					waiting++
				} else {
					working++
				}
			}
		}
		if why := overCeiling(providers, r.Provider, f.Config.UsageCeilingPercent); why != "" {
			say("%s: usage ceiling reached (%s), dispatching nothing for this repo", r.Name, why)
			continue
		}
		issues, err := f.Issues(ctx, r, r.Label)
		if err != nil {
			say("%s: cannot list issues, skipping repo (%v); run `gh auth status`", r.Name, err)
			continue
		}
		for _, is := range issues {
			if why := SkipReason(is, r.Label); why != "" {
				say("skip %s#%d: %s", r.Name, is.Number, why)
				continue
			}
			cands = append(cands, candidate{r, is})
		}
	}
	// The saved order is read fresh each tick, like the config; a bad file falls back to the default order.
	saved, oerr := f.loadOrder()
	if oerr != nil {
		say("warning: %v", oerr)
	}

	cp := f.Config.Capacity(working, waiting)
	say("%d working, %d waiting on CI or input, limits %d working / %d total, %d eligible issue(s)", working, waiting, cp.MaxConcurrent, cp.MaxActive, len(cands))
	for _, c := range orderQueue(cands, saved, f.Config.Repos) {
		ref := fmt.Sprintf("%s#%d", c.repo.Name, c.issue.Number)
		// Held issues take no slot and do not stop later ones; they dispatch once their blockers resolve.
		if bs := f.blockers(ctx, c.repo, c.issue); len(bs) > 0 {
			say("hold %s: waiting on %s", ref, describe(bs))
			continue
		}
		if cp.FreeSlots <= 0 {
			lim := cp.MaxConcurrent
			if cp.Binding == "total" {
				lim = cp.MaxActive
			}
			say("defer %s: %s limit (%d) reached", ref, cp.Binding, lim)
			continue
		}
		if dryRun {
			say("would dispatch %s: %s", ref, c.issue.Title)
		} else if id, err := f.dispatch(ctx, c.repo, c.issue); err != nil {
			say("failed %s: %v", ref, err)
			continue
		} else {
			say("dispatched %s: thread %s", ref, id)
			res.Dispatched++
		}
		// A new thread starts out working.
		working++
		cp = f.Config.Capacity(working, waiting)
	}
	return res, nil
}

func (f *Factory) dispatch(ctx context.Context, r Repo, is Issue) (string, error) {
	num := fmt.Sprint(is.Number)
	// The label on GitHub is the claim; there is no local database.
	if _, err := f.Run(ctx, "", "", f.GH, "issue", "edit", num, "--repo", r.Name, "--add-label", labelInProgress); err != nil {
		return "", fmt.Errorf("claim failed, nothing started: %w", err)
	}
	branch := num + "_" + Slug(is.Title)
	prompt, err := WorkerPrompt(r, is, branch)
	if err == nil {
		args := []string{"thread", "start", r.Path, "-",
			"--title", fmt.Sprintf("%s %s#%d: %s", TitlePrefix, r.Name, is.Number, is.Title),
			"--worktree", r.DefaultBranch, "--branch", branch, "--json"}
		if r.Provider != "" {
			args = append(args, "--provider", r.Provider, "--model", r.Model)
		}
		var out []byte
		if out, err = f.Run(ctx, r.Path, prompt, f.T3, args...); err == nil {
			return threadID(out), nil
		}
	}
	if _, rerr := f.Run(ctx, "", "", f.GH, "issue", "edit", num, "--repo", r.Name, "--remove-label", labelInProgress); rerr != nil {
		return "", fmt.Errorf("thread start failed (%v) and removing %s also failed (%v): remove the label by hand", err, labelInProgress, rerr)
	}
	return "", fmt.Errorf("thread start failed, claim released: %w", err)
}

func threadID(out []byte) string {
	var v struct {
		ThreadID string `json:"threadId"`
	}
	if json.Unmarshal(out, &v) == nil && v.ThreadID != "" {
		return v.ThreadID
	}
	return strings.TrimSpace(string(out))
}

//go:embed prompt.tmpl
var promptText string

var promptTmpl = template.Must(template.New("prompt").Parse(promptText))

// WorkerPrompt renders the instructions given to a worker thread.
func WorkerPrompt(r Repo, is Issue, branch string) (string, error) {
	var b strings.Builder
	err := promptTmpl.Execute(&b, map[string]any{
		"Repo": r.Name, "Number": is.Number, "Title": is.Title, "Branch": branch, "Base": r.DefaultBranch,
	})
	return b.String(), err
}

func (f *Factory) remember(res *TickResult) {
	f.mu.Lock()
	f.last = res
	f.mu.Unlock()
	if f.StateDir == "" {
		return
	}
	if b, err := json.Marshal(res); err == nil {
		_ = os.MkdirAll(f.StateDir, 0o755)
		_ = os.WriteFile(filepath.Join(f.StateDir, "last-tick.json"), b, 0o644)
	}
}

// LastTick returns the most recent tick from this process, or the one persisted by another.
func (f *Factory) LastTick() *TickResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last != nil || f.StateDir == "" {
		return f.last
	}
	b, err := os.ReadFile(filepath.Join(f.StateDir, "last-tick.json"))
	if err != nil {
		return nil
	}
	var res TickResult
	if json.Unmarshal(b, &res) != nil {
		return nil
	}
	return &res
}
