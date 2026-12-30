package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Window is one provider usage window.
type Window struct {
	ID                 string  `json:"id"`
	Kind               string  `json:"kind"`
	Label              string  `json:"label"`
	UsedPercent        float64 `json:"usedPercent"`
	ResetsAt           string  `json:"resetsAt,omitempty"`
	WindowDurationMins int     `json:"windowDurationMins,omitempty"`
}

// UsageLimits is a provider's cached usage snapshot.
type UsageLimits struct {
	CheckedAt        string   `json:"checkedAt"`
	Windows          []Window `json:"windows"`
	NeedsUsageAccess bool     `json:"needsUsageAccess,omitempty"`
}

// Provider is one <t3 home>/caches/<id>.json file.
type Provider struct {
	ID          string       `json:"id"`
	DisplayName string       `json:"displayName"`
	Enabled     *bool        `json:"enabled,omitempty"`
	Status      string       `json:"status"`
	UsageLimits *UsageLimits `json:"usageLimits"`
}

// LoadProviders reads provider caches, skipping files that are not provider records.
func LoadProviders(t3Home string) ([]Provider, error) {
	paths, err := filepath.Glob(filepath.Join(t3Home, "caches", "*.json"))
	if err != nil {
		return nil, err
	}
	var ps []Provider
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var pr Provider
		if json.Unmarshal(b, &pr) != nil || pr.DisplayName == "" {
			continue
		}
		pr.ID = strings.TrimSuffix(filepath.Base(p), ".json")
		ps = append(ps, pr)
	}
	return ps, nil
}

// overCeiling returns a description of the first usage window at or over the ceiling, or "".
// With a configured provider only that one counts; otherwise every enabled provider with usage data does.
func overCeiling(ps []Provider, provider string, ceiling float64) string {
	for _, p := range ps {
		if provider != "" && p.ID != provider {
			continue
		}
		if provider == "" && p.Enabled != nil && !*p.Enabled {
			continue
		}
		if p.UsageLimits == nil {
			continue
		}
		for _, w := range p.UsageLimits.Windows {
			if w.UsedPercent >= ceiling {
				return fmt.Sprintf("%s %s at %.0f%%, ceiling %.0f%%", p.DisplayName, w.Label, w.UsedPercent, ceiling)
			}
		}
	}
	return ""
}

// ThreadView is a thread annotated for the dashboard.
type ThreadView struct {
	Thread
	Repo    string `json:"repo"`
	Factory bool   `json:"factory"`
	Assess  bool   `json:"assess"`
	Active  bool   `json:"active"`
}

// IssueRef is a queue entry.
type IssueRef struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
}

// BacklogIssue is an open issue that is not ready, in progress, or blocked.
type BacklogIssue struct {
	Number            int       `json:"number"`
	Title             string    `json:"title"`
	URL               string    `json:"url"`
	Labels            []string  `json:"labels"`
	Assignees         []string  `json:"assignees"`
	AuthorAssociation string    `json:"authorAssociation"`
	UpdatedAt         time.Time `json:"updatedAt"`
	Dispatchable      bool      `json:"dispatchable"`
	Note              string    `json:"note,omitempty"` // why it would not dispatch once ready
	Assessing         bool      `json:"assessing"`
	AssessLink        string    `json:"assessLink,omitempty"`
}

func backlogIssue(is Issue) BacklogIssue {
	b := BacklogIssue{Number: is.Number, Title: is.Title, URL: is.HTMLURL, AuthorAssociation: is.AuthorAssociation,
		UpdatedAt: is.UpdatedAt, Labels: []string{}, Assignees: []string{}}
	for _, l := range is.Labels {
		b.Labels = append(b.Labels, l.Name)
	}
	for _, u := range is.Assignees {
		b.Assignees = append(b.Assignees, u.Login)
	}
	var notes []string
	if !trustedAssociations[is.AuthorAssociation] {
		notes = append(notes, "filed by a non-member, the factory will not dispatch it")
	}
	if len(b.Assignees) > 0 {
		notes = append(notes, "assigned to "+strings.Join(b.Assignees, ", ")+", the factory skips assigned issues")
	}
	b.Dispatchable, b.Note = len(notes) == 0, strings.Join(notes, "; ")
	return b
}

// RepoQueue is the label-based queue of one repo.
type RepoQueue struct {
	Name       string           `json:"name"`
	Path       string           `json:"path"`
	Label      string           `json:"label"`
	Provider   string           `json:"provider,omitempty"`
	Model      string           `json:"model,omitempty"`
	Ready      []IssueRef       `json:"ready"`
	InProgress []IssueRef       `json:"inProgress"`
	Blocked    []IssueRef       `json:"blocked"`
	Held       []HeldIssue      `json:"held"` // ready, but waiting on unresolved dependencies
	Backlog    []BacklogIssue   `json:"backlog"`
	Workflow   *WorkflowSummary `json:"workflow,omitempty"`
	Error      string           `json:"error,omitempty"`
	Warning    string           `json:"warning,omitempty"`
}

// Limits are the configured dispatch limits plus current usage of them.
type Limits struct {
	Capacity
	UsageCeilingPercent  float64 `json:"usageCeilingPercent"`
	TickInterval         string  `json:"tickInterval"`
	ActiveFactoryThreads int     `json:"activeFactoryThreads"` // working + waiting
}

// Stats summarizes factory threads in active repos. Completion time is approximated by the
// thread's last update, and only threads t3 still lists are counted.
type Stats struct {
	Completed24h int            `json:"completed24h"`
	Completed7d  int            `json:"completed7d"`
	Failed7d     int            `json:"failed7d"` // failed or interrupted
	ByStatus     map[string]int `json:"byStatus"`
	ByRepo       map[string]int `json:"byRepo"`
}

func (s *Stats) add(tv ThreadView, now time.Time) {
	if !tv.Factory {
		return
	}
	s.ByStatus[tv.Status]++
	s.ByRepo[tv.Repo]++
	at, err := time.Parse(time.RFC3339, tv.UpdatedAt)
	if err != nil {
		return
	}
	age := now.Sub(at)
	switch tv.Status {
	case "completed":
		if age <= 24*time.Hour {
			s.Completed24h++
		}
		if age <= 7*24*time.Hour {
			s.Completed7d++
		}
	case "failed", "interrupted":
		if age <= 7*24*time.Hour {
			s.Failed7d++
		}
	}
}

// State is everything the dashboard shows.
type State struct {
	GeneratedAt time.Time    `json:"generatedAt"`
	Providers   []Provider   `json:"providers"`
	Threads     []ThreadView `json:"threads"`
	Repos       []RepoQueue  `json:"repos"`
	LastTick    *TickResult  `json:"lastTick"`
	Limits      Limits       `json:"limits"`
	Stats       Stats        `json:"stats"`
	Errors      []string     `json:"errors"`
	Queue       []QueueEntry `json:"queue"`   // dispatchable ready issues across repos, in dispatch order
	Board       Board        `json:"board"`   // 7-column Kanban board derived from issues, PRs, and threads
	Actions     bool         `json:"actions"` // the live server accepts mark-ready and answer requests
	GHUser      string       `json:"ghUser,omitempty"`
}

const maxThreads = 50

// BuildState gathers dashboard state.
// ponytail: only active repos are covered because t3 has no project-list CLI; single machine only,
// threads in linked T3 environments are not shown.
func (f *Factory) BuildState(ctx context.Context) State {
	st := State{
		GeneratedAt: time.Now().UTC(),
		LastTick:    f.LastTick(),
		Limits:      Limits{UsageCeilingPercent: f.Config.UsageCeilingPercent, TickInterval: f.Config.TickInterval},
		Threads:     []ThreadView{},
		Repos:       []RepoQueue{},
		Errors:      []string{},
		Queue:       []QueueEntry{},
		Stats:       Stats{ByStatus: map[string]int{}, ByRepo: map[string]int{}},
		GHUser:      f.Config.GHUser,
	}
	var err error
	if st.Providers, err = LoadProviders(f.T3Home); err != nil {
		st.Errors = append(st.Errors, "providers: "+err.Error())
	}
	// Repos are fetched concurrently; results keep config order.
	repos := f.Config.Repos
	type fetched struct {
		threads []Thread
		terr    error
		issues  []Issue
		ierr    error
		prs     []PRInfo
		perm    string
		perr    error
		held    map[int][]Blocker
	}
	res := make([]fetched, len(repos))
	var wg sync.WaitGroup
	for i, r := range repos {
		wg.Add(1)
		go func(i int, r Repo) {
			defer wg.Done()
			res[i].threads, res[i].terr = f.Threads(ctx, r.Path)
			res[i].issues, res[i].ierr = f.openIssues(ctx, r)
			res[i].perm, res[i].perr = f.repoPermissionCached(ctx, r)
			res[i].held = map[int][]Blocker{}
			needPRs := false
			for _, is := range res[i].issues {
				if is.PullRequest == nil && is.has(labelInProgress) {
					needPRs = true
				}
				if SkipReason(is, r.Label) == "" {
					if bs := f.blockers(ctx, r, is); len(bs) > 0 {
						res[i].held[is.Number] = bs
					}
				}
			}
			if !needPRs {
				for _, t := range res[i].threads {
					if t.IsFactory() && (t.IsActive() || t.WaitingForInput) {
						needPRs = true
						break
					}
				}
			}
			if needPRs {
				// Graceful fallback: board falls back to thread.pullRequests if GraphQL is unavailable.
				if prs, err := f.openPRs(ctx, r); err == nil {
					res[i].prs = prs
				}
			}
		}(i, r)
	}
	wg.Wait()
	var ready []candidate
	for i, r := range repos {
		if res[i].terr != nil {
			st.Errors = append(st.Errors, r.Name+": "+res[i].terr.Error())
		}
		assessing := map[int]string{}
		for _, t := range res[i].threads {
			tv := ThreadView{Thread: t, Repo: r.Name, Factory: t.IsFactory(), Assess: t.IsAssess(), Active: t.IsActive()}
			if tv.Factory && tv.Active {
				if t.IsWaiting() {
					st.Limits.Waiting++
				} else {
					st.Limits.Working++
				}
			}
			if tv.Assess && tv.Active {
				if n, ok := titleNumber(t.Title, AssessPrefix, r.Name); ok {
					assessing[n] = t.Link
				}
			}
			st.Stats.add(tv, st.GeneratedAt)
			st.Threads = append(st.Threads, tv)
		}
		provider, model := f.Config.RepoModel(r)
		q := RepoQueue{Name: r.Name, Path: r.Path, Label: r.Label, Provider: provider, Model: model,
			Ready: []IssueRef{}, InProgress: []IssueRef{}, Blocked: []IssueRef{}, Held: []HeldIssue{}, Backlog: []BacklogIssue{},
			Workflow: SummarizeWorkflow(r.Path)}
		if res[i].ierr != nil {
			q.Error = res[i].ierr.Error()
		} else if res[i].perr == nil && !canLabelPermission(res[i].perm) {
			acct := "active gh account"
			if f.Config.GHUser != "" {
				acct = "gh account " + f.Config.GHUser
			}
			level := strings.ToLower(strings.TrimSpace(res[i].perm))
			if level == "" {
				level = "no"
			}
			q.Warning = fmt.Sprintf("%s has %s access and cannot label issues; dispatch cannot claim work (set ghUser in config or run `gh auth switch`)", acct, level)
		}
		for _, is := range res[i].issues {
			if is.PullRequest != nil {
				continue
			}
			ref := IssueRef{Number: is.Number, Title: is.Title, URL: is.HTMLURL}
			if SkipReason(is, r.Label) == "" && res[i].held[is.Number] == nil {
				ready = append(ready, candidate{r, is})
			}
			switch {
			case is.has(labelBlocked):
				q.Blocked = append(q.Blocked, ref)
			case is.has(labelInProgress):
				q.InProgress = append(q.InProgress, ref)
			case res[i].held[is.Number] != nil:
				q.Held = append(q.Held, HeldIssue{Number: is.Number, Title: is.Title, URL: is.HTMLURL, Blockers: res[i].held[is.Number]})
			case is.has(r.Label):
				q.Ready = append(q.Ready, ref)
			default:
				b := backlogIssue(is)
				b.AssessLink, b.Assessing = assessing[is.Number]
				q.Backlog = append(q.Backlog, b)
			}
		}
		st.Repos = append(st.Repos, q)
	}
	// The same limits and ordering the tick uses, so the dashboard shows exactly what dispatch will take.
	st.Limits.Capacity = f.Config.Capacity(st.Limits.Working, st.Limits.Waiting)
	st.Limits.ActiveFactoryThreads = st.Limits.Working + st.Limits.Waiting
	saved, oerr := f.loadOrder()
	if oerr != nil {
		st.Errors = append(st.Errors, oerr.Error())
	}
	st.Queue = queueEntries(orderQueue(ready, saved, repos))
	boardInputs := make([]boardRepoData, len(repos))
	for i, r := range repos {
		boardInputs[i] = boardRepoData{
			repo:    r,
			issues:  res[i].issues,
			threads: res[i].threads,
			prs:     res[i].prs,
			held:    res[i].held,
		}
	}
	st.Board = buildBoard(boardInputs, st.Queue, st.Limits.FreeSlots)
	// Active first, then most recently updated (RFC 3339 strings sort chronologically).
	sort.SliceStable(st.Threads, func(i, j int) bool {
		a, b := st.Threads[i], st.Threads[j]
		if a.Active != b.Active {
			return a.Active
		}
		return a.UpdatedAt > b.UpdatedAt
	})
	if len(st.Threads) > maxThreads {
		st.Threads = st.Threads[:maxThreads]
	}
	return st
}
