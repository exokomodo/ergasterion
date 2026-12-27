// Package factory dispatches labeled GitHub issues to T3 Code threads and reports on them.
package factory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Repo is one active repository the factory watches.
type Repo struct {
	Path          string `json:"path"`
	Name          string `json:"name"` // owner/name
	DefaultBranch string `json:"defaultBranch"`
	Label         string `json:"label"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
}

// Config is the persisted factory configuration.
type Config struct {
	Repos               []Repo  `json:"repos"`
	MaxConcurrent       int     `json:"maxConcurrent"`       // limit on working threads
	MaxActive           int     `json:"maxActive,omitempty"` // limit on working plus waiting threads; 0 means 2 * MaxConcurrent
	UsageCeilingPercent float64 `json:"usageCeilingPercent"`
	TickInterval        string  `json:"tickInterval"`
	Addr                string  `json:"addr"`
	GHUser              string  `json:"ghUser,omitempty"`
	DefaultProvider     string  `json:"defaultProvider,omitempty"`
	DefaultModel        string  `json:"defaultModel,omitempty"`
	KeepWorktrees       bool    `json:"keepWorktrees,omitempty"` // turns off removing finished worktrees
}

// RepoModel returns the provider and model for r, falling back to the factory defaults.
func (c *Config) RepoModel(r Repo) (provider, model string) {
	if r.Provider != "" {
		return r.Provider, r.Model
	}
	if c == nil {
		return "", ""
	}
	return c.DefaultProvider, c.DefaultModel
}

// Capacity is the two-limit dispatch decision. Working threads (preparing, queued, starting,
// running) count against MaxConcurrent; working plus waiting threads count against MaxActive.
// Binding names the limit that leaves fewer free slots: "working" or "total".
type Capacity struct {
	Working       int    `json:"working"`
	Waiting       int    `json:"waiting"`
	MaxConcurrent int    `json:"maxConcurrent"`
	MaxActive     int    `json:"maxActive"` // effective: defaulted and clamped
	FreeSlots     int    `json:"freeSlots"`
	Binding       string `json:"binding"`
}

// capacity is used by both the tick and the dashboard so they cannot disagree. A maxActive of
// zero or less means 2 * maxConcurrent; one below maxConcurrent is raised to it.
func capacity(working, waiting, maxConcurrent, maxActive int) Capacity {
	if maxActive <= 0 {
		maxActive = 2 * maxConcurrent
	}
	maxActive = max(maxActive, maxConcurrent)
	c := Capacity{working, waiting, maxConcurrent, maxActive, maxConcurrent - working, "working"}
	if total := maxActive - working - waiting; total < c.FreeSlots {
		c.FreeSlots, c.Binding = total, "total"
	}
	c.FreeSlots = max(c.FreeSlots, 0)
	return c
}

// Capacity applies the configured limits to the given thread counts.
func (c *Config) Capacity(working, waiting int) Capacity {
	return capacity(working, waiting, c.MaxConcurrent, c.MaxActive)
}

// ConfigPath returns $ERGASTERION_CONFIG or <user config dir>/ergasterion/config.json.
func ConfigPath() (string, error) {
	if p := os.Getenv("ERGASTERION_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot find a config directory (%v): set ERGASTERION_CONFIG to a file path", err)
	}
	return filepath.Join(dir, "ergasterion", "config.json"), nil
}

func (c *Config) applyDefaults() {
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 3
	}
	if c.UsageCeilingPercent <= 0 {
		c.UsageCeilingPercent = 90
	}
	if c.TickInterval == "" {
		c.TickInterval = "5m"
	}
	if c.Addr == "" {
		c.Addr = "127.0.0.1:7373"
	}
	for i := range c.Repos {
		if c.Repos[i].Label == "" {
			c.Repos[i].Label = "ready"
		}
	}
}

// LoadConfig reads the config at path; a missing file yields defaults.
func LoadConfig(path string) (*Config, error) {
	c := &Config{}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err == nil {
		if err := json.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("config %s is not valid JSON (%v): fix or delete the file", path, err)
		}
	}
	c.applyDefaults()
	return c, nil
}

// Save writes the config to path, creating its directory.
func (c *Config) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// Upsert adds r or replaces the repo with the same path.
func (c *Config) Upsert(r Repo) {
	for i := range c.Repos {
		if c.Repos[i].Path == r.Path {
			c.Repos[i] = r
			return
		}
	}
	c.Repos = append(c.Repos, r)
}

// Remove drops the repo matching key (a path or owner/name) and reports whether one matched.
func (c *Config) Remove(key string) bool {
	abs, _ := filepath.Abs(key)
	for i, r := range c.Repos {
		if r.Name == key || r.Path == key || r.Path == abs {
			c.Repos = append(c.Repos[:i], c.Repos[i+1:]...)
			return true
		}
	}
	return false
}
