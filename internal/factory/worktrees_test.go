package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps git away from the developer's own hooks, signing, and ignore rules. It is set here
// rather than with t.Setenv so that the tests can run in parallel.
func TestMain(m *testing.M) {
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		os.Setenv(k, v)
	}
	os.Exit(m.Run())
}

// wtRepo is a real git repository with a bare origin, plus faked gh and t3 answers.
type wtRepo struct {
	t       *testing.T
	f       *Factory
	fr      *fakeRun
	out     *bytes.Buffer
	dir     string // parent of every checkout
	repo    string
	threads []Thread
	details map[string]string // thread ID to `t3 thread show` JSON
	issues  map[string]string // number to issue JSON
	pulls   map[string]string // commit to pull request list JSON
	failGit string            // git command substring that fails
}

func newWTRepo(t *testing.T) *wtRepo {
	t.Helper()
	t.Parallel()
	w := &wtRepo{t: t, dir: t.TempDir(), details: map[string]string{}, issues: map[string]string{}, pulls: map[string]string{}}
	w.repo = filepath.Join(w.dir, "r")
	w.clone("origin.git", w.repo)
	w.f, w.fr, w.out = harness(t, nil, nil, nil)
	w.f.Config.Repos[0].Path = w.repo
	prev := w.fr.respond
	w.fr.respond = func(cmd string) (string, error) {
		if cmd == "t3 thread list --project "+w.repo+" --json" {
			b, err := json.Marshal(w.threads)
			return string(b), err
		}
		if id, ok := strings.CutPrefix(cmd, "t3 thread show --json --messages 1 "); ok {
			if d := w.details[id]; d != "" {
				return d, nil
			}
			return "", errors.New("no such thread")
		}
		if n, ok := strings.CutPrefix(cmd, "gh api repos/o/r/issues/"); ok && !strings.Contains(n, "/") {
			return w.issues[n], nil
		}
		if rest, ok := strings.CutPrefix(cmd, "gh api repos/o/r/commits/"); ok {
			if p := w.pulls[strings.TrimSuffix(rest, "/pulls")]; p != "" {
				return p, nil
			}
			return "", errors.New("gh: No commit found for SHA: x (HTTP 422)")
		}
		return prev(cmd)
	}
	w.f.Run = func(ctx context.Context, dir, stdin, name string, args ...string) ([]byte, error) {
		if name != "git" {
			return w.fr.run(ctx, dir, stdin, name, args...)
		}
		if w.failGit != "" && strings.Contains(strings.Join(args, " "), w.failGit) {
			return nil, errors.New("disk on fire")
		}
		return ExecRunner(ctx, dir, stdin, name, args...)
	}
	return w
}

// clone makes a bare origin with one commit on main and clones it to dst.
func (w *wtRepo) clone(origin, dst string) {
	w.t.Helper()
	bare := filepath.Join(w.dir, origin)
	w.git(w.dir, "init", "-q", "--bare", "-b", "main", bare)
	w.git(w.dir, "clone", "-q", bare, dst)
	w.git(dst, "checkout", "-q", "-B", "main")
	w.commit(dst, "README")
	w.git(dst, "push", "-q", "-u", "origin", "main")
}

func (w *wtRepo) git(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *wtRepo) write(dir, name string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// commit adds a file and returns the new HEAD.
func (w *wtRepo) commit(dir, name string) string {
	w.t.Helper()
	w.write(dir, name)
	w.git(dir, "add", name)
	w.git(dir, "commit", "-q", "-m", name)
	return w.git(dir, "rev-parse", "HEAD")
}

func branchOf(n int) string { return fmt.Sprintf("%d_fix-the-thing", n) }

// worktree adds the worktree of a completed factory thread for a closed issue n.
func (w *wtRepo) worktree(n int) string {
	w.t.Helper()
	path := filepath.Join(w.dir, "wt", branchOf(n)+"-abc123")
	w.git(w.repo, "worktree", "add", "-q", "-b", branchOf(n), path, "main")
	w.issues[fmt.Sprint(n)] = `{"state":"closed"}`
	w.thread(fmt.Sprint("t", n), fmt.Sprintf("[ergasterion] o/r#%d: Fix the thing", n), "completed", path)
	return path
}

func (w *wtRepo) thread(id, title, status, path string) {
	w.threads = append(w.threads, Thread{ThreadID: id, Title: title, Status: status})
	w.details[id] = fmt.Sprintf(`{"thread":{"status":%q,"worktreePath":%q}}`, status, path)
}

// merged makes a commit in the worktree and records it as the head of a squash-merged pull request.
func (w *wtRepo) merged(n int) (path, head string) {
	w.t.Helper()
	path = w.worktree(n)
	head = w.commit(path, "feature")
	w.pull(head, head, "closed", `"2026-01-01T00:00:00Z"`)
	return path, head
}

func (w *wtRepo) pull(commit, head, state, mergedAt string) {
	w.pulls[commit] = fmt.Sprintf(`[{"number":7,"state":%q,"merged_at":%s,"head":{"sha":%q}}]`, state, mergedAt, head)
}

func (w *wtRepo) tick(dry bool) string {
	w.t.Helper()
	w.out.Reset()
	if _, err := w.f.Tick(context.Background(), dry); err != nil {
		w.t.Fatal(err)
	}
	return w.out.String()
}

func (w *wtRepo) hasBranch(repo, branch string) bool {
	w.t.Helper()
	return w.git(repo, "branch", "--list", branch) != ""
}

func (w *wtRepo) wantRemoved(path string, n int) {
	w.t.Helper()
	out := w.tick(false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		w.t.Fatalf("worktree still there (%v):\n%s", err, out)
	}
	if strings.Contains(w.git(w.repo, "worktree", "list"), filepath.Base(path)) || w.hasBranch(w.repo, branchOf(n)) {
		w.t.Fatalf("worktree entry or branch left behind:\n%s", out)
	}
	if !strings.Contains(out, fmt.Sprintf("removed worktree o/r#%d", n)) {
		w.t.Fatalf("removal not printed:\n%s", out)
	}
}

func (w *wtRepo) wantKept(path string, n int, why string) {
	w.t.Helper()
	out := w.tick(false)
	if _, err := os.Stat(path); err != nil || !w.hasBranch(w.repo, branchOf(n)) {
		w.t.Fatalf("worktree or branch removed (%v):\n%s", err, out)
	}
	if !strings.Contains(out, fmt.Sprintf("keep worktree o/r#%d ", n)) || !strings.Contains(out, why) {
		w.t.Fatalf("want a keep line with %q:\n%s", why, out)
	}
}

func TestWorktreeSquashMergedIsRemoved(t *testing.T) {
	w := newWTRepo(t)
	path, _ := w.merged(1)
	// Ignored build output does not keep a worktree.
	if err := os.WriteFile(filepath.Join(w.repo, ".git/info/exclude"), []byte("build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(path, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.write(path, "build/out")

	if out := w.tick(true); !strings.Contains(out, "would remove worktree o/r#1") {
		t.Fatalf("dry run did not announce the removal:\n%s", out)
	}
	if _, err := os.Stat(path); err != nil || !w.hasBranch(w.repo, branchOf(1)) {
		t.Fatalf("dry run removed something: %v", err)
	}
	w.wantRemoved(path, 1)
}

func TestWorktreeWithoutCommitsIsRemovedOnceClosed(t *testing.T) {
	w := newWTRepo(t)
	path := w.worktree(1)
	w.issues["1"] = `{"state":"open"}`
	w.wantKept(path, 1, "issue is open")
	w.issues["1"] = `{"state":"closed"}`
	w.wantRemoved(path, 1)
}

func TestWorktreeKept(t *testing.T) {
	cases := []struct {
		name  string
		setup func(w *wtRepo, path, head string)
		why   string
	}{
		{"uncommitted change", func(w *wtRepo, path, _ string) {
			if err := os.WriteFile(filepath.Join(path, "README"), []byte("edited"), 0o644); err != nil {
				w.t.Fatal(err)
			}
		}, "uncommitted changes: README"},
		{"untracked file", func(w *wtRepo, path, _ string) { w.write(path, "notes") }, "untracked: notes"},
		{"commit after the merge", func(w *wtRepo, path, _ string) { w.commit(path, "late") }, "not the head of a merged pull request"},
		{"pushed commit after the merge", func(w *wtRepo, path, head string) {
			late := w.commit(path, "late")
			w.pulls[late] = "[]"
		}, "not the head of a merged pull request"},
		{"open pull request", func(w *wtRepo, _, head string) { w.pull(head, head, "open", "null") }, "pull request #7 is open"},
		{"closed unmerged pull request", func(w *wtRepo, _, head string) { w.pull(head, head, "closed", "null") }, "pull request #7 was closed without merging"},
		{"merged pull request with another head", func(w *wtRepo, _, head string) {
			w.pull(head, "0123", "closed", `"2026-01-01T00:00:00Z"`)
		}, "not the head of a merged pull request"},
		{"blocked issue", func(w *wtRepo, _, _ string) {
			w.issues["1"] = `{"state":"closed","labels":[{"name":"blocked"}]}`
		}, "issue is blocked"},
		{"unreadable issue", func(w *wtRepo, _, _ string) { w.issues["1"] = "" }, "cannot read the issue"},
		{"running thread", func(w *wtRepo, _, _ string) { w.threads[0].Status = "running" }, "thread is running"},
		{"waiting thread", func(w *wtRepo, _, _ string) { w.threads[0].Status = "waiting" }, "thread is waiting"},
		{"thread waiting for input", func(w *wtRepo, _, _ string) { w.threads[0].WaitingForInput = true }, "thread is waiting"},
		{"thread resumed since the list", func(w *wtRepo, path, _ string) {
			w.details["t1"] = fmt.Sprintf(`{"thread":{"status":"running","worktreePath":%q}}`, path)
		}, "thread is running"},
		{"someone else's running thread in it", func(w *wtRepo, path, _ string) { w.thread("mine", "my own thread", "running", path) }, "thread is running"},
		{"locked", func(w *wtRepo, path, _ string) { w.git(w.repo, "worktree", "lock", path) }, "locked"},
		{"another worktree inside it", func(w *wtRepo, path, _ string) {
			w.git(w.repo, "worktree", "add", "-q", "-b", "inner", filepath.Join(path, "inner"), "main")
		}, "contains another worktree"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWTRepo(t)
			path, head := w.merged(1)
			c.setup(w, path, head)
			w.wantKept(path, 1, c.why)
		})
	}
}

func TestWorktreeNotCreatedByFactoryIsIgnored(t *testing.T) {
	w := newWTRepo(t)
	manual, own := filepath.Join(w.dir, "1_manual"), filepath.Join(w.dir, "2_own")
	w.git(w.repo, "worktree", "add", "-q", "-b", "1_manual", manual, "main")
	w.git(w.repo, "worktree", "add", "-q", "-b", "2_own", own, "main")
	w.issues["1"], w.issues["2"] = `{"state":"closed"}`, `{"state":"closed"}`
	// A factory thread for issue 1 whose own worktree is long gone, and the owner's thread for issue 2.
	w.thread("t1", "[ergasterion] o/r#1: x", "completed", filepath.Join(w.dir, "gone"))
	w.thread("t2", "o/r#2: x", "completed", own)
	w.thread("t3", "[ergasterion:assess] o/r#2: x", "completed", own)
	out := w.tick(false)
	for _, p := range []string{manual, own} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was removed:\n%s", p, out)
		}
	}
	if strings.Contains(out, "worktree") {
		t.Fatalf("worktrees that are not the factory's must not be listed:\n%s", out)
	}
}

func TestWorktreeCleanupCanBeTurnedOff(t *testing.T) {
	w := newWTRepo(t)
	path, _ := w.merged(1)
	w.f.Config.KeepWorktrees = true
	if out := w.tick(false); strings.Contains(out, "worktree") {
		t.Fatalf("cleanup ran while turned off:\n%s", out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestWorktreeFailedRemovalDoesNotStopTheTick(t *testing.T) {
	w := newWTRepo(t)
	w.merged(1)
	second, _ := w.merged(2)
	w.failGit = "worktree remove " + filepath.Join(w.dir, "wt", branchOf(1))
	if real, err := filepath.EvalSymlinks(w.dir); err == nil {
		w.failGit = "worktree remove " + filepath.Join(real, "wt", branchOf(1))
	}
	prev := w.fr.respond
	w.fr.respond = func(cmd string) (string, error) {
		if strings.HasPrefix(cmd, "gh api repos/o/r/issues?") {
			b, err := json.Marshal([]Issue{issue(5)})
			return string(b), err
		}
		return prev(cmd)
	}
	out := w.tick(false)
	if !strings.Contains(out, "failed to remove worktree o/r#1") || !strings.Contains(out, "disk on fire") {
		t.Fatalf("failure not reported:\n%s", out)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) || !strings.Contains(out, "dispatched o/r#5") {
		t.Fatalf("the rest of the tick did not run:\n%s", out)
	}
}

// submodule adds a submodule to the main checkout without committing it, the way T3 leaves one behind
// after its removal from the default branch, and a nested worktree of it inside path.
func (w *wtRepo) submodule(path string) (nested, moduleDir string) {
	w.t.Helper()
	w.clone("sub.git", filepath.Join(w.dir, "sub-src"))
	w.git(w.repo, "submodule", "--quiet", "add", filepath.Join(w.dir, "sub.git"), "sub")
	nested = filepath.Join(path, "sub")
	w.git(filepath.Join(w.repo, "sub"), "worktree", "add", "-q", "-b", branchOf(1), nested)
	return nested, filepath.Join(w.repo, ".git", "modules", "sub")
}

func TestWorktreeNestedSubmoduleIsRemoved(t *testing.T) {
	for _, mainCheckoutGone := range []bool{false, true} {
		t.Run(fmt.Sprint("main checkout gone ", mainCheckoutGone), func(t *testing.T) {
			w := newWTRepo(t)
			path, _ := w.merged(1)
			_, module := w.submodule(path)
			if mainCheckoutGone {
				if err := os.RemoveAll(filepath.Join(w.repo, "sub")); err != nil {
					t.Fatal(err)
				}
			}
			w.wantRemoved(path, 1)
			if l := w.git(w.dir, "--git-dir", module, "--work-tree", module, "worktree", "list"); strings.Contains(l, branchOf(1)) {
				t.Fatalf("stale entry in the submodule:\n%s", l)
			}
			if b := w.git(w.dir, "--git-dir", module, "--work-tree", module, "branch"); strings.Contains(b, branchOf(1)) {
				t.Fatalf("submodule branch left behind:\n%s", b)
			}
		})
	}
}

func TestWorktreeNestedKept(t *testing.T) {
	cases := []struct {
		name  string
		setup func(w *wtRepo, path, nested string)
		why   string
	}{
		{"changes", func(w *wtRepo, _, nested string) { w.write(nested, "notes") }, "submodule worktree sub has untracked: notes"},
		{"unpushed commit", func(w *wtRepo, _, nested string) { w.commit(nested, "work") }, "submodule worktree sub has a commit that is on no remote branch"},
		{"another untracked file", func(w *wtRepo, path, _ string) { w.write(path, "zzz") }, "untracked: zzz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWTRepo(t)
			path, _ := w.merged(1)
			nested, _ := w.submodule(path)
			c.setup(w, path, nested)
			w.wantKept(path, 1, c.why)
			if _, err := os.Stat(nested); err != nil {
				t.Fatalf("nested worktree removed: %v", err)
			}
		})
	}
	t.Run("unrelated repository", func(t *testing.T) {
		w := newWTRepo(t)
		path, _ := w.merged(1)
		w.clone("other.git", filepath.Join(path, "other"))
		w.wantKept(path, 1, "untracked: other/")
	})
}

// git refuses to remove a worktree that tracks submodules unless forced, so those are checked here first.
func TestWorktreeWithTrackedSubmodule(t *testing.T) {
	setup := func(t *testing.T) (w *wtRepo, path string) {
		w = newWTRepo(t)
		w.clone("sub.git", filepath.Join(w.dir, "sub-src"))
		w.git(w.repo, "submodule", "--quiet", "add", filepath.Join(w.dir, "sub.git"), "sub")
		w.git(w.repo, "commit", "-q", "-m", "add submodule")
		path, _ = w.merged(1)
		return w, path
	}
	t.Run("not checked out", func(t *testing.T) {
		w, path := setup(t)
		w.wantRemoved(path, 1)
	})
	t.Run("nested worktree", func(t *testing.T) {
		w, path := setup(t)
		w.git(filepath.Join(w.repo, "sub"), "worktree", "add", "-q", "-f", "-b", branchOf(1), filepath.Join(path, "sub"))
		w.wantRemoved(path, 1)
		if l := w.git(filepath.Join(w.repo, "sub"), "worktree", "list"); strings.Contains(l, branchOf(1)) {
			t.Fatalf("stale entry in the submodule:\n%s", l)
		}
	})
	t.Run("own clone, pushed", func(t *testing.T) {
		w, path := setup(t)
		w.git(path, "submodule", "--quiet", "update", "--init")
		// T3 records a checkpoint commit per turn in every submodule clone; those are not anyone's work.
		sub := filepath.Join(path, "sub")
		checkpoint := w.git(sub, "commit-tree", "-m", "checkpoint", "HEAD^{tree}")
		w.git(sub, "update-ref", "refs/t3/orchestration-v2/checkpoints/x/ordinal/0", checkpoint)
		w.wantRemoved(path, 1)
	})
	t.Run("own clone, unpushed branch", func(t *testing.T) {
		w, path := setup(t)
		w.git(path, "submodule", "--quiet", "update", "--init")
		sub := filepath.Join(path, "sub")
		w.git(sub, "checkout", "-q", "-b", "side")
		w.commit(sub, "work")
		w.git(sub, "checkout", "-q", "--detach", "origin/main")
		w.wantKept(path, 1, "submodule sub has commits that are on no remote branch")
	})
}
