package setup

import (
	"encoding/json"
	"regexp"
	"strings"
)

const (
	tomlKey    = `(?:[A-Za-z0-9_-]+|"(?:[^"\\]|\\.)*"|'[^']*')`
	tablePath  = `\s*` + tomlKey + `(?:\s*\.\s*` + tomlKey + `)*\s*`
	serverPath = `\s*mcp_servers\s*\.\s*(?:hebi8-spine|"hebi8-spine"|'hebi8-spine')\s*`
)

var (
	tableHeader    = regexp.MustCompile(`^(?:\[` + tablePath + `\]|\[\[` + tablePath + `\]\])$`)
	featureHeader  = regexp.MustCompile(`^\[\s*features\s*\]$`)
	serverHeader   = regexp.MustCompile(`^\[` + serverPath + `\]$`)
	serverSubtable = regexp.MustCompile(`^\[{1,2}` + serverPath + `\.`)
)

type tomlLine struct {
	raw, code, comment   string
	header, continuation bool
}

// Identify comments and table boundaries outside quoted strings. Keep the
// original bytes, including line endings, for every unrelated line.
func tomlLines(src string) []tomlLine {
	var lines []tomlLine
	var multi string
	bracketDepth := 0
	for raw := range strings.SplitAfterSeq(src, "\n") {
		if raw == "" {
			continue
		}
		line := tomlLine{raw: raw, continuation: multi != "" || bracketDepth != 0}
		end := len(raw)
		var quote byte
		for i := 0; i < len(raw); i++ {
			ch := raw[i]
			if multi != "" {
				if strings.HasPrefix(raw[i:], multi) {
					i += 2
					multi = ""
				} else if multi[0] == '"' && ch == '\\' {
					i++
				}
			} else if quote != 0 {
				if ch == quote {
					quote = 0
				} else if quote == '"' && ch == '\\' {
					i++
				}
			} else if ch == '#' {
				end = i
				line.comment = strings.TrimRight(raw[i:], "\r\n")
				break
			} else if ch == '[' {
				bracketDepth++
			} else if ch == ']' {
				bracketDepth--
			} else if ch == '"' || ch == '\'' {
				if i+2 < len(raw) && raw[i+1] == ch && raw[i+2] == ch {
					multi = raw[i : i+3]
					i += 2
				} else {
					quote = ch
				}
			}
		}
		line.code = strings.TrimSpace(raw[:end])
		line.header = !line.continuation && bracketDepth == 0 && multi == "" && tableHeader.MatchString(line.code)
		lines = append(lines, line)
	}
	return lines
}

// Keep standalone comments and blank lines, and lift inline comments out of
// removed assignments so they cannot swallow the next table.
func (l tomlLine) retained(nl string) string {
	if l.code == "" && (l.comment != "" || !l.continuation) {
		if l.comment != "" && !strings.HasSuffix(l.raw, "\n") {
			return l.raw + nl
		}
		return l.raw
	}
	if l.comment != "" {
		return l.comment + nl
	}
	return ""
}

func enableHooks(block []tomlLine, nl string) bool {
	found := false
	for i := 0; i < len(block); i++ {
		l := block[i]
		if l.continuation {
			continue
		}
		key, value, ok := strings.Cut(l.code, "=")
		if !ok {
			continue
		}
		switch strings.Trim(strings.TrimSpace(key), `"'`) {
		case "codex_hooks":
			found = true
		case "hooks":
			if strings.TrimSpace(value) != "false" {
				continue
			}
		default:
			continue
		}
		prefix, _, _ := strings.Cut(l.raw, "=")
		replacement := strings.TrimRight(prefix, " \t") + " = true"
		if l.comment != "" {
			replacement += " " + l.comment
		}
		block[i].raw = replacement + nl
		for i+1 < len(block) && block[i+1].continuation {
			i++
			block[i].raw = block[i].retained(nl)
		}
	}
	return found
}

func editTOML(src []byte, bin string, uninstall bool) []byte {
	text := string(src)
	nl := "\n"
	if strings.Contains(text, "\r\n") {
		nl = "\r\n"
	}
	path, _ := json.Marshal(bin)
	const header = "[mcp_servers.hebi8-spine]"
	body := "command = " + string(path) + nl + `args = ["mcp"]` + nl
	const flag = "codex_hooks = true"
	var out strings.Builder
	appendTable := func(table string) {
		if out.Len() > 0 {
			if !strings.HasSuffix(out.String(), "\n") {
				out.WriteString(nl)
			}
			if !strings.HasSuffix(out.String(), nl+nl) {
				out.WriteString(nl)
			}
		}
		out.WriteString(table)
	}
	features, server := false, false
	lines := tomlLines(text)
	for i := 0; i < len(lines); {
		h := lines[i]
		i++
		editFeatures := h.header && !uninstall && featureHeader.MatchString(h.code)
		editServer := h.header && (serverHeader.MatchString(h.code) || (uninstall && serverSubtable.MatchString(h.code)))
		if !editFeatures && !editServer {
			out.WriteString(h.raw)
			continue
		}
		start := i
		for i < len(lines) && !lines[i].header {
			i++
		}
		block := lines[start:i]
		if editFeatures {
			features = true
			out.WriteString(h.raw)
			if !enableHooks(block, nl) {
				if !strings.HasSuffix(h.raw, "\n") {
					out.WriteString(nl)
				}
				out.WriteString(flag + nl)
			}
			for _, l := range block {
				out.WriteString(l.raw)
			}
			continue
		}
		if !uninstall && !server {
			server = true
			out.WriteString(header + nl + body)
		}
		for _, l := range lines[start-1 : i] {
			out.WriteString(l.retained(nl))
		}
	}
	if !uninstall {
		if !features {
			appendTable("[features]" + nl + flag + nl)
		}
		if !server {
			appendTable(header + nl + body)
		}
	}
	return []byte(out.String())
}
