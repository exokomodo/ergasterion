package factory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadWorkflowDefault(t *testing.T) {
	dir := t.TempDir()
	wf, err := LoadWorkflow(dir)
	if err != nil {
		t.Fatal(err)
	}
	if wf.Custom || len(wf.Graph.Nodes) != 3 || len(wf.ExitConditions) != 0 {
		t.Fatalf("unexpected default workflow: %+v", wf)
	}
	if !strings.Contains(wf.Prompt, "AGENTS.md") {
		t.Fatalf("default prompt missing conventions hint: %q", wf.Prompt)
	}
	s := SummarizeWorkflow(dir)
	if s.Custom || s.Error != "" || s.NodeCount != 3 || s.ExitConditionCount != 0 {
		t.Fatalf("unexpected summary: %+v", s)
	}
}

func TestLoadWorkflowCustomPromptGraphAndChecks(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, WorkflowDir)
	checksDir := filepath.Join(wfDir, "checks")
	if err := os.MkdirAll(checksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "prompt.md"), []byte("Use table-driven tests."), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := `{
  "version": 1,
  "prompt": "Keep functions short.",
  "graph": {
    "title": "Custom impl",
    "locked_topology": true,
    "nodes": [
      {"id": "design", "kind": "task", "title": "Design change"},
      {"id": "code", "kind": "task", "title": "Write code"},
      {"id": "check", "kind": "verification", "title": "Verify change", "validators": [{"name": "ok", "kind": "shell", "command": "true"}]}
    ],
    "edges": [
      {"from": "design", "to": "code", "kind": "depends_on"},
      {"from": "code", "to": "check", "kind": "depends_on"},
      {"from": "check", "to": "code", "kind": "on_fail", "max_traversals": 2}
    ]
  },
  "exit_conditions": [
    {"name": "marker", "kind": "file_exists", "path": "go.mod"}
  ]
}`
	if err := os.WriteFile(filepath.Join(wfDir, "workflow.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Executable script is auto-discovered; non-executable file is ignored.
	checkPath := filepath.Join(checksDir, "01-pass.sh")
	if err := os.WriteFile(checkPath, []byte("#!/bin/sh\necho check-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "notes.txt"), []byte("ignore me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wf, err := LoadWorkflow(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !wf.Custom {
		t.Fatal("expected custom workflow")
	}
	if !strings.Contains(wf.Prompt, "Use table-driven tests.") || !strings.Contains(wf.Prompt, "Keep functions short.") {
		t.Fatalf("combined prompt wrong: %q", wf.Prompt)
	}
	if len(wf.ExitConditions) != 2 || wf.ExitConditions[1].Name != "check:01-pass.sh" {
		t.Fatalf("expected marker + auto-discovered check, got %+v", wf.ExitConditions)
	}
	if !wf.Graph.LockedTopology {
		t.Fatal("expected locked_topology to be preserved")
	}
	s := SummarizeWorkflow(dir)
	if !s.Custom || !s.HasPrompt || s.NodeCount != 3 || s.ExitConditionCount != 2 || s.Error != "" {
		t.Fatalf("unexpected summary: %+v", s)
	}

	results, passed := RunExitConditions(context.Background(), dir, wf)
	if !passed || len(results) != 2 || !results[0].Passed || !results[1].Passed || !strings.Contains(results[1].Stdout, "check-ok") {
		t.Fatalf("expected all exit conditions to pass, got passed=%v results=%+v", passed, results)
	}
}

func TestLoadWorkflowValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name:  "invalid json",
			files: map[string]string{"workflow.json": `{not json`},
			want:  "invalid .ergasterion/workflow.json",
		},
		{
			name:  "unknown field",
			files: map[string]string{"workflow.json": `{"bogus":true}`},
			want:  "unknown field",
		},
		{
			name:  "unsupported version",
			files: map[string]string{"workflow.json": `{"version":9}`},
			want:  "version 9",
		},
		{
			name:  "prompt_file escape",
			files: map[string]string{"workflow.json": `{"prompt_file":"../../etc/passwd"}`},
			want:  "escapes repository root",
		},
		{
			name:  "validator path escape",
			files: map[string]string{"workflow.json": `{"exit_conditions":[{"name":"bad","kind":"file_exists","path":"../secret"}]}`},
			want:  "escapes repository root",
		},
		{
			name: "duplicate node id",
			files: map[string]string{"workflow.json": `{
				"graph":{"nodes":[{"id":"a","title":"A"},{"id":"a","title":"B"}],"edges":[]}
			}`},
			want: "duplicate node id",
		},
		{
			name: "dangling edge",
			files: map[string]string{"workflow.json": `{
				"graph":{"nodes":[{"id":"a","title":"A"}],"edges":[{"from":"a","to":"missing","kind":"depends_on"}]}
			}`},
			want: "unknown to node",
		},
		{
			name: "unbounded depends_on cycle",
			files: map[string]string{"workflow.json": `{
				"graph":{"nodes":[{"id":"a","title":"A"},{"id":"b","title":"B"}],"edges":[{"from":"a","to":"b","kind":"depends_on"},{"from":"b","to":"a","kind":"depends_on"}]}
			}`},
			want: "unbounded cycle",
		},
		{
			name: "unbounded on_fail without budget",
			files: map[string]string{"workflow.json": `{
				"graph":{"nodes":[{"id":"a","title":"A"},{"id":"b","title":"B"}],"edges":[{"from":"a","to":"b","kind":"depends_on"},{"from":"b","to":"a","kind":"on_fail"}]}
			}`},
			want: "unbounded cycle",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			wfDir := filepath.Join(dir, WorkflowDir)
			if err := os.MkdirAll(wfDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for rel, body := range tc.files {
				if err := os.WriteFile(filepath.Join(wfDir, rel), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err := LoadWorkflow(dir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadWorkflow error = %v, want substring %q", err, tc.want)
			}
			if s := SummarizeWorkflow(dir); s.Error == "" {
				t.Fatalf("expected summary error for %s", tc.name)
			}
		})
	}
}

func TestRunExitConditionsTypesAndFailures(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wf := ResolvedWorkflow{
		Custom: true,
		ExitConditions: []ValidatorSpec{
			{Name: "exists", Kind: "file_exists", Path: "README.md"},
			{Name: "contains-ok", Kind: "file_contains", Path: "README.md", Contains: "world"},
			{Name: "contains-fail", Kind: "file_contains", Path: "README.md", Contains: "missing"},
			{Name: "cmd-fail", Kind: "shell", Command: "echo boom >&2; exit 2"},
			{Name: "timeout", Kind: "shell", Command: "sleep 5", TimeoutSeconds: 1},
		},
	}
	results, passed := RunExitConditions(context.Background(), dir, wf)
	if passed {
		t.Fatalf("expected overall failure: %+v", results)
	}
	if !results[0].Passed || !results[1].Passed {
		t.Fatalf("first two checks should pass: %+v", results[:2])
	}
	if results[2].Passed || !strings.Contains(results[2].Error, "does not contain") {
		t.Fatalf("contains-fail unexpected: %+v", results[2])
	}
	if results[3].Passed || results[3].ExitCode != 2 || !strings.Contains(results[3].Stderr, "boom") {
		t.Fatalf("cmd-fail unexpected: %+v", results[3])
	}
	if results[4].Passed || !strings.Contains(results[4].Error, "timed out") {
		t.Fatalf("timeout unexpected: %+v", results[4])
	}
}

func TestOrganonGraphJSONWiring(t *testing.T) {
	wf := DefaultWorkflow()
	wf.ExitConditions = []ValidatorSpec{{Name: "vet", Kind: "shell", Command: "go vet ./..."}}
	b, err := OrganonGraphJSON(wf, "o/r", 42, "42_fix", "main")
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		GraphID string         `json:"graph_id"`
		Nodes   []WorkflowNode `json:"nodes"`
		Edges   []WorkflowEdge `json:"edges"`
	}
	if err := json.Unmarshal(b, &payload); err != nil {
		t.Fatal(err)
	}
	hasEdge := func(from, to, kind string) bool {
		for _, e := range payload.Edges {
			if e.From == from && e.To == to && e.Kind == kind {
				return true
			}
		}
		return false
	}
	if payload.GraphID != "o-r-42" {
		t.Fatalf("graph_id = %q", payload.GraphID)
	}
	if !hasEdge("pickup", "plan", "depends_on") ||
		!hasEdge("verify", "pre_review_gate", "depends_on") ||
		!hasEdge("pre_review_gate", "plan", "on_fail") ||
		!hasEdge("pre_review_gate", "review_and_merge", "depends_on") {
		t.Fatalf("unexpected edges: %+v", payload.Edges)
	}
}

func TestWorkerPromptIncludesWorkflowAndRejectsBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, WorkflowDir)
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "prompt.md"), []byte("Custom workflow rule."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "workflow.json"), []byte(`{
		"exit_conditions": [{"name": "unit", "kind": "shell", "command": "go test ./..."}]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Repo{Path: dir, Name: "o/r", DefaultBranch: "main", Label: "ready"}
	p, err := WorkerPrompt(r, issue(7), "7_fix")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Custom workflow rule.", "ergasterion verify", "`unit` (shell): `go test ./...`", "Closes #7"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q:\n%s", want, p)
		}
	}

	// Broken workflow JSON must fail prompt rendering so dispatch rolls back in-progress.
	if err := os.WriteFile(filepath.Join(wfDir, "workflow.json"), []byte(`{broken`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WorkerPrompt(r, issue(7), "7_fix"); err == nil {
		t.Fatal("expected error for broken workflow.json")
	}

	// Doctor flags broken workflow config too.
	f, _, _ := harness(t, nil, nil, nil)
	f.Config.Repos[0].Path = dir
	found := false
	for _, c := range f.Doctor(context.Background(), nil, nil) {
		if c.Name == "o/r: workflow" {
			found = true
			if c.Err == nil {
				t.Fatal("doctor should fail on broken workflow.json")
			}
		}
	}
	if !found {
		t.Fatal("doctor missing workflow check")
	}
}

func TestInitWorkflow(t *testing.T) {
	dir := t.TempDir()
	created, err := InitWorkflow(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 2 {
		t.Fatalf("expected 2 created files, got %v", created)
	}
	wf, err := LoadWorkflow(dir)
	if err != nil || !wf.Custom {
		t.Fatalf("initialized workflow should load cleanly: custom=%v err=%v", wf.Custom, err)
	}
	if _, err := InitWorkflow(dir); err == nil {
		t.Fatal("second init should report already initialized")
	}
}
