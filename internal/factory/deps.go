package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// labelDepsOK skips the dependency check for an issue.
const labelDepsOK = "deps-ok"

// depRef is a referenced issue or pull request.
type depRef struct {
	Repo   string // owner/name
	Number int
}

var (
	codeRe = regexp.MustCompile("(?s)```.*?(?:```|$)|~~~.*?(?:~~~|$)|`[^`\n]*`")
	refPat = `(?:https?://github\.com/[\w.-]+/[\w.-]+/(?:issues|pull)/\d+\b|(?:\b[\w.-]+/[\w.-]+)?#\d+\b)`
	listRe = regexp.MustCompile(`(?i)\b(?:depends\s+on|blocked\s+on|blocked\s+by|requires|needs|follows|after|wait(?:s|ing)?\s+(?:for|on)):?\s+` +
		refPat + `(?:(?:\s*,\s*(?:(?:and|or)\s+)?|\s+(?:and|or|&)\s+)` + refPat + `)*`)
	refRe = regexp.MustCompile(`https?://github\.com/([\w.-]+/[\w.-]+)/(?:issues|pull)/(\d+)|(?:\b([\w.-]+/[\w.-]+))?#(\d+)`)
)

// parseDeps returns the issues an issue body says it depends on: a dependency phrase followed by
// one or more references. Code is ignored, and so is a reference to the issue itself.
func parseDeps(body, repo string, self int) []depRef {
	var refs []depRef
	seen := map[string]bool{}
	for _, list := range listRe.FindAllString(codeRe.ReplaceAllString(body, " "), -1) {
		for _, m := range refRe.FindAllStringSubmatch(list, -1) {
			r, num := m[1]+m[3], m[2]+m[4]
			if r == "" {
				r = repo
			}
			n, _ := strconv.Atoi(num)
			k := strings.ToLower(r) + "#" + num
			if seen[k] || (n == self && strings.EqualFold(r, repo)) {
				continue
			}
			seen[k] = true
			refs = append(refs, depRef{r, n})
		}
	}
	return refs
}

// depIssue is the subset of a GitHub issue or pull request a dependency check needs.
type depIssue struct {
	Number        int    `json:"number"`
	Title         string `json:"title"`
	State         string `json:"state"`
	StateReason   string `json:"state_reason"`
	HTMLURL       string `json:"html_url"`
	RepositoryURL string `json:"repository_url"`
	PullRequest   *struct {
		MergedAt string `json:"merged_at"`
	} `json:"pull_request"`
}

// Blocker is an unresolved dependency of a held issue. Reason is set when the owner must decide.
type Blocker struct {
	Ref    string `json:"ref"` // "#12" in the same repo, "owner/name#12" otherwise
	URL    string `json:"url"`
	Title  string `json:"title,omitempty"`
	State  string `json:"state"` // open, closed not planned, closed unmerged, check failed
	Reason string `json:"reason,omitempty"`
}

// HeldIssue is a ready issue waiting on its blockers.
type HeldIssue struct {
	Number   int       `json:"number"`
	Title    string    `json:"title"`
	URL      string    `json:"url"`
	Blockers []Blocker `json:"blockers"`
}

// resolve reports whether a dependency is done: a closed issue not closed as not planned, or a
// merged pull request. Anything else, including a failed lookup, is a Blocker.
func resolve(self string, r depRef, d depIssue, err error) (Blocker, bool) {
	ref := fmt.Sprintf("%s#%d", r.Repo, r.Number)
	if strings.EqualFold(r.Repo, self) {
		ref = fmt.Sprintf("#%d", r.Number)
	}
	b := Blocker{Ref: ref, URL: d.HTMLURL, Title: d.Title, State: d.State}
	if b.URL == "" {
		b.URL = fmt.Sprintf("https://github.com/%s/issues/%d", r.Repo, r.Number)
	}
	notDone := ref + " was closed without being done; decide whether this still applies"
	switch {
	case err != nil:
		b.State, b.Reason = "check failed", fmt.Sprintf("could not check %s: %v", ref, err)
	case d.PullRequest != nil && d.PullRequest.MergedAt != "":
		return b, true
	case d.State != "closed":
		b.State = "open"
	case d.PullRequest != nil:
		b.State, b.Reason = "closed unmerged", notDone
	case d.StateReason == "not_planned":
		b.State, b.Reason = "closed not planned", notDone
	default:
		return b, true
	}
	return b, false
}

type rawEntry struct {
	at time.Time
	b  []byte
}

// ghCached runs `gh api path` and decodes the result into v, caching successes for issueTTL
// in the same cache generation as the issue lists.
func (f *Factory) ghCached(ctx context.Context, path string, v any) error {
	f.imu.Lock()
	e, ok := f.dcache[path]
	f.imu.Unlock()
	if ok && time.Since(e.at) < issueTTL {
		return json.Unmarshal(e.b, v)
	}
	out, err := f.Run(ctx, "", "", f.GH, "api", path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("unexpected output from gh api %s: %v", path, err)
	}
	f.imu.Lock()
	if f.dcache == nil {
		f.dcache = map[string]rawEntry{}
	}
	f.dcache[path] = rawEntry{time.Now(), out}
	f.imu.Unlock()
	return nil
}

// blockers returns the unresolved dependencies of a dispatch candidate, from native blocked_by
// links and the issue body. Call it only for issues that pass SkipReason; deps-ok skips the check.
func (f *Factory) blockers(ctx context.Context, r Repo, is Issue) []Blocker {
	if is.has(labelDepsOK) {
		return nil
	}
	var out []Blocker
	seen := map[string]bool{}
	add := func(ref depRef, d depIssue, err error) {
		k := strings.ToLower(ref.Repo) + "#" + strconv.Itoa(ref.Number)
		if seen[k] {
			return
		}
		seen[k] = true
		if b, ok := resolve(r.Name, ref, d, err); !ok {
			out = append(out, b)
		}
	}
	var native []depIssue
	if err := f.ghCached(ctx, fmt.Sprintf("repos/%s/issues/%d/dependencies/blocked_by?per_page=100", r.Name, is.Number), &native); err != nil {
		// Fail closed: without the native links the issue might build on missing work.
		add(depRef{r.Name, is.Number}, depIssue{}, fmt.Errorf("blocked_by lookup failed: %w", err))
	}
	for _, d := range native {
		repo := strings.TrimPrefix(d.RepositoryURL, "https://api.github.com/repos/")
		if repo == "" {
			repo = r.Name
		}
		add(depRef{repo, d.Number}, d, nil)
	}
	for _, ref := range parseDeps(is.Body, r.Name, is.Number) {
		if seen[strings.ToLower(ref.Repo)+"#"+strconv.Itoa(ref.Number)] {
			continue
		}
		var d depIssue
		err := f.ghCached(ctx, fmt.Sprintf("repos/%s/issues/%d", ref.Repo, ref.Number), &d)
		add(ref, d, err)
	}
	return out
}

// describe renders blockers for a tick line: "#1 (open), other/x#2 (open)".
func describe(bs []Blocker) string {
	parts := make([]string, len(bs))
	for i, b := range bs {
		parts[i] = b.Ref + " (" + b.State + ")"
	}
	return strings.Join(parts, ", ")
}

// DepsOK adds deps-ok to a held ready issue so the next tick dispatches it despite its blockers.
func (f *Factory) DepsOK(ctx context.Context, repo string, number int) error {
	r, is, err := f.target(ctx, repo, number)
	if err != nil {
		return err
	}
	if SkipReason(is, r.Label) != "" || len(f.blockers(ctx, r, is)) == 0 {
		return InputError(fmt.Sprintf("%s#%d is not a held ready issue: reload the dashboard", repo, number))
	}
	if _, err := f.Run(ctx, "", "", f.GH, "issue", "edit", strconv.Itoa(number), "-R", r.Name, "--add-label", labelDepsOK); err != nil {
		return fmt.Errorf("could not add %s (%v): check `gh auth status` and retry", labelDepsOK, err)
	}
	return nil
}
