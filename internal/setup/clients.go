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
)

type object = map[string]any

func (c *Client) plan(dir, mcp, bin string, uninstall bool) error {
	switch c.Name {
	case "claude":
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
	case "codex":
		err := c.editJSON(filepath.Join(dir, "hooks.json"), uninstall, func(root object) error {
			return mergeHooks(root, "codex", bin, uninstall)
		})
		if err != nil {
			return err
		}
		return c.edit(filepath.Join(dir, "config.toml"), 0600, uninstall, func(src []byte) ([]byte, error) {
			return editTOML(src, bin, uninstall), nil
		})
	default:
		return c.plugin(dir, bin, uninstall)
	}
}

func (c *Client) plugin(dir, bin string, uninstall bool) error {
	plugin := filepath.Join(dir, "plugins", name)
	if uninstall {
		if _, err := os.Lstat(plugin); err == nil {
			c.Changed = true
			c.Files = append(c.Files, File{Path: plugin, Action: "remove"})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, file := range []string{"mcp_config.json", "hooks.json"} {
			err := c.editJSON(filepath.Join(dir, file), true, func(root object) error {
				if file == "mcp_config.json" {
					removeKey(root, "mcpServers", name)
					delete(root, name)
				} else {
					delete(root, name+"-hooks")
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	} else {
		manifest := object{
			"$schema": "https://antigravity.google/schemas/v1/plugin.json",
			"name":    name, "displayName": name, "version": "0.1.0",
			"description": "Universal cross-shell continuity and subject structure layer (h8s hook + h8s mcp).",
		}
		server := object{"command": bin, "args": []string{"mcp"}}
		hook := object{"type": "command", "command": shellQuote(bin) + " hook antigravity || echo {}", "timeout": 10}
		for _, file := range []struct {
			path  string
			mode  os.FileMode
			value object
		}{
			{"plugin.json", 0644, manifest},
			{"mcp_config.json", 0600, object{"mcpServers": object{name: server}}},
			{"hooks.json", 0644, object{name + "-hooks": object{"SessionStart": []object{hook}}}},
		} {
			err := c.edit(filepath.Join(plugin, file.path), file.mode, false, func([]byte) ([]byte, error) { return encode(file.value) })
			if err != nil {
				return err
			}
		}
	}
	return c.editJSON(filepath.Join(dir, "config.json"), uninstall, func(root object) error {
		return setEntry(root, "plugins", object{"enabled": true}, uninstall)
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
		if !uninstall && event != "SessionStart" && event != "SubagentStart" {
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
	for _, event := range []string{"SessionStart", "SubagentStart"} {
		matcher := "startup|resume|clear|compact|fork"
		cmd := shellQuote(bin) + " hook " + host
		message := "Loading hebi8-spine context..."
		if event == "SubagentStart" {
			matcher = ".*"
			cmd += " --subagent"
			message = "Loading hebi8-spine worker context..."
		}
		handler := object{"type": "command", "command": cmd, "timeout": 5}
		if host == "codex" {
			handler["statusMessage"] = message
		}
		groups, _ := hooks[event].([]any)
		hooks[event] = append(groups, object{"matcher": matcher, "hooks": []object{handler}})
	}
	return nil
}
