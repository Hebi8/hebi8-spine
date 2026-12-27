package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
)

type object = map[string]any

func (c *Client) plan(dir, mcp string, opts Options) error {
	if c.Name == "antigravity" {
		return c.plugin(dir, opts)
	}
	uninstall := opts.Action == Disable || opts.Action == Remove
	var bin string
	if !uninstall || opts.Bin != "" {
		var err error
		bin, err = resolveBin(opts.Bin)
		if err != nil {
			return err
		}
	}
	if c.Name == "claude" {
		err := c.editJSON(filepath.Join(dir, "settings.json"), uninstall, func(root object) error {
			if uninstall {
				removeKey(root, "mcpServers", name)
			}
			return mergeHooks(root, "claude", bin, uninstall)
		})
		if err != nil {
			return err
		}
		return c.editJSON(mcp, uninstall, func(root object) error {
			return setEntry(root, "mcpServers", object{"type": "stdio", "command": bin, "args": []string{"mcp"}}, uninstall)
		})
	}
	err := c.editJSON(filepath.Join(dir, "hooks.json"), uninstall, func(root object) error {
		return mergeHooks(root, "codex", bin, uninstall)
	})
	if err != nil {
		return err
	}
	return c.edit(filepath.Join(dir, "config.toml"), 0600, uninstall, func(src []byte) ([]byte, error) {
		return editTOML(src, bin, uninstall), nil
	})
}

func (c *Client) plugin(dir string, opts Options) error {
	plugin := filepath.Join(dir, "plugins", name)
	if opts.Action == Enable && opts.Bin == "" {
		if _, err := os.Lstat(filepath.Join(plugin, "plugin.json")); err == nil {
			return c.setPluginEnabled(dir, true, true)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if opts.Action == Install || opts.Action == Enable {
		bin, err := resolveBin(opts.Bin)
		if err != nil {
			return err
		}
		return c.installPlugin(dir, plugin, bin, opts.Version)
	}

	_, err := os.Lstat(plugin)
	installed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if installed && opts.Action == Remove {
		c.Changed = true
		c.Files = append(c.Files, File{Path: plugin, Action: "remove"})
	}
	for _, file := range []string{"mcp_config.json", "hooks.json"} {
		err := c.editJSON(filepath.Join(dir, file), true, func(root object) error {
			if file == "mcp_config.json" {
				removeKey(root, "mcpServers", name)
			}
			delete(root, name)
			delete(root, name+"-hooks")
			return nil
		})
		if err != nil {
			return err
		}
	}
	if opts.Action == Disable {
		return c.setPluginEnabled(dir, false, installed)
	}
	return c.editJSON(filepath.Join(dir, "config.json"), true, func(root object) error {
		removeKey(root, "plugins", name)
		return nil
	})
}

func (c *Client) installPlugin(dir, plugin, bin, version string) error {
	manifest := object{
		"$schema": "https://antigravity.google/schemas/v1/plugin.json",
		"name":    name, "displayName": name, "version": buildinfo.IntegrationVersion(version),
		"description": "Universal cross-shell continuity and subject structure layer (h8s hook + h8s mcp).",
	}
	server := object{"command": bin, "args": []string{"mcp"}}
	hookCmd := shellQuote(bin) + " hook antigravity || echo {}"
	sessionHook := object{"type": "command", "command": hookCmd, "timeout": 10}
	preInvHook := object{"type": "command", "command": hookCmd, "timeout": 10}
	for _, file := range []struct {
		path  string
		mode  os.FileMode
		value object
	}{
		{"plugin.json", 0644, manifest},
		{"mcp_config.json", 0600, object{"mcpServers": object{name: server}}},
		{"hooks.json", 0644, object{name + "-hooks": object{
			"SessionStart":  []object{sessionHook},
			"PreInvocation": []object{preInvHook},
		}}},
	} {
		err := c.edit(filepath.Join(plugin, file.path), file.mode, false, func([]byte) ([]byte, error) { return encode(file.value) })
		if err != nil {
			return err
		}
	}
	return c.setPluginEnabled(dir, true, true)
}

func (c *Client) setPluginEnabled(dir string, enabled, installed bool) error {
	return c.editJSON(filepath.Join(dir, "config.json"), !installed, func(root object) error {
		plugins, _ := root["plugins"].(object)
		if _, exists := plugins[name]; !installed && !exists {
			return nil
		}
		entry, _ := plugins[name].(object)
		if entry == nil {
			entry = object{}
		}
		entry["enabled"] = enabled
		return setEntry(root, "plugins", entry, false)
	})
}

func encode(root object) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	err := enc.Encode(root)
	return buf.Bytes(), err
}

func (c *Client) editJSON(path string, uninstall bool, merge func(object) error) error {
	return c.edit(path, 0600, uninstall, func(src []byte) ([]byte, error) {
		raw := bytes.TrimSpace(bytes.TrimPrefix(src, []byte("\xef\xbb\xbf")))
		root := object{}
		if len(raw) > 0 {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&root); err != nil {
				return nil, err
			}
			if root == nil || !json.Valid(raw) {
				return nil, fmt.Errorf("expected a JSON object")
			}
		}
		before, err := encode(root)
		if err != nil {
			return nil, err
		}
		if err := merge(root); err != nil {
			return nil, err
		}
		after, err := encode(root)
		if bytes.Equal(before, after) {
			return src, nil
		}
		return after, err
	})
}

func removeKey(root object, section, key string) {
	m, _ := root[section].(object)
	delete(m, key)
}

func section(root object, key string) (object, error) {
	if root[key] == nil {
		root[key] = object{}
	}
	m, ok := root[key].(object)
	if !ok {
		return nil, fmt.Errorf("expected an object for %s", key)
	}
	return m, nil
}

func setEntry(root object, key string, value object, uninstall bool) error {
	if uninstall {
		removeKey(root, key, name)
		return nil
	}
	m, err := section(root, key)
	if err != nil {
		return err
	}
	m[name] = value
	return nil
}

func shellQuote(path string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "\\$", "\x60", "\\\x60").Replace(path) + `"`
}

// Match the executable and both arguments, never an unrelated path suffix.
var invocation = regexp.MustCompile(`(?:^|[;&|])\s*(?:exec\s+)?(?:"(?:[^"]*[/\\])?h8s(?:\.exe)?"|'(?:[^']*[/\\])?h8s(?:\.exe)?'|(?:[^\s"']*[/\\])?h8s(?:\.exe)?)\s+hook\s+(claude|codex)(?:\s|$)`)

func managed(command, host, bin string) bool {
	if m := invocation.FindStringSubmatch(command); m != nil && m[1] == host {
		return true
	}
	if bin == "" {
		return false
	}
	// --bin can name a custom executable.
	prefix := shellQuote(bin) + " hook " + host
	return command == prefix || command == prefix+" --subagent"
}

func mergeHooks(root object, host, bin string, uninstall bool) error {
	if uninstall && root["hooks"] == nil {
		return nil
	}
	hooks, err := section(root, "hooks")
	if err != nil {
		return err
	}
	for event, value := range hooks {
		if !uninstall && event != "SessionStart" && event != "SubagentStart" && event != "UserPromptSubmit" {
			continue
		}
		groups, ok := value.([]any)
		if !ok {
			if !uninstall {
				return fmt.Errorf("expected an array for hooks.%s", event)
			}
			continue
		}
		kept := groups[:0]
		for _, group := range groups {
			g, _ := group.(object)
			items, _ := g["hooks"].([]any)
			handlers := items[:0]
			for _, item := range items {
				handler, _ := item.(object)
				command, _ := handler["command"].(string)
				if !managed(command, host, bin) {
					handlers = append(handlers, item)
				}
			}
			if len(handlers) != len(items) {
				if len(handlers) == 0 {
					continue
				}
				g["hooks"] = handlers
			}
			kept = append(kept, group)
		}
		if len(kept) == 0 && len(groups) > 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	if uninstall {
		return nil
	}
	for _, event := range []string{"SessionStart", "SubagentStart", "UserPromptSubmit"} {
		matcher := "startup|resume|clear|compact|fork"
		cmd := shellQuote(bin) + " hook " + host
		message := "Loading hebi8-spine context..."
		switch event {
		case "SubagentStart":
			matcher = ".*"
			cmd += " --subagent"
			message = "Loading hebi8-spine worker context..."
		case "UserPromptSubmit":
			matcher = ".*"
			message = "Checking hebi8-spine context..."
		}
		handler := object{"type": "command", "command": cmd, "timeout": 5}
		if host == "codex" {
			handler["statusMessage"] = message
			if event == "SessionStart" || event == "SubagentStart" {
				handler["additionalContextLimit"] = 8000
			}
		}
		groups, _ := hooks[event].([]any)
		hooks[event] = append(groups, object{"matcher": matcher, "hooks": []object{handler}})
	}
	return nil
}
