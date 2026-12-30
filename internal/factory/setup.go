package factory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type permEntry struct {
	at   time.Time
	perm string
}

func canLabelPermission(perm string) bool {
	switch strings.ToUpper(strings.TrimSpace(perm)) {
	case "ADMIN", "MAINTAIN", "WRITE", "TRIAGE":
		return true
	default:
		return false
	}
}

// RepoPermission returns the GitHub viewerPermission for r using the configured gh account.
func (f *Factory) RepoPermission(ctx context.Context, r Repo) (string, error) {
	out, err := f.ghRun(ctx, "", "", "repo", "view", r.Name, "--json", "viewerPermission")
	if err != nil {
		return "", err
	}
	var v struct {
		ViewerPermission string `json:"viewerPermission"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("gh repo view returned unexpected output (%v): check `gh repo view %s --json viewerPermission`", err, r.Name)
	}
	return v.ViewerPermission, nil
}

func (f *Factory) repoPermissionCached(ctx context.Context, r Repo) (string, error) {
	f.imu.Lock()
	e, ok := f.pcache[r.Name]
	f.imu.Unlock()
	if ok && time.Since(e.at) < issueTTL {
		return e.perm, nil
	}
	perm, err := f.RepoPermission(ctx, r)
	if err != nil {
		return "", err
	}
	f.imu.Lock()
	if f.pcache == nil {
		f.pcache = map[string]permEntry{}
	}
	f.pcache[r.Name] = permEntry{at: time.Now(), perm: perm}
	f.imu.Unlock()
	return perm, nil
}

var factoryLabels = []struct{ name, color, desc string }{
	{labelInProgress, "fbca04", "An ergasterion agent is working on this"},
	{labelBlocked, "d73a4a", "An ergasterion agent could not finish this"},
	{labelDepsOK, "c5def5", "Dispatch even if dependencies are unresolved"},
}

// MissingLabels returns which of the factory labels (plus ready) the repo lacks.
func (f *Factory) MissingLabels(ctx context.Context, r Repo) ([]string, error) {
	var have []Label
	if err := f.ghJSON(ctx, &have, "label", "list", "--repo", r.Name, "--json", "name", "--limit", "1000"); err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, l := range have {
		set[l.Name] = true
	}
	var missing []string
	for _, n := range []string{r.Label, labelInProgress, labelBlocked, labelDepsOK} {
		if !set[n] {
			missing = append(missing, n)
		}
	}
	return missing, nil
}

// AddRepo resolves a local checkout, prepares its labels and T3 project, and returns the Repo to save.
func (f *Factory) AddRepo(ctx context.Context, path, label, provider, model string) (Repo, error) {
	if (provider == "") != (model == "") {
		return Repo{}, fmt.Errorf("--provider and --model must be passed together")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Repo{}, err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return Repo{}, fmt.Errorf("%s is not a directory: pass the path of a local git checkout", abs)
	}
	var view struct {
		NameWithOwner    string `json:"nameWithOwner"`
		DefaultBranchRef struct {
			Name string `json:"name"`
		} `json:"defaultBranchRef"`
	}
	out, err := f.ghRun(ctx, abs, "", "repo", "view", "--json", "nameWithOwner,defaultBranchRef")
	if err == nil {
		err = json.Unmarshal(out, &view)
	}
	if err != nil || view.NameWithOwner == "" {
		return Repo{}, fmt.Errorf("cannot resolve the GitHub repo for %s (%v): make sure it is a clone with a GitHub remote and run `gh auth login`", abs, err)
	}
	r := Repo{Path: abs, Name: view.NameWithOwner, DefaultBranch: view.DefaultBranchRef.Name, Label: label, Provider: provider, Model: model}
	if r.Label == "" {
		r.Label = "ready"
	}
	missing, err := f.MissingLabels(ctx, r)
	if err != nil {
		return Repo{}, fmt.Errorf("cannot list labels on %s (%v): check `gh auth status`", r.Name, err)
	}
	for _, n := range missing {
		color, desc := "0e8a16", "Ready for an ergasterion agent"
		for _, l := range factoryLabels {
			if l.name == n {
				color, desc = l.color, l.desc
			}
		}
		if _, err := f.ghRun(ctx, "", "", "label", "create", n, "--repo", r.Name, "--color", color, "--description", desc, "--force"); err != nil {
			return Repo{}, fmt.Errorf("cannot create label %q on %s (%v): you need write access to the repo", n, r.Name, err)
		}
		fmt.Fprintf(f.Out, "created label %s on %s\n", n, r.Name)
	}
	if _, err := f.Threads(ctx, abs); err != nil {
		if _, err := f.Run(ctx, "", "", f.T3, "project", "add", abs); err != nil {
			return Repo{}, fmt.Errorf("cannot register %s with T3 Code (%v): start T3 Code and retry", abs, err)
		}
		fmt.Fprintf(f.Out, "registered %s as a T3 project\n", abs)
	}
	return r, nil
}

// Check is one doctor result. Warn checks do not fail the run.
type Check struct {
	Name string
	Err  error
	Fix  string
	Warn bool
}

// Doctor checks the environment. t3Err and ghErr are the results of FindT3 and FindGH.
func (f *Factory) Doctor(ctx context.Context, t3Err, ghErr error) []Check {
	var cs []Check
	add := func(name string, err error, fix string) { cs = append(cs, Check{Name: name, Err: err, Fix: fix}) }

	add("t3 binary", t3Err, "install T3 Code or add ~/.t3/bin to PATH")
	if t3Err == nil {
		project := ""
		if len(f.Config.Repos) > 0 {
			project = f.Config.Repos[0].Path
		}
		var err error
		if project != "" {
			_, err = f.Threads(ctx, project)
		} else {
			_, err = f.Run(ctx, "", "", f.T3, "thread", "list", "--json")
		}
		c := Check{Name: "T3 server reachable", Err: err, Fix: "start the T3 Code app, then retry"}
		if err != nil && project == "" {
			c.Warn, c.Fix = true, "could not verify without a project; add one with `ergasterion repo add <path>` and rerun doctor"
		}
		cs = append(cs, c)
	}
	add("gh binary", ghErr, "install the GitHub CLI from https://cli.github.com")
	if ghErr == nil {
		_, err := f.ghRun(ctx, "", "", "auth", "status")
		fix := "run `gh auth login`"
		if f.Config != nil && f.Config.GHUser != "" {
			fix = fmt.Sprintf("run `gh auth login` for %s or update `ghUser` in the config", f.Config.GHUser)
		}
		add("gh authenticated", err, fix)
	}
	if c := f.Config; c.MaxActive > 0 && c.MaxActive < c.MaxConcurrent {
		cs = append(cs, Check{Name: "limits", Warn: true,
			Err: fmt.Errorf("maxActive (%d) is below maxConcurrent (%d), so it is treated as %d", c.MaxActive, c.MaxConcurrent, c.MaxConcurrent),
			Fix: fmt.Sprintf("set maxActive to at least %d in the config, or remove it to use the default of twice maxConcurrent", c.MaxConcurrent)})
	}
	if len(f.Config.Repos) == 0 {
		cs = append(cs, Check{Name: "active repos", Err: fmt.Errorf("none configured"), Fix: "run `ergasterion repo add <path>`", Warn: true})
	}
	for _, r := range f.Config.Repos {
		_, err := os.Stat(r.Path)
		add(r.Name+": path exists", err, "restore the checkout or run `ergasterion repo remove "+r.Name+"`")
		if err != nil {
			continue
		}
		_, err = f.Run(ctx, r.Path, "", "git", "rev-parse", "--git-dir")
		add(r.Name+": is a git repo", err, "clone the repo again at "+r.Path)
		if t3Err == nil {
			_, err = f.Threads(ctx, r.Path)
			add(r.Name+": T3 project", err, "run `t3 project add "+r.Path+"` or rerun `ergasterion repo add "+r.Path+"`")
		}
		if ghErr == nil {
			acct := "active gh account"
			if f.Config != nil && f.Config.GHUser != "" {
				acct = "gh account " + f.Config.GHUser
			}
			perm, perr := f.RepoPermission(ctx, r)
			switch {
			case perr != nil:
				cs = append(cs, Check{Name: r.Name + ": label access", Err: perr, Fix: "check `gh auth status` and repository permissions", Warn: true})
			case !canLabelPermission(perm):
				level := strings.ToLower(strings.TrimSpace(perm))
				if level == "" {
					level = "no"
				}
				cs = append(cs, Check{
					Name: r.Name + ": label access",
					Err:  fmt.Errorf("%s has %s access and cannot label issues", acct, level),
					Fix:  `set "ghUser" in config.json to an account with write or triage access, or run ` + "`gh auth switch`",
					Warn: true,
				})
			default:
				cs = append(cs, Check{Name: r.Name + ": label access"})
			}
			missing, err := f.MissingLabels(ctx, r)
			if err == nil && len(missing) > 0 {
				err = fmt.Errorf("missing labels %v", missing)
			}
			add(r.Name+": labels", err, "rerun `ergasterion repo add "+r.Path+"` to create them")
		}
		_, wfErr := LoadWorkflow(r.Path)
		add(r.Name+": workflow", wfErr, "fix "+filepath.Join(r.Path, WorkflowDir)+" or run `ergasterion workflow validate --dir "+r.Path+"`")
	}
	return cs
}
