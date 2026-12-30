// Command ergasterion dispatches GitHub issues labeled ready to T3 Code threads and serves a dashboard.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/exokomodo/ergasterion/internal/factory"
)

const usage = `ergasterion: a local agent factory for T3 Code.

It watches active repos for GitHub issues labeled "ready", starts one T3 thread
per issue to implement it, and serves a dashboard of running work and provider usage.

Usage:
  ergasterion doctor                       check t3, gh, and every active repo
  ergasterion repo add <path> [flags]      activate a local checkout
      --label NAME                           readiness label (default "ready")
      --provider ID --model SLUG             pin the T3 provider and model (pass both)
  ergasterion repo remove <path|owner/name>
  ergasterion repo list
  ergasterion tick [--dry-run]             run one dispatch pass
  ergasterion run                          tick on the interval and serve the dashboard
  ergasterion serve                        serve the dashboard only
  ergasterion dashboard [-o FILE]          write a static HTML snapshot (stdout by default)
  ergasterion verify [--dir PATH] [--json] run .ergasterion pre-review exit conditions
  ergasterion workflow <subcmd> [flags]    show, validate, graph, or init .ergasterion/

Limits: at most maxConcurrent agents may be working (building and testing), and
at most maxActive in total, counting agents idle while their PR waits on checks,
the merge queue, or input. maxActive defaults to twice maxConcurrent. Waiting
agents resume when checks fail, so working agents can briefly exceed
maxConcurrent, up to maxActive; lower maxActive if memory runs short.

Cleanup: each tick also removes the worktree and local branch of an issue it
dispatched once the issue is closed, its thread is idle, and the work is merged.
Set keepWorktrees to true in the config to turn that off.

Config: $ERGASTERION_CONFIG or <user config dir>/ergasterion/config.json
Start with: ergasterion doctor, then ergasterion repo add <path>, then ergasterion tick --dry-run
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(usage)
		return nil
	}
	cfgPath, err := factory.ConfigPath()
	if err != nil {
		return err
	}
	cfg, err := factory.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	f := &factory.Factory{
		Config: cfg, Run: factory.ExecRunner, T3Home: factory.T3Home(),
		StateDir: filepath.Dir(cfgPath), Out: os.Stdout,
	}
	t3, t3Err := factory.FindT3()
	gh, ghErr := factory.FindGH()
	f.T3, f.GH = t3, gh
	needTools := func() error { return errors.Join(t3Err, ghErr) }

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "repo":
		return repoCmd(ctx, f, cfgPath, rest, needTools)
	case "tick":
		fs := newFlags("tick", "[--dry-run]")
		dry := fs.Bool("dry-run", false, "report what would be dispatched and removed without changing anything")
		if err := parse(fs, rest); err != nil {
			return err
		}
		if err := needTools(); err != nil {
			return err
		}
		_, err := f.Tick(ctx, *dry)
		return err
	case "run", "serve":
		if err := parse(newFlags(cmd, ""), rest); err != nil {
			return err
		}
		if err := needTools(); err != nil {
			return err
		}
		return serve(ctx, f, cmd == "run")
	case "dashboard":
		fs := newFlags("dashboard", "[-o FILE]")
		out := fs.String("o", "", "write to `FILE` instead of stdout")
		if err := parse(fs, rest); err != nil {
			return err
		}
		if err := needTools(); err != nil {
			return err
		}
		var w io.Writer = os.Stdout
		if *out != "" {
			file, err := os.Create(*out)
			if err != nil {
				return fmt.Errorf("cannot write %s (%v): pick a writable path", *out, err)
			}
			defer file.Close()
			w = file
		}
		return factory.WriteSnapshot(w, f.BuildState(ctx))
	case "doctor":
		if err := parse(newFlags("doctor", ""), rest); err != nil {
			return err
		}
		return doctor(ctx, f, cfgPath, t3Err, ghErr)
	case "verify":
		return verifyCmd(ctx, rest)
	case "workflow":
		return workflowCmd(rest)
	}
	return fmt.Errorf("unknown command %q: run `ergasterion --help` for usage", cmd)
}

func newFlags(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: ergasterion %s %s\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses flags and returns positional args, allowing flags after the first positional.
func parse(fs *flag.FlagSet, args []string, positional ...*string) error {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				os.Exit(0)
			}
			return fmt.Errorf("%v: run `ergasterion %s -h` for usage", err, fs.Name())
		}
		if fs.NArg() == 0 {
			break
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) != len(positional) {
		return fmt.Errorf("expected %d argument(s), got %d: run `ergasterion %s -h` for usage", len(positional), len(pos), fs.Name())
	}
	for i, p := range positional {
		*p = pos[i]
	}
	return nil
}

func repoCmd(ctx context.Context, f *factory.Factory, cfgPath string, args []string, needTools func() error) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print("Usage:\n  ergasterion repo add <path> [--label NAME] [--provider ID --model SLUG]\n  ergasterion repo remove <path|owner/name>\n  ergasterion repo list\n")
		if len(args) == 0 {
			return errors.New("missing repo subcommand: use add, remove, or list")
		}
		return nil
	}
	switch args[0] {
	case "add":
		fs := newFlags("repo add", "<path> [--label NAME] [--provider ID --model SLUG]")
		label := fs.String("label", "ready", "readiness label")
		provider := fs.String("provider", "", "T3 provider instance id (with --model)")
		model := fs.String("model", "", "model slug (with --provider)")
		var path string
		if err := parse(fs, args[1:], &path); err != nil {
			return err
		}
		if err := needTools(); err != nil {
			return err
		}
		r, err := f.AddRepo(ctx, path, *label, *provider, *model)
		if err != nil {
			return err
		}
		f.Config.Upsert(r)
		if err := f.Config.Save(cfgPath); err != nil {
			return fmt.Errorf("cannot save %s (%v): check permissions or set ERGASTERION_CONFIG", cfgPath, err)
		}
		fmt.Printf("active: %s (%s, default branch %s, label %q)\nnext: ergasterion tick --dry-run\n", r.Name, r.Path, r.DefaultBranch, r.Label)
		return nil
	case "remove":
		var key string
		if err := parse(newFlags("repo remove", "<path|owner/name>"), args[1:], &key); err != nil {
			return err
		}
		if !f.Config.Remove(key) {
			return fmt.Errorf("%s is not an active repo: run `ergasterion repo list` to see them", key)
		}
		if err := f.Config.Save(cfgPath); err != nil {
			return err
		}
		fmt.Println("removed", key)
		return nil
	case "list":
		if err := parse(newFlags("repo list", ""), args[1:]); err != nil {
			return err
		}
		if len(f.Config.Repos) == 0 {
			fmt.Println("no active repos: run `ergasterion repo add <path>`")
			return nil
		}
		for _, r := range f.Config.Repos {
			pin := ""
			if provider, model := f.Config.RepoModel(r); provider != "" {
				pin = fmt.Sprintf("  provider %s/%s", provider, model)
			}
			fmt.Printf("%s  %s  branch %s  label %q%s\n", r.Name, r.Path, r.DefaultBranch, r.Label, pin)
		}
		return nil
	}
	return fmt.Errorf("unknown repo subcommand %q: use add, remove, or list", args[0])
}

func doctor(ctx context.Context, f *factory.Factory, cfgPath string, t3Err, ghErr error) error {
	fmt.Println("config:", cfgPath)
	failed := 0
	for _, c := range f.Doctor(ctx, t3Err, ghErr) {
		switch {
		case c.Err == nil:
			fmt.Printf("ok    %s\n", c.Name)
		case c.Warn:
			fmt.Printf("warn  %s: %v\n      fix: %s\n", c.Name, firstLine(c.Err), c.Fix)
		default:
			failed++
			fmt.Printf("FAIL  %s: %v\n      fix: %s\n", c.Name, firstLine(c.Err), c.Fix)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d check(s) failed: apply the fixes above and rerun `ergasterion doctor`", failed)
	}
	return nil
}

func firstLine(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	return s
}

func serve(ctx context.Context, f *factory.Factory, tick bool) error {
	interval, err := time.ParseDuration(f.Config.TickInterval)
	if err != nil || interval <= 0 {
		return fmt.Errorf("tickInterval %q is not a valid duration: set it to something like \"5m\" in the config", f.Config.TickInterval)
	}
	srv := factory.NewServer(f)
	hs := &http.Server{Addr: f.Config.Addr, Handler: srv, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	fmt.Printf("dashboard: http://%s (Ctrl-C to stop)\n", f.Config.Addr)

	var tc <-chan time.Time
	if tick {
		if len(f.Config.Repos) == 0 {
			fmt.Println("no active repos yet: run `ergasterion repo add <path>`; ticks will report until you do")
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		tc = t.C
		doTick(ctx, f, srv)
	}
	for {
		select {
		case <-ctx.Done():
			shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return hs.Shutdown(shut)
		case err := <-errc:
			return fmt.Errorf("dashboard server stopped (%v): is %s already in use? change addr in the config", err, f.Config.Addr)
		case <-tc:
			doTick(ctx, f, srv)
		}
	}
}

func doTick(ctx context.Context, f *factory.Factory, srv *factory.Server) {
	fmt.Println("tick", time.Now().Format(time.RFC3339))
	// Reload so `repo add` and `repo remove` apply without a restart.
	if path, err := factory.ConfigPath(); err == nil {
		if cfg, err := factory.LoadConfig(path); err == nil {
			srv.SetConfig(cfg)
		} else {
			fmt.Fprintln(os.Stderr, "config reload failed, keeping the previous one:", err)
		}
	}
	if _, err := f.Tick(ctx, false); err != nil {
		fmt.Fprintln(os.Stderr, "tick error:", err)
	}
	srv.Invalidate()
}

func verifyCmd(ctx context.Context, args []string) error {
	fs := newFlags("verify", "[--dir PATH] [--json]")
	dir := fs.String("dir", ".", "repository path containing .ergasterion/")
	asJSON := fs.Bool("json", false, "print JSON results")
	if err := parse(fs, args); err != nil {
		return err
	}
	wf, err := factory.LoadWorkflow(*dir)
	if err != nil {
		return err
	}
	results, passed := factory.RunExitConditions(ctx, *dir, wf)
	if *asJSON {
		out := map[string]any{"passed": passed, "results": results}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
	} else if len(results) == 0 {
		fmt.Println("ok    no exit conditions configured")
	} else {
		for _, r := range results {
			if r.Passed {
				fmt.Printf("ok    %s (%s, %dms)\n", r.Name, r.Kind, r.DurationMS)
			} else {
				fmt.Printf("FAIL  %s (%s, exit %d, %dms): %s\n", r.Name, r.Kind, r.ExitCode, r.DurationMS, r.Error)
				if s := strings.TrimSpace(r.Stdout); s != "" {
					fmt.Printf("      stdout: %s\n", s)
				}
				if s := strings.TrimSpace(r.Stderr); s != "" {
					fmt.Printf("      stderr: %s\n", s)
				}
			}
		}
	}
	if !passed {
		return errors.New("one or more pre-review exit conditions failed")
	}
	return nil
}

func workflowCmd(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print("Usage:\n  ergasterion workflow show [--dir PATH] [--json]\n  ergasterion workflow validate [--dir PATH]\n  ergasterion workflow graph [--dir PATH] [--repo OWNER/NAME] [--issue N]\n  ergasterion workflow init [--dir PATH]\n")
		if len(args) == 0 {
			return errors.New("missing workflow subcommand: use show, validate, graph, or init")
		}
		return nil
	}
	switch args[0] {
	case "show":
		fs := newFlags("workflow show", "[--dir PATH] [--json]")
		dir := fs.String("dir", ".", "repository path")
		asJSON := fs.Bool("json", false, "print JSON")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		wf, err := factory.LoadWorkflow(*dir)
		if err != nil {
			return err
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(wf)
		}
		mode := "default"
		if wf.Custom {
			mode = "custom (" + wf.SourceDir + ")"
		}
		fmt.Printf("workflow: %s\n", mode)
		if len(wf.PromptSources) > 0 {
			fmt.Printf("prompt sources: %s\n", strings.Join(wf.PromptSources, ", "))
		}
		fmt.Printf("nodes: %d, edges: %d, exit conditions: %d\n", len(wf.Graph.Nodes), len(wf.Graph.Edges), len(wf.ExitConditions))
		fmt.Printf("\nprompt:\n%s\n", wf.Prompt)
		return nil
	case "validate":
		fs := newFlags("workflow validate", "[--dir PATH]")
		dir := fs.String("dir", ".", "repository path")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		wf, err := factory.LoadWorkflow(*dir)
		if err != nil {
			return err
		}
		mode := "default"
		if wf.Custom {
			mode = "custom"
		}
		fmt.Printf("ok (%s: %d nodes, %d edges, %d exit condition(s))\n", mode, len(wf.Graph.Nodes), len(wf.Graph.Edges), len(wf.ExitConditions))
		return nil
	case "graph":
		fs := newFlags("workflow graph", "[--dir PATH] [--repo OWNER/NAME] [--issue N]")
		dir := fs.String("dir", ".", "repository path")
		repo := fs.String("repo", "", "owner/name")
		issue := fs.Int("issue", 0, "issue number")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		wf, err := factory.LoadWorkflow(*dir)
		if err != nil {
			return err
		}
		b, err := factory.OrganonGraphJSON(wf, *repo, *issue, "", "")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	case "init":
		fs := newFlags("workflow init", "[--dir PATH]")
		dir := fs.String("dir", ".", "repository path")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		created, err := factory.InitWorkflow(*dir)
		if err != nil {
			return err
		}
		for _, c := range created {
			fmt.Println("created", c)
		}
		return nil
	}
	return fmt.Errorf("unknown workflow subcommand %q: use show, validate, graph, or init", args[0])
}
