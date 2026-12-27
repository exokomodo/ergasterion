package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// worktree is one linked worktree from `git worktree list`; branch is empty when HEAD is detached.
type worktree struct {
	path, head, branch string
	locked             bool
}

// forIssue reports whether the worktree's folder or branch is named for issue n, the way dispatch names
// them. It only narrows which threads are looked up; the thread's recorded path is what proves ownership.
func (w worktree) forIssue(n int) bool {
	prefix := fmt.Sprintf("%d_", n)
	return strings.HasPrefix(filepath.Base(w.path), prefix) || strings.HasPrefix(w.branch, prefix)
}

func (f *Factory) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := f.Run(ctx, dir, "", "git", args...)
	return string(out), err
}

// worktrees lists the repo's linked worktrees, leaving out the main one and any whose folder is gone.
func (f *Factory) worktrees(ctx context.Context, repoPath string) ([]worktree, error) {
	out, err := f.git(ctx, repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var wts []worktree
	for i, block := range strings.Split(strings.TrimSpace(out), "\n\n") {
		var w worktree
		gone := false
		for _, line := range strings.Split(block, "\n") {
			key, val, _ := strings.Cut(line, " ")
			switch key {
			case "worktree":
				w.path = realPath(val)
			case "HEAD":
				w.head = val
			case "branch":
				w.branch = strings.TrimPrefix(val, "refs/heads/")
			case "locked":
				w.locked = true
			case "prunable":
				gone = true
			}
		}
		// git always lists the main worktree first. The configured checkout may itself be a linked one.
		if i > 0 && !gone && w.path != realPath(repoPath) {
			wts = append(wts, w)
		}
	}
	return wts, nil
}

// realPath resolves symlinks so paths from git and T3 compare equal.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// threadWorktree returns a thread's current status and worktree path, which `t3 thread list` leaves out.
func (f *Factory) threadWorktree(ctx context.Context, id string) (status, path string, err error) {
	out, err := f.Run(ctx, "", "", f.T3, "thread", "show", "--json", "--messages", "1", id)
	if err != nil {
		return "", "", err
	}
	var v struct {
		Thread struct {
			Status       string `json:"status"`
			WorktreePath string `json:"worktreePath"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", "", fmt.Errorf("t3 thread show returned unexpected output: %w", err)
	}
	if v.Thread.WorktreePath != "" {
		path = realPath(v.Thread.WorktreePath)
	}
	return v.Thread.Status, path, nil
}

// cleanWorktrees removes the finished worktrees that factory threads of r were started in, with their
// branches, and says why it keeps the others. Failures are only reported.
func (f *Factory) cleanWorktrees(ctx context.Context, r Repo, threads []Thread, dryRun bool, say func(string, ...any)) {
	wts, err := f.worktrees(ctx, r.Path)
	if err != nil {
		say("%s: cannot list worktrees, removing none (%v)", r.Name, err)
		return
	}
	owned := map[string]int{}   // worktree path to issue number
	busy := map[string]string{} // worktree path to the status of a thread still using it
	// look reports whether the cleanup may go on: not knowing where an active thread works must stop it.
	look := func(t Thread, number int) bool {
		status, path, err := f.threadWorktree(ctx, t.ThreadID)
		active := t.IsActive() || t.WaitingForInput
		if err != nil {
			say("%s: cannot read thread %s, not removing its worktree (%v)", r.Name, t.ThreadID, err)
			return !active
		}
		if path == "" {
			return true
		}
		if number > 0 {
			owned[path] = number
		}
		switch {
		case activeStatus[status]:
			busy[path] = status
		case t.WaitingForInput:
			busy[path] = "waiting"
		case active:
			busy[path] = t.Status
		}
		return true
	}
	var others []Thread
	for _, t := range threads {
		n, ok := titleNumber(t.Title, TitlePrefix, r.Name)
		if ok && slices.ContainsFunc(wts, func(w worktree) bool { return w.forIssue(n) }) {
			if !look(t, n) {
				return
			}
		} else if t.IsActive() || t.WaitingForInput {
			others = append(others, t)
		}
	}
	if len(owned) == 0 {
		return
	}
	// Any other active thread, such as the owner's, may be working in a factory worktree too.
	for _, t := range others {
		if !look(t, 0) {
			return
		}
	}
	for _, w := range wts {
		n, ok := owned[w.path]
		if !ok {
			continue
		}
		ref := fmt.Sprintf("%s#%d", r.Name, n)
		if status := busy[w.path]; status != "" {
			say("keep worktree %s (%s): thread is %s", ref, w.path, status)
			continue
		}
		plan, why := f.planRemoval(ctx, r, w, wts, n)
		switch {
		case why != "":
			say("keep worktree %s (%s): %s", ref, w.path, why)
		case dryRun:
			say("would remove worktree %s (%s)", ref, w.path)
		default:
			if err := f.removeWorktree(ctx, r, w, plan); err != nil {
				say("failed to remove worktree %s (%s): %v", ref, w.path, err)
				continue
			}
			say("removed worktree %s (%s)", ref, w.path)
		}
	}
}

// removal is what has to happen besides removing the worktree itself.
type removal struct {
	nested []nestedWorktree
	force  bool // the worktree tracks submodules, which git only removes when forced
}

// nestedWorktree is a submodule checkout that is a linked worktree of gitDir, the submodule's repository.
type nestedWorktree struct{ path, gitDir, branch string }

// planRemoval returns how to remove a finished worktree, or why it has to stay.
func (f *Factory) planRemoval(ctx context.Context, r Repo, w worktree, all []worktree, number int) (removal, string) {
	if w.locked {
		return removal{}, "it is locked"
	}
	for _, o := range all {
		if strings.HasPrefix(o.path, w.path+string(filepath.Separator)) {
			return removal{}, "it contains another worktree: " + o.path
		}
	}
	plan, why := f.checkClean(ctx, w)
	if why != "" {
		return plan, why
	}
	var is Issue
	if err := f.ghJSON(ctx, &is, "api", fmt.Sprintf("repos/%s/issues/%d", r.Name, number)); err != nil {
		return plan, fmt.Sprintf("cannot read the issue (%v)", err)
	}
	if is.has(labelBlocked) {
		return plan, "issue is blocked"
	}
	if is.State != "closed" {
		return plan, "issue is " + is.State
	}
	return plan, f.unmerged(ctx, r, w)
}

// unmerged returns why w's HEAD does not count as merged, or "" if it does.
func (f *Factory) unmerged(ctx context.Context, r Repo, w worktree) string {
	in, err := f.contained(ctx, w.path, "refs/heads/"+r.DefaultBranch, "refs/remotes/origin/"+r.DefaultBranch)
	if err != nil {
		return fmt.Sprintf("cannot compare it with %s (%v)", r.DefaultBranch, err)
	}
	if in {
		return ""
	}
	// Squash merges leave HEAD out of the default branch, so ask GitHub which pull requests end at it.
	var prs []struct {
		Number   int     `json:"number"`
		State    string  `json:"state"`
		MergedAt *string `json:"merged_at"`
		Head     struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	err = f.ghJSON(ctx, &prs, "api", fmt.Sprintf("repos/%s/commits/%s/pulls", r.Name, w.head))
	// GitHub answers 422 for a commit that was never pushed, which is simply not merged.
	if err != nil && !strings.Contains(err.Error(), "No commit found") {
		return fmt.Sprintf("cannot look up its pull request (%v)", err)
	}
	merged := false
	why := fmt.Sprintf("HEAD %.9s is not in %s and is not the head of a merged pull request", w.head, r.DefaultBranch)
	for _, pr := range prs {
		switch {
		case pr.State == "open":
			return fmt.Sprintf("pull request #%d is open", pr.Number)
		case pr.Head.SHA != w.head:
		case pr.MergedAt != nil:
			merged = true
		default:
			why = fmt.Sprintf("pull request #%d was closed without merging", pr.Number)
		}
	}
	if merged {
		return ""
	}
	return why
}

// contained reports whether any ref matching patterns contains the HEAD of the checkout at dir.
func (f *Factory) contained(ctx context.Context, dir string, patterns ...string) (bool, error) {
	out, err := f.git(ctx, dir, append([]string{"for-each-ref", "--count=1", "--contains", "HEAD"}, patterns...)...)
	return strings.TrimSpace(out) != "", err
}

// status returns the untracked paths of the checkout at dir and the first tracked path with changes.
func (f *Factory) status(ctx context.Context, dir string) (untracked []string, changed string, err error) {
	out, err := f.git(ctx, dir, "--no-optional-locks", "status", "--porcelain", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, "", err
	}
	for _, e := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if p, ok := strings.CutPrefix(e, "?? "); ok {
			untracked = append(untracked, p)
		} else if len(e) > 3 && changed == "" {
			changed = e[3:]
		}
	}
	return untracked, changed, nil
}

// submodules returns the paths the checkout at dir tracks as submodules.
func (f *Factory) submodules(ctx context.Context, dir string) ([]string, error) {
	out, err := f.git(ctx, dir, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range strings.Split(out, "\x00") {
		if meta, p, ok := strings.Cut(e, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// checkClean returns why removing w would lose work, or else the nested submodule worktrees to remove first.
func (f *Factory) checkClean(ctx context.Context, w worktree) (removal, string) {
	var plan removal
	untracked, changed, err := f.status(ctx, w.path)
	if err != nil {
		return plan, fmt.Sprintf("cannot check it for changes (%v)", err)
	}
	tracked, err := f.submodules(ctx, w.path)
	if err != nil {
		return plan, fmt.Sprintf("cannot check it for submodules (%v)", err)
	}
	common, err := f.git(ctx, w.path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return plan, fmt.Sprintf("cannot find its repository (%v)", err)
	}
	modules := filepath.Join(realPath(strings.TrimSpace(common)), "modules") + string(filepath.Separator)
	plan.force = len(tracked) > 0

	for i, p := range append(slices.Clone(untracked), tracked...) {
		isTracked := i >= len(untracked)
		dir := filepath.Join(w.path, p)
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			if isTracked {
				continue // a submodule that is not checked out
			}
			return plan, "untracked: " + p
		}
		name := strings.TrimSuffix(p, "/")
		out, err := f.git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
		dirs := strings.Split(strings.TrimSpace(out), "\n")
		if err != nil || len(dirs) != 2 {
			return plan, fmt.Sprintf("cannot check %s (%v)", name, err)
		}
		gitDir := realPath(dirs[1])
		linked := realPath(dirs[0]) != gitDir
		if linked && !strings.HasPrefix(gitDir, modules) || !linked && !isTracked {
			return plan, "untracked: " + p // some other repository, not a submodule of this one
		}
		kind := "submodule "
		if linked {
			kind = "submodule worktree "
		}
		if why := f.submoduleLoss(ctx, dir, linked); why != "" {
			return plan, kind + name + " " + why
		}
		if linked {
			branch, err := f.git(ctx, dir, "branch", "--show-current")
			if err != nil {
				return plan, fmt.Sprintf("cannot check %s (%v)", name, err)
			}
			plan.nested = append(plan.nested, nestedWorktree{path: dir, gitDir: gitDir, branch: strings.TrimSpace(branch)})
		}
	}
	if changed != "" {
		return plan, "uncommitted changes: " + changed
	}
	return plan, ""
}

// submoduleLoss returns what removing the submodule checkout at dir would lose, or "". A linked worktree
// shares its repository, so only its HEAD matters; an unlinked checkout takes its whole repository with it.
func (f *Factory) submoduleLoss(ctx context.Context, dir string, linked bool) string {
	untracked, changed, err := f.status(ctx, dir)
	switch {
	case err != nil:
		return fmt.Sprintf("cannot be checked (%v)", err)
	case len(untracked) > 0:
		return "has untracked: " + untracked[0]
	case changed != "":
		return "has uncommitted changes: " + changed
	}
	inner, err := f.submodules(ctx, dir)
	if err != nil {
		return fmt.Sprintf("cannot be checked (%v)", err)
	}
	for _, p := range inner {
		if _, err := os.Lstat(filepath.Join(dir, p, ".git")); err == nil {
			return "has a submodule of its own checked out: " + p
		}
	}
	if linked {
		if pushed, err := f.contained(ctx, dir, "refs/remotes"); err != nil {
			return fmt.Sprintf("cannot be checked (%v)", err)
		} else if !pushed {
			return "has a commit that is on no remote branch"
		}
		return ""
	}
	// refs/t3 holds the checkpoints T3 commits on every turn, which are never pushed.
	out, err := f.git(ctx, dir, "rev-list", "--max-count=1", "HEAD", "--exclude=refs/t3/*", "--all", "--not", "--remotes")
	if err != nil {
		return fmt.Sprintf("cannot be checked (%v)", err)
	}
	if strings.TrimSpace(out) != "" {
		return "has commits that are on no remote branch"
	}
	return ""
}

// removeWorktree carries out a plan from planRemoval.
func (f *Factory) removeWorktree(ctx context.Context, r Repo, w worktree, plan removal) error {
	for _, n := range plan.nested {
		// The submodule's main checkout may be gone, and git then fails unless given another work tree.
		repo := []string{"--git-dir=" + n.gitDir, "--work-tree=" + n.gitDir}
		if err := f.dropWorktree(ctx, r.Path, repo, n.path, n.branch, false); err != nil {
			return fmt.Errorf("submodule worktree %s: %w", n.path, err)
		}
	}
	branch := w.branch
	if branch == r.DefaultBranch {
		branch = ""
	}
	return f.dropWorktree(ctx, r.Path, nil, w.path, branch, plan.force)
}

// dropWorktree removes one worktree and its branch. global holds git options that select the repository.
func (f *Factory) dropWorktree(ctx context.Context, dir string, global []string, path, branch string, force bool) error {
	run := func(args ...string) error {
		_, err := f.git(ctx, dir, append(slices.Clone(global), args...)...)
		return err
	}
	remove := []string{"worktree", "remove", path}
	if force {
		remove = append(remove, "--force")
	}
	if err := run(remove...); err != nil {
		return err
	}
	if err := run("worktree", "prune"); err != nil {
		return fmt.Errorf("worktree removed, prune failed: %w", err)
	}
	if branch == "" {
		return nil
	}
	if err := run("branch", "-D", "--", branch); err != nil {
		return fmt.Errorf("worktree removed, branch %s left behind: %w", branch, err)
	}
	return nil
}
