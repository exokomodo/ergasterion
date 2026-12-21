package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
)

// orderFile holds the owner's saved queue order, a JSON list of "owner/name#N" refs, next to last-tick.json.
const (
	orderFile = "queue-order.json"
	maxOrder  = 500
)

// QueueEntry is one dispatchable ready issue in dispatch order. Pinned means the owner placed it.
type QueueEntry struct {
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Position int    `json:"position"` // 1-based
	Pinned   bool   `json:"pinned"`
}

type queued struct {
	candidate
	pinned bool
}

func issueKey(repo string, n int) string { return repo + "#" + strconv.Itoa(n) }

// orderQueue returns candidates in dispatch order: first those in saved, in that order; then the
// rest round-robin across repos in config order, oldest created first within each repo, so one
// long list cannot starve the other repos. Saved refs that are not candidates are ignored.
func orderQueue(cands []candidate, saved []string, repos []Repo) []queued {
	idx := make(map[string]int, len(cands))
	for i, c := range cands {
		idx[issueKey(c.repo.Name, c.issue.Number)] = i
	}
	placed := make([]bool, len(cands))
	out := make([]queued, 0, len(cands))
	for _, ref := range saved {
		if i, ok := idx[ref]; ok && !placed[i] {
			placed[i] = true
			out = append(out, queued{cands[i], true})
		}
	}
	rest := map[string][]candidate{}
	for i, c := range cands {
		if !placed[i] {
			rest[c.repo.Name] = append(rest[c.repo.Name], c)
		}
	}
	var lists [][]candidate
	for _, r := range repos {
		l := rest[r.Name]
		delete(rest, r.Name)
		sort.SliceStable(l, func(i, j int) bool {
			a, b := l[i].issue, l[j].issue
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return a.Number < b.Number
		})
		lists = append(lists, l)
	}
	for n, more := 0, true; more; n++ {
		more = false
		for _, l := range lists {
			if n < len(l) {
				out = append(out, queued{l[n], false})
				more = true
			}
		}
	}
	return out
}

func queueEntries(qs []queued) []QueueEntry {
	out := make([]QueueEntry, len(qs))
	for i, q := range qs {
		out[i] = QueueEntry{Repo: q.repo.Name, Number: q.issue.Number, Title: q.issue.Title, URL: q.issue.HTMLURL, Position: i + 1, Pinned: q.pinned}
	}
	return out
}

// loadOrder reads the saved order. A missing file (or no state dir) is an empty order; an
// unreadable one is an empty order plus an error for the caller to report.
func (f *Factory) loadOrder() ([]string, error) {
	if f.StateDir == "" {
		return nil, nil
	}
	path := filepath.Join(f.StateDir, orderFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s (%v); using the default order", path, err)
	}
	var order []string
	if err := json.Unmarshal(b, &order); err != nil {
		return nil, fmt.Errorf("%s is not a JSON list of issue refs (%v); using the default order until you reorder or reset the queue in the dashboard", path, err)
	}
	return order, nil
}

// saveOrder writes the order atomically (temp file and rename), so a tick never reads half a file.
func (f *Factory) saveOrder(order []string) error {
	if f.StateDir == "" {
		return errors.New("no state directory configured")
	}
	if order == nil {
		order = []string{}
	}
	b, err := json.MarshalIndent(order, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.StateDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.StateDir, ".queue-order-*.json")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), filepath.Join(f.StateDir, orderFile))
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

var orderRef = regexp.MustCompile(`^([\w.-]+/[\w.-]+)#([1-9][0-9]{0,9})$`)

// SaveQueueOrder stores the owner's order of ready issues and returns the resulting queue. Refs
// that are well formed but no longer ready candidates are dropped, since the page may be stale.
func (f *Factory) SaveQueueOrder(ctx context.Context, order []string) ([]QueueEntry, error) {
	if len(order) > maxOrder {
		return nil, InputError(fmt.Sprintf("order lists %d issues, at most %d are allowed: place fewer issues", len(order), maxOrder))
	}
	seen := map[string]bool{}
	for _, ref := range order {
		m := orderRef.FindStringSubmatch(ref)
		if m == nil {
			return nil, InputError(fmt.Sprintf("%q is not an issue ref: use owner/name#N with a positive number, as the dashboard sends it", ref))
		}
		if _, err := f.activeRepo(m[1]); err != nil {
			return nil, err
		}
		if seen[ref] {
			return nil, InputError(fmt.Sprintf("%s is listed more than once: list each issue once", ref))
		}
		seen[ref] = true
	}
	var cands, ready []candidate
	for _, r := range f.Config.Repos {
		issues, err := f.openIssues(ctx, r)
		if err != nil {
			return nil, fmt.Errorf("cannot list issues for %s (%v): nothing was saved; run `gh auth status`, then retry", r.Name, err)
		}
		for _, is := range issues {
			if SkipReason(is, r.Label) == "" {
				cands = append(cands, candidate{r, is})
				if len(f.blockers(ctx, r, is)) == 0 {
					ready = append(ready, candidate{r, is})
				}
			}
		}
	}
	// Held issues are candidates too, so a pinned held issue keeps its place.
	known := map[string]bool{}
	for _, c := range cands {
		known[issueKey(c.repo.Name, c.issue.Number)] = true
	}
	keep := []string{}
	for _, ref := range order {
		if known[ref] {
			keep = append(keep, ref)
		}
	}
	if err := f.saveOrder(keep); err != nil {
		return nil, fmt.Errorf("could not save the queue order (%v): check that %s is writable, then retry", err, f.StateDir)
	}
	return queueEntries(orderQueue(ready, keep, f.Config.Repos)), nil
}
