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
	MaxConcurrent       int     `json:"maxConcurrent"`
	UsageCeilingPercent float64 `json:"usageCeilingPercent"`
	TickInterval        string  `json:"tickInterval"`
	Addr                string  `json:"addr"`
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
