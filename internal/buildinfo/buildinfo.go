// Package buildinfo resolves release stamps and Go's embedded VCS metadata.
package buildinfo

import (
	"regexp"
	"runtime/debug"
	"strings"
)

type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

func Read(version, commit string) Info {
	info, _ := debug.ReadBuildInfo()
	return resolve(version, commit, info)
}

// IntegrationVersion supplies a plain SemVer to client plugins and MCP.
func IntegrationVersion(version string) string {
	if IsTag(version) {
		return strings.TrimPrefix(version, "v")
	}
	return "0.1.0"
}

var (
	revision = regexp.MustCompile(`^[0-9a-f]{12,40}$`)
	pseudo   = regexp.MustCompile(`^v\d+\.\d+\.\d+-(?:.*\.)?\d{14}-[0-9a-f]{12}(?:\+.*)?$`)
	tag      = regexp.MustCompile(`^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
)

// IsTag recognizes SemVer release tags, including prereleases, without build metadata.
func IsTag(v string) bool {
	parts := tag.FindStringSubmatch(v)
	if parts == nil {
		return false
	}
	for id := range strings.SplitSeq(parts[4], ".") {
		if len(id) > 1 && id[0] == '0' && strings.Trim(id, "0123456789") == "" {
			return false
		}
	}
	return true
}

func resolve(version, commit string, info *debug.BuildInfo) Info {
	var module, rev string
	var dirty bool
	if info != nil {
		module = info.Main.Version
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				rev = setting.Value
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	dirty = dirty || strings.Contains(module, "+dirty")
	result := Info{Version: strings.TrimSpace(version), Commit: "unknown"}
	for _, sha := range []string{commit, rev} {
		sha = strings.ToLower(strings.TrimSpace(sha))
		if revision.MatchString(sha) {
			result.Commit = sha[:12]
			break
		}
	}
	if result.Version != "" {
		return result
	}
	if !dirty && IsTag(module) && !pseudo.MatchString(module) {
		result.Version = module
		return result
	}
	result.Version = "devel"
	if result.Commit != "unknown" {
		result.Version += "-" + result.Commit
	}
	if dirty {
		result.Version += "-dirty"
	}
	return result
}
