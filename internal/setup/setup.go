// Package setup plans and applies client configuration edits.
package setup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const name = "hebi8-spine"

type Action int

const (
	Install Action = iota
	Enable
	Disable
	Remove
)

type Options struct {
	Target, Bin, Version string
	Action               Action
	DryRun               bool
}

type Result struct {
	Changed bool     `json:"changed"`
	DryRun  bool     `json:"dry_run"`
	Clients []Client `json:"clients"`
}

type Client struct {
	Name    string `json:"name"`
	Skipped bool   `json:"skipped"`
	Changed bool   `json:"changed"`
	Files   []File `json:"files,omitempty"`
}

type File struct {
	Path          string `json:"path"`
	Action        string `json:"action"`
	mode          os.FileMode
	before, after []byte
}

func resolveBin(bin string) (string, error) {
	if bin != "" {
		if filepath.Base(bin) == bin {
			path, err := exec.LookPath(bin)
			if err != nil {
				return "", err
			}
			bin = path
		}
		return filepath.Abs(bin)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return stableEntry(exe, os.Args[0]), nil
}

// Keep a stable entry point even when it links to a versioned directory.
func stableEntry(exe, argv0 string) string {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	for _, candidate := range []string{argv0, "h8s"} {
		path, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved == real {
			return abs
		}
	}
	return exe
}

func configDir(env, fallback string) string {
	if s := os.Getenv(env); s != "" {
		return s
	}
	return fallback
}

func Run(opts Options) (Result, error) {
	res, err := planClients(opts)
	if err == nil && !opts.DryRun {
		err = res.applyClients()
	}
	return res, err
}

func planClients(opts Options) (Result, error) {
	res := Result{DryRun: opts.DryRun}
	home, err := os.UserHomeDir()
	if err != nil {
		return res, err
	}
	claude := configDir("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	mcp := filepath.Join(home, ".claude.json")
	if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
		mcp = filepath.Join(claude, ".claude.json")
	}
	dirs := map[string]string{
		"claude":      claude,
		"codex":       configDir("CODEX_HOME", filepath.Join(home, ".codex")),
		"antigravity": configDir("GEMINI_CONFIG_DIR", filepath.Join(home, ".gemini", "config")),
	}
	auto := opts.Target == "" || opts.Target == "all"
	if !auto && dirs[opts.Target] == "" {
		return res, fmt.Errorf("unknown setup target %q", opts.Target)
	}
	for _, target := range []string{"claude", "codex", "antigravity"} {
		if !auto && target != opts.Target {
			continue
		}
		c := Client{Name: target}
		dir := dirs[target]
		if auto {
			info, err := os.Stat(dir)
			c.Skipped = err != nil || !info.IsDir()
			if c.Skipped && target == "claude" && os.Getenv("CLAUDE_CONFIG_DIR") == "" {
				_, err := os.Stat(mcp)
				c.Skipped = err != nil
			}
		}
		if !c.Skipped {
			if err := c.plan(dir, mcp, opts); err != nil {
				return res, fmt.Errorf("%s: %w", target, err)
			}
		}
		res.Changed = res.Changed || c.Changed
		res.Clients = append(res.Clients, c)
	}
	return res, nil
}

func (res Result) applyClients() error {
	for _, c := range res.Clients {
		for _, file := range c.Files {
			if err := file.apply(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Client) edit(path string, mode os.FileMode, uninstall bool, transform func([]byte) ([]byte, error)) error {
	before, err := os.ReadFile(path)
	exists := err == nil
	if !exists {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if uninstall {
			return nil
		}
	}
	after, err := transform(before)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if bytes.Equal(before, after) {
		return nil
	}
	f := File{Path: path, Action: "create", mode: mode, before: before, after: after}
	if exists {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		f.mode = info.Mode().Perm()
		f.Action = "update"
	}
	c.Files = append(c.Files, f)
	c.Changed = true
	return nil
}

func (f File) apply() error {
	if f.Action == "remove" {
		return os.RemoveAll(f.Path)
	}
	dir := filepath.Dir(f.Path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if f.Action == "update" {
		backup := f.Path + ".bak"
		file, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.mode)
		if err == nil {
			_, err = file.Write(f.before)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				os.Remove(backup)
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".h8s-setup-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(f.after)
	if err == nil {
		err = tmp.Chmod(f.mode)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.Path)
}
