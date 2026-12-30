package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// WorkflowDir is the per-repository directory for custom implementation workflows.
const WorkflowDir = ".ergasterion"

const (
	defaultExitTimeout = 60 * time.Second
	maxExitTimeout     = 600 * time.Second
	maxExitOutputBytes = 64 * 1024
)

// ValidatorSpec defines a code-defined exit condition or node validator (Organon-compatible schema).
type ValidatorSpec struct {
	Name           string   `json:"name"`
	Kind           string   `json:"kind"` // shell, command, file_exists, file_contains
	Command        string   `json:"command,omitempty"`
	Args           []string `json:"args,omitempty"`
	Path           string   `json:"path,omitempty"`
	Contains       string   `json:"contains,omitempty"`
	WorkDir        string   `json:"work_dir,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

// ValidatorResult records the execution result of one exit condition or validator.
type ValidatorResult struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Passed     bool   `json:"passed"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// WorkflowNode declares one node inside the implementation subgraph (Organon-compatible schema).
type WorkflowNode struct {
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"` // task, verification, gate
	Title              string          `json:"title"`
	Description        string          `json:"description,omitempty"`
	AcceptanceCriteria []string        `json:"acceptance_criteria,omitempty"`
	Validators         []ValidatorSpec `json:"validators,omitempty"`
	MaxRetries         *int            `json:"max_retries,omitempty"`
}

// WorkflowEdge declares a directed edge inside the implementation subgraph (Organon-compatible schema).
type WorkflowEdge struct {
	ID            string `json:"id,omitempty"`
	From          string `json:"from"`
	To            string `json:"to"`
	Kind          string `json:"kind"` // depends_on, on_fail
	Condition     string `json:"condition,omitempty"`
	MaxTraversals *int   `json:"max_traversals,omitempty"`
}

// WorkflowGraph is the implementation work graph between issue pickup and PR review.
type WorkflowGraph struct {
	Title              string         `json:"title,omitempty"`
	LockedTopology     bool           `json:"locked_topology,omitempty"`
	DefaultCycleBudget int            `json:"default_cycle_budget,omitempty"`
	Nodes              []WorkflowNode `json:"nodes"`
	Edges              []WorkflowEdge `json:"edges"`
}

// WorkflowConfig is the JSON format of <repo>/.ergasterion/workflow.json.
type WorkflowConfig struct {
	Version        int             `json:"version,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	PromptFile     string          `json:"prompt_file,omitempty"`
	Graph          *WorkflowGraph  `json:"graph,omitempty"`
	ExitConditions []ValidatorSpec `json:"exit_conditions,omitempty"`
}

// ResolvedWorkflow is the effective implementation workflow for a repository.
type ResolvedWorkflow struct {
	Custom         bool            `json:"custom"`
	SourceDir      string          `json:"source_dir,omitempty"`
	Prompt         string          `json:"prompt"`
	PromptSources  []string        `json:"prompt_sources,omitempty"`
	Graph          WorkflowGraph   `json:"graph"`
	ExitConditions []ValidatorSpec `json:"exit_conditions"`
}

// WorkflowSummary is the read-only workflow summary exposed in dashboard state.
type WorkflowSummary struct {
	Custom             bool   `json:"custom"`
	HasPrompt          bool   `json:"hasPrompt"`
	NodeCount          int    `json:"nodeCount"`
	ExitConditionCount int    `json:"exitConditionCount"`
	Error              string `json:"error,omitempty"`
}

func intPtr(v int) *int { return &v }

// DefaultWorkflow returns the built-in implementation workflow used when a repo has no .ergasterion directory.
func DefaultWorkflow() ResolvedWorkflow {
	return ResolvedWorkflow{
		Custom: false,
		Prompt: "Follow the repository's conventions in AGENTS.md, CLAUDE.md, and CONTRIBUTING.md where they exist. Write or update tests first, then the code, until the project's checks pass locally.",
		Graph: WorkflowGraph{
			Title:              "Default implementation workflow",
			DefaultCycleBudget: 3,
			Nodes: []WorkflowNode{
				{
					ID:          "plan",
					Kind:        "task",
					Title:       "Understand issue scope and design the change",
					Description: "Inspect relevant code and conventions, confirm acceptance criteria, and plan minimal edits.",
				},
				{
					ID:          "implement",
					Kind:        "task",
					Title:       "Write tests and implement the change",
					Description: "Write or update tests first, then implement the change to satisfy them.",
				},
				{
					ID:          "verify",
					Kind:        "verification",
					Title:       "Run local checks and tests",
					Description: "Run the repository's formatting, static analysis, and test suite locally before review.",
				},
			},
			Edges: []WorkflowEdge{
				{From: "plan", To: "implement", Kind: "depends_on"},
				{From: "implement", To: "verify", Kind: "depends_on"},
				{From: "verify", To: "implement", Kind: "on_fail", MaxTraversals: intPtr(3)},
			},
		},
		ExitConditions: []ValidatorSpec{},
	}
}

// SummarizeWorkflow returns a lightweight read-only summary for repoPath without executing any commands.
func SummarizeWorkflow(repoPath string) *WorkflowSummary {
	wf, err := LoadWorkflow(repoPath)
	if err != nil {
		return &WorkflowSummary{Custom: true, Error: err.Error()}
	}
	return &WorkflowSummary{
		Custom:             wf.Custom,
		HasPrompt:          wf.Custom && len(wf.PromptSources) > 0,
		NodeCount:          len(wf.Graph.Nodes),
		ExitConditionCount: len(wf.ExitConditions),
	}
}

// LoadWorkflow loads and validates <repoPath>/.ergasterion if present, else returns DefaultWorkflow.
func LoadWorkflow(repoPath string) (ResolvedWorkflow, error) {
	def := DefaultWorkflow()
	if strings.TrimSpace(repoPath) == "" {
		return def, nil
	}
	wfDir := filepath.Join(repoPath, WorkflowDir)
	info, err := os.Stat(wfDir)
	if errors.Is(err, fs.ErrNotExist) {
		return def, nil
	}
	if err != nil {
		return ResolvedWorkflow{}, fmt.Errorf("read %s: %w", wfDir, err)
	}
	if !info.IsDir() {
		return ResolvedWorkflow{}, fmt.Errorf("%s is not a directory", wfDir)
	}

	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		return ResolvedWorkflow{}, fmt.Errorf("resolve repo path %s: %w", repoPath, err)
	}
	if eval, err := filepath.EvalSymlinks(absRepo); err == nil {
		absRepo = eval
	}
	wfDir = filepath.Join(absRepo, WorkflowDir)

	wf := def
	wf.Custom = true
	wf.SourceDir = wfDir
	wf.ExitConditions = []ValidatorSpec{}

	var cfg WorkflowConfig
	cfgPath := filepath.Join(wfDir, "workflow.json")
	if b, err := os.ReadFile(cfgPath); err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("invalid %s: %w", filepath.Join(WorkflowDir, "workflow.json"), err)
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return ResolvedWorkflow{}, fmt.Errorf("invalid %s: unexpected trailing content", filepath.Join(WorkflowDir, "workflow.json"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ResolvedWorkflow{}, fmt.Errorf("read %s: %w", cfgPath, err)
	}
	if cfg.Version != 0 && cfg.Version != 1 {
		return ResolvedWorkflow{}, fmt.Errorf("unsupported workflow version %d (supported: 1)", cfg.Version)
	}

	// Resolve prompt from prompt_file (or default prompt.md) and/or inline prompt.
	var promptParts []string
	if strings.TrimSpace(cfg.PromptFile) != "" {
		pf, err := resolveContainedPath(absRepo, wfDir, cfg.PromptFile)
		if err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("prompt_file %q: %w", cfg.PromptFile, err)
		}
		b, err := os.ReadFile(pf)
		if err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("read prompt_file %q: %w", cfg.PromptFile, err)
		}
		if txt := strings.TrimSpace(string(b)); txt != "" {
			promptParts = append(promptParts, txt)
			rel, _ := filepath.Rel(absRepo, pf)
			if rel == "" {
				rel = cfg.PromptFile
			}
			wf.PromptSources = append(wf.PromptSources, filepath.ToSlash(rel))
		}
	} else {
		defaultPromptFile := filepath.Join(wfDir, "prompt.md")
		if b, err := os.ReadFile(defaultPromptFile); err == nil {
			pf, perr := resolveContainedPath(absRepo, wfDir, "prompt.md")
			if perr != nil {
				return ResolvedWorkflow{}, fmt.Errorf("prompt.md: %w", perr)
			}
			_ = pf
			if txt := strings.TrimSpace(string(b)); txt != "" {
				promptParts = append(promptParts, txt)
				wf.PromptSources = append(wf.PromptSources, WorkflowDir+"/prompt.md")
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return ResolvedWorkflow{}, fmt.Errorf("read %s/prompt.md: %w", WorkflowDir, err)
		}
	}
	if txt := strings.TrimSpace(cfg.Prompt); txt != "" {
		promptParts = append(promptParts, txt)
		wf.PromptSources = append(wf.PromptSources, "workflow.json:prompt")
	}
	if len(promptParts) > 0 {
		wf.Prompt = strings.Join(promptParts, "\n\n")
	}

	// Graph validation (use default graph when omitted).
	if cfg.Graph != nil {
		g, err := normalizeAndValidateGraph(*cfg.Graph, absRepo, wfDir)
		if err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("invalid workflow graph: %w", err)
		}
		wf.Graph = g
	}

	// Normalize and validate configured exit conditions.
	seenCommands := map[string]bool{}
	for i, spec := range cfg.ExitConditions {
		ns, err := normalizeAndValidateValidator(spec, fmt.Sprintf("exit_condition_%d", i+1), absRepo, absRepo)
		if err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("exit_conditions[%d]: %w", i, err)
		}
		wf.ExitConditions = append(wf.ExitConditions, ns)
		if ns.Command != "" {
			if absCmd, err := resolveContainedPath(absRepo, absRepo, ns.Command); err == nil {
				seenCommands[absCmd] = true
			}
			seenCommands[filepath.Clean(ns.Command)] = true
		}
	}

	// Auto-discover executable scripts under .ergasterion/checks/.
	checksDir := filepath.Join(wfDir, "checks")
	entries, err := os.ReadDir(checksDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ResolvedWorkflow{}, fmt.Errorf("read %s/checks: %w", WorkflowDir, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		absCheck, err := resolveContainedPath(absRepo, checksDir, entry.Name())
		if err != nil {
			return ResolvedWorkflow{}, fmt.Errorf("checks/%s: %w", entry.Name(), err)
		}
		st, err := os.Stat(absCheck)
		if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
			continue
		}
		rel := "./" + filepath.ToSlash(filepath.Join(WorkflowDir, "checks", entry.Name()))
		if seenCommands[absCheck] || seenCommands[filepath.Clean(rel)] || seenCommands[filepath.ToSlash(filepath.Join(WorkflowDir, "checks", entry.Name()))] {
			continue
		}
		wf.ExitConditions = append(wf.ExitConditions, ValidatorSpec{
			Name:    "check:" + entry.Name(),
			Kind:    "command",
			Command: rel,
		})
	}

	return wf, nil
}

func resolveContainedPath(absRepo, baseDir, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("path must not be empty")
	}
	var candidate string
	if filepath.IsAbs(raw) {
		candidate = filepath.Clean(raw)
	} else {
		candidate = filepath.Clean(filepath.Join(baseDir, raw))
	}
	// Check lexical containment first (catches missing files too).
	if !isWithinDir(absRepo, candidate) {
		return "", fmt.Errorf("path %q escapes repository root", raw)
	}
	// Check resolved symlinks when the path exists (prevents symlink escapes).
	if eval, err := filepath.EvalSymlinks(candidate); err == nil {
		if !isWithinDir(absRepo, eval) {
			return "", fmt.Errorf("path %q resolves outside repository root", raw)
		}
		return eval, nil
	}
	return candidate, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func normalizeAndValidateValidator(spec ValidatorSpec, fallbackName, absRepo, baseDir string) (ValidatorSpec, error) {
	out := spec
	if strings.TrimSpace(out.Name) == "" {
		out.Name = fallbackName
	}
	if strings.TrimSpace(out.Kind) == "" {
		switch {
		case strings.TrimSpace(out.Command) != "":
			out.Kind = "shell"
		case strings.TrimSpace(out.Path) != "" && out.Contains != "":
			out.Kind = "file_contains"
		case strings.TrimSpace(out.Path) != "":
			out.Kind = "file_exists"
		}
	}
	if out.TimeoutSeconds < 0 || out.TimeoutSeconds > int(maxExitTimeout/time.Second) {
		return ValidatorSpec{}, fmt.Errorf("timeout_seconds must be between 0 and %d", int(maxExitTimeout/time.Second))
	}
	if strings.TrimSpace(out.WorkDir) != "" {
		if _, err := resolveContainedPath(absRepo, absRepo, out.WorkDir); err != nil {
			return ValidatorSpec{}, fmt.Errorf("work_dir: %w", err)
		}
	}
	switch out.Kind {
	case "shell", "command":
		if strings.TrimSpace(out.Command) == "" {
			return ValidatorSpec{}, fmt.Errorf("%s validator requires command", out.Kind)
		}
	case "file_exists":
		if _, err := resolveContainedPath(absRepo, baseDir, out.Path); err != nil {
			return ValidatorSpec{}, fmt.Errorf("path: %w", err)
		}
	case "file_contains":
		if _, err := resolveContainedPath(absRepo, baseDir, out.Path); err != nil {
			return ValidatorSpec{}, fmt.Errorf("path: %w", err)
		}
		if out.Contains == "" {
			return ValidatorSpec{}, errors.New("file_contains validator requires non-empty contains")
		}
	default:
		return ValidatorSpec{}, fmt.Errorf("unsupported validator kind %q (use shell, command, file_exists, or file_contains)", out.Kind)
	}
	return out, nil
}

func normalizeAndValidateGraph(g WorkflowGraph, absRepo, wfDir string) (WorkflowGraph, error) {
	if len(g.Nodes) == 0 {
		return WorkflowGraph{}, errors.New("graph must contain at least one node")
	}
	if g.DefaultCycleBudget < 0 {
		return WorkflowGraph{}, errors.New("default_cycle_budget must be non-negative")
	}
	out := g
	out.Nodes = make([]WorkflowNode, len(g.Nodes))
	nodeSet := make(map[string]bool, len(g.Nodes))
	for i, n := range g.Nodes {
		id := strings.TrimSpace(n.ID)
		if id == "" {
			return WorkflowGraph{}, fmt.Errorf("nodes[%d]: id is required", i)
		}
		if nodeSet[id] {
			return WorkflowGraph{}, fmt.Errorf("duplicate node id %q", id)
		}
		if strings.TrimSpace(n.Title) == "" {
			return WorkflowGraph{}, fmt.Errorf("node %q: title is required", id)
		}
		kind := strings.TrimSpace(n.Kind)
		if kind == "" {
			kind = "task"
		}
		if kind != "task" && kind != "verification" && kind != "gate" {
			return WorkflowGraph{}, fmt.Errorf("node %q: unsupported kind %q (use task, verification, or gate)", id, kind)
		}
		if n.MaxRetries != nil && *n.MaxRetries < 0 {
			return WorkflowGraph{}, fmt.Errorf("node %q: max_retries must be non-negative", id)
		}
		node := n
		node.ID = id
		node.Kind = kind
		if len(n.Validators) > 0 {
			node.Validators = make([]ValidatorSpec, len(n.Validators))
			for j, v := range n.Validators {
				nv, err := normalizeAndValidateValidator(v, fmt.Sprintf("%s_validator_%d", id, j+1), absRepo, absRepo)
				if err != nil {
					return WorkflowGraph{}, fmt.Errorf("node %q validators[%d]: %w", id, j, err)
				}
				node.Validators[j] = nv
			}
		}
		nodeSet[id] = true
		out.Nodes[i] = node
	}

	out.Edges = make([]WorkflowEdge, len(g.Edges))
	forwardAdj := make(map[string][]string, len(out.Nodes))
	for i, e := range g.Edges {
		from := strings.TrimSpace(e.From)
		to := strings.TrimSpace(e.To)
		if !nodeSet[from] {
			return WorkflowGraph{}, fmt.Errorf("edges[%d]: unknown from node %q", i, from)
		}
		if !nodeSet[to] {
			return WorkflowGraph{}, fmt.Errorf("edges[%d]: unknown to node %q", i, to)
		}
		kind := strings.TrimSpace(e.Kind)
		if kind == "" {
			kind = "depends_on"
		}
		if kind != "depends_on" && kind != "on_fail" {
			return WorkflowGraph{}, fmt.Errorf("edges[%d]: unsupported kind %q (use depends_on or on_fail)", i, kind)
		}
		if e.MaxTraversals != nil && *e.MaxTraversals <= 0 {
			return WorkflowGraph{}, fmt.Errorf("edges[%d]: max_traversals must be positive", i)
		}
		edge := e
		edge.From = from
		edge.To = to
		edge.Kind = kind
		out.Edges[i] = edge

		// A cycle is bounded only when broken by an on_fail edge with a positive budget.
		bounded := false
		if kind == "on_fail" {
			if e.MaxTraversals != nil && *e.MaxTraversals > 0 {
				bounded = true
			} else if e.MaxTraversals == nil && out.DefaultCycleBudget > 0 {
				bounded = true
			}
		}
		if !bounded {
			forwardAdj[from] = append(forwardAdj[from], to)
		}
	}
	if err := checkAcyclic(out.Nodes, forwardAdj); err != nil {
		return WorkflowGraph{}, err
	}
	_ = wfDir
	return out, nil
}

// checkAcyclic detects any cycle in the graph formed by non-bounded edges (3-color DFS).
func checkAcyclic(nodes []WorkflowNode, adj map[string][]string) error {
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	color := make(map[string]int, len(nodes))
	var visit func(id string) error
	visit = func(id string) error {
		color[id] = visiting
		for _, next := range adj[id] {
			switch color[next] {
			case visiting:
				return fmt.Errorf("unbounded cycle involving %q -> %q: break cycles with an on_fail edge that has a positive max_traversals or default_cycle_budget", id, next)
			case unvisited:
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		color[id] = done
		return nil
	}
	for _, n := range nodes {
		if color[n.ID] == unvisited {
			if err := visit(n.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// RunExitConditions runs every exit condition in wf against repoPath and reports whether all passed.
func RunExitConditions(ctx context.Context, repoPath string, wf ResolvedWorkflow) ([]ValidatorResult, bool) {
	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		return []ValidatorResult{{
			Name:     "repo_path",
			Kind:     "internal",
			Passed:   false,
			ExitCode: -1,
			Error:    err.Error(),
		}}, false
	}
	if eval, err := filepath.EvalSymlinks(absRepo); err == nil {
		absRepo = eval
	}
	results := make([]ValidatorResult, 0, len(wf.ExitConditions))
	allPassed := true
	for i, spec := range wf.ExitConditions {
		name := spec.Name
		if name == "" {
			name = fmt.Sprintf("exit_condition_%d", i+1)
		}
		res := executeExitCondition(ctx, absRepo, name, spec)
		if !res.Passed {
			allPassed = false
		}
		results = append(results, res)
	}
	return results, allPassed
}

func executeExitCondition(ctx context.Context, absRepo, name string, spec ValidatorSpec) ValidatorResult {
	start := time.Now()
	kind := spec.Kind
	if kind == "" {
		switch {
		case spec.Command != "":
			kind = "shell"
		case spec.Path != "" && spec.Contains != "":
			kind = "file_contains"
		case spec.Path != "":
			kind = "file_exists"
		}
	}
	res := ValidatorResult{Name: name, Kind: kind}
	timeout := defaultExitTimeout
	if spec.TimeoutSeconds > 0 {
		timeout = time.Duration(spec.TimeoutSeconds) * time.Second
		if timeout > maxExitTimeout {
			timeout = maxExitTimeout
		}
	}
	workDir := absRepo
	if strings.TrimSpace(spec.WorkDir) != "" {
		wd, err := resolveContainedPath(absRepo, absRepo, spec.WorkDir)
		if err != nil {
			res.ExitCode = -1
			res.Error = err.Error()
			res.DurationMS = time.Since(start).Milliseconds()
			return res
		}
		workDir = wd
	}

	switch kind {
	case "shell", "command":
		if strings.TrimSpace(spec.Command) == "" {
			res.ExitCode = -1
			res.Error = "validator command must not be empty"
			res.DurationMS = time.Since(start).Milliseconds()
			return res
		}
		vctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var cmd *exec.Cmd
		if len(spec.Args) > 0 || kind == "command" {
			exe := spec.Command
			if !filepath.IsAbs(exe) && strings.ContainsAny(exe, "/\\") {
				resolved, err := resolveContainedPath(absRepo, absRepo, exe)
				if err != nil {
					res.ExitCode = -1
					res.Error = err.Error()
					res.DurationMS = time.Since(start).Milliseconds()
					return res
				}
				exe = resolved
			}
			cmd = exec.CommandContext(vctx, exe, spec.Args...)
		} else if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(vctx, "cmd", "/C", spec.Command)
		} else {
			cmd = exec.CommandContext(vctx, "sh", "-c", spec.Command)
		}
		cmd.Dir = workDir
		stdout := &limitedBuffer{max: maxExitOutputBytes}
		stderr := &limitedBuffer{max: maxExitOutputBytes}
		cmd.Stdout = stdout
		cmd.Stderr = stderr

		err := cmd.Run()
		res.Stdout = stdout.String()
		res.Stderr = stderr.String()
		res.DurationMS = time.Since(start).Milliseconds()
		if err == nil {
			res.Passed = true
			return res
		}
		if errors.Is(vctx.Err(), context.DeadlineExceeded) {
			res.ExitCode = -1
			res.Error = fmt.Sprintf("exit condition timed out after %s", timeout)
			return res
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			res.Error = exitErr.Error()
			return res
		}
		res.ExitCode = -1
		res.Error = err.Error()
		return res

	case "file_exists":
		target, err := resolveContainedPath(absRepo, absRepo, spec.Path)
		if err != nil {
			res.ExitCode = 1
			res.Error = err.Error()
			res.DurationMS = time.Since(start).Milliseconds()
			return res
		}
		info, err := os.Stat(target)
		res.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			res.ExitCode = 1
			res.Error = err.Error()
			return res
		}
		if info.IsDir() {
			res.ExitCode = 1
			res.Error = fmt.Sprintf("%q is a directory, expected file", spec.Path)
			return res
		}
		res.Passed = true
		return res

	case "file_contains":
		target, err := resolveContainedPath(absRepo, absRepo, spec.Path)
		if err != nil {
			res.ExitCode = 1
			res.Error = err.Error()
			res.DurationMS = time.Since(start).Milliseconds()
			return res
		}
		data, err := os.ReadFile(target)
		res.DurationMS = time.Since(start).Milliseconds()
		if err != nil {
			res.ExitCode = 1
			res.Error = err.Error()
			return res
		}
		if !strings.Contains(string(data), spec.Contains) {
			res.ExitCode = 1
			res.Error = fmt.Sprintf("file %q does not contain expected substring", spec.Path)
			return res
		}
		res.Passed = true
		return res

	default:
		res.ExitCode = -1
		res.Error = fmt.Sprintf("unsupported validator kind %q", kind)
		res.DurationMS = time.Since(start).Milliseconds()
		return res
	}
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := l.max - l.buf.Len()
	if remaining <= 0 {
		return origLen, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
	}
	if _, err := l.buf.Write(p); err != nil {
		return 0, err
	}
	return origLen, nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

// OrganonGraphJSON emits an Organon graph_submit payload wrapping wf.Graph between pickup and pre-review/review nodes.
func OrganonGraphJSON(wf ResolvedWorkflow, repoName string, issueNum int, branch, base string) ([]byte, error) {
	if len(wf.Graph.Nodes) == 0 {
		wf = DefaultWorkflow()
	}
	reserved := map[string]bool{"pickup": true, "pre_review_gate": true, "review_and_merge": true}
	needsPrefix := false
	for _, n := range wf.Graph.Nodes {
		if reserved[n.ID] {
			needsPrefix = true
			break
		}
	}
	mapID := func(id string) string {
		if needsPrefix {
			return "impl_" + id
		}
		return id
	}

	cycleBudget := wf.Graph.DefaultCycleBudget
	if cycleBudget <= 0 {
		cycleBudget = 3
	}
	graphID := "ergasterion-workflow"
	title := wf.Graph.Title
	if title == "" {
		title = "Implementation workflow"
	}
	if repoName != "" && issueNum > 0 {
		graphID = fmt.Sprintf("%s-%d", Slug(strings.ReplaceAll(repoName, "/", "-")), issueNum)
		title = fmt.Sprintf("%s#%d: %s", repoName, issueNum, title)
	}

	pickupDesc := "Read the GitHub issue and comments and verify prerequisites before editing code."
	if base != "" {
		pickupDesc += fmt.Sprintf(" Base branch: %s.", base)
	}
	reviewDesc := "Push the branch, open the pull request, wait for checks to pass, and squash-merge."
	if branch != "" && base != "" {
		reviewDesc = fmt.Sprintf("Push %s, open a PR against %s, wait for checks to pass, and squash-merge.", branch, base)
	}

	nodes := make([]WorkflowNode, 0, len(wf.Graph.Nodes)+3)
	nodes = append(nodes, WorkflowNode{
		ID:          "pickup",
		Kind:        "task",
		Title:       "Read issue and verify prerequisites",
		Description: pickupDesc,
	})

	inDeg := map[string]int{}
	outDeg := map[string]int{}
	for _, n := range wf.Graph.Nodes {
		mapped := n
		mapped.ID = mapID(n.ID)
		if mapped.Kind == "" {
			mapped.Kind = "task"
		}
		nodes = append(nodes, mapped)
	}

	edges := make([]WorkflowEdge, 0, len(wf.Graph.Edges)+len(wf.Graph.Nodes)+2)
	for _, e := range wf.Graph.Edges {
		kind := e.Kind
		if kind == "" {
			kind = "depends_on"
		}
		me := WorkflowEdge{
			ID:            e.ID,
			From:          mapID(e.From),
			To:            mapID(e.To),
			Kind:          kind,
			Condition:     e.Condition,
			MaxTraversals: e.MaxTraversals,
		}
		edges = append(edges, me)
		if kind == "depends_on" {
			inDeg[me.To]++
			outDeg[me.From]++
		}
	}

	preReview := WorkflowNode{
		ID:          "pre_review_gate",
		Kind:        "verification",
		Title:       "Pre-review exit conditions",
		Description: "Verify all repository-defined exit conditions pass before pushing or opening a PR.",
		Validators:  wf.ExitConditions,
	}
	nodes = append(nodes, preReview)
	nodes = append(nodes, WorkflowNode{
		ID:          "review_and_merge",
		Kind:        "task",
		Title:       "Push, open PR, wait for checks, and merge",
		Description: reviewDesc,
	})

	var roots []string
	var leaves []string
	var reworkTarget string
	for _, n := range wf.Graph.Nodes {
		id := mapID(n.ID)
		if inDeg[id] == 0 {
			roots = append(roots, id)
			edges = append(edges, WorkflowEdge{From: "pickup", To: id, Kind: "depends_on"})
			if reworkTarget == "" && n.Kind != "verification" {
				reworkTarget = id
			}
		}
		if outDeg[id] == 0 {
			leaves = append(leaves, id)
			edges = append(edges, WorkflowEdge{From: id, To: "pre_review_gate", Kind: "depends_on"})
		}
	}
	if len(roots) == 0 && len(wf.Graph.Nodes) > 0 {
		first := mapID(wf.Graph.Nodes[0].ID)
		edges = append(edges, WorkflowEdge{From: "pickup", To: first, Kind: "depends_on"})
		reworkTarget = first
	}
	if len(leaves) == 0 && len(wf.Graph.Nodes) > 0 {
		last := mapID(wf.Graph.Nodes[len(wf.Graph.Nodes)-1].ID)
		edges = append(edges, WorkflowEdge{From: last, To: "pre_review_gate", Kind: "depends_on"})
	}
	if len(wf.ExitConditions) > 0 {
		if reworkTarget == "" {
			reworkTarget = mapID(wf.Graph.Nodes[0].ID)
		}
		edges = append(edges, WorkflowEdge{
			From:          "pre_review_gate",
			To:            reworkTarget,
			Kind:          "on_fail",
			MaxTraversals: intPtr(cycleBudget),
		})
	}
	edges = append(edges, WorkflowEdge{From: "pre_review_gate", To: "review_and_merge", Kind: "depends_on"})

	payload := struct {
		GraphID            string         `json:"graph_id"`
		Title              string         `json:"title"`
		LockedTopology     bool           `json:"locked_topology,omitempty"`
		DefaultCycleBudget int            `json:"default_cycle_budget,omitempty"`
		Nodes              []WorkflowNode `json:"nodes"`
		Edges              []WorkflowEdge `json:"edges"`
	}{
		GraphID:            graphID,
		Title:              title,
		LockedTopology:     wf.Graph.LockedTopology,
		DefaultCycleBudget: cycleBudget,
		Nodes:              nodes,
		Edges:              edges,
	}
	return json.MarshalIndent(payload, "", "  ")
}

// formatGraph renders the implementation graph concisely for inclusion in worker prompts.
func (wf ResolvedWorkflow) formatGraph() string {
	var b strings.Builder
	for _, n := range wf.Graph.Nodes {
		kind := n.Kind
		if kind == "" {
			kind = "task"
		}
		fmt.Fprintf(&b, "- `%s` (%s): %s", n.ID, kind, n.Title)
		if n.Description != "" {
			fmt.Fprintf(&b, " — %s", n.Description)
		}
		b.WriteByte('\n')
		for _, ac := range n.AcceptanceCriteria {
			fmt.Fprintf(&b, "  - acceptance: %s\n", ac)
		}
	}
	if len(wf.Graph.Edges) > 0 {
		b.WriteString("Transitions:\n")
		for _, e := range wf.Graph.Edges {
			if e.Kind == "on_fail" {
				budget := wf.Graph.DefaultCycleBudget
				if e.MaxTraversals != nil && *e.MaxTraversals > 0 {
					budget = *e.MaxTraversals
				}
				if budget > 0 {
					fmt.Fprintf(&b, "- `%s` -> `%s` (`on_fail`, max %d)\n", e.From, e.To, budget)
				} else {
					fmt.Fprintf(&b, "- `%s` -> `%s` (`on_fail`)\n", e.From, e.To)
				}
			} else {
				fmt.Fprintf(&b, "- `%s` -> `%s` (`depends_on`)\n", e.From, e.To)
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatExitConditions renders pre-review exit conditions for inclusion in worker prompts.
func (wf ResolvedWorkflow) formatExitConditions() string {
	var b strings.Builder
	for _, v := range wf.ExitConditions {
		switch v.Kind {
		case "shell", "command":
			cmd := v.Command
			if len(v.Args) > 0 {
				cmd += " " + strings.Join(v.Args, " ")
			}
			fmt.Fprintf(&b, "- `%s` (%s): `%s`\n", v.Name, v.Kind, cmd)
		case "file_exists":
			fmt.Fprintf(&b, "- `%s` (file_exists): `%s`\n", v.Name, v.Path)
		case "file_contains":
			fmt.Fprintf(&b, "- `%s` (file_contains): `%s` contains %q\n", v.Name, v.Path, v.Contains)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// InitWorkflow scaffolds starter .ergasterion/workflow.json and .ergasterion/prompt.md files.
func InitWorkflow(repoPath string) ([]string, error) {
	wfDir := filepath.Join(repoPath, WorkflowDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", wfDir, err)
	}
	var created []string
	def := DefaultWorkflow()
	cfgPath := filepath.Join(wfDir, "workflow.json")
	if _, err := os.Stat(cfgPath); errors.Is(err, fs.ErrNotExist) {
		starter := WorkflowConfig{
			Version:        1,
			PromptFile:     "prompt.md",
			Graph:          &def.Graph,
			ExitConditions: []ValidatorSpec{},
		}
		b, err := json.MarshalIndent(starter, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(cfgPath, append(b, '\n'), 0o644); err != nil {
			return nil, err
		}
		created = append(created, WorkflowDir+"/workflow.json")
	}
	promptPath := filepath.Join(wfDir, "prompt.md")
	if _, err := os.Stat(promptPath); errors.Is(err, fs.ErrNotExist) {
		content := def.Prompt + "\n"
		if err := os.WriteFile(promptPath, []byte(content), 0o644); err != nil {
			return nil, err
		}
		created = append(created, WorkflowDir+"/prompt.md")
	}
	if len(created) == 0 {
		return nil, fmt.Errorf("%s is already initialized (workflow.json and prompt.md exist)", wfDir)
	}
	return created, nil
}
