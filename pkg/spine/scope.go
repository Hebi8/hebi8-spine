package spine

import (
	"bufio"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

// ScopeInfo holds normalized scope, detected repository root, and project stack tokens.
type ScopeInfo struct {
	Scope        string   `json:"scope"`
	RepoRoot     string   `json:"repo_root,omitempty"`
	StackTokens  []string `json:"stack_tokens,omitempty"`
	MatchedFiles []string `json:"matched_files,omitempty"`
}

// ResolveScope deterministically normalizes the current workspace scope in < 1ms without spawning git.
// Priority (doc 03 §II.2):
// 1. explicitScope (--scope)
// 2. envScope (H8S_SCOPE)
// 3. cfg.PathRules (longest prefix match with ~/ expansion)
// 4. Nearest parent .git directory or Git worktree .git file (gitdir + relative commondir)
// 5. cfg.ScopeEnvVars and cfg.ScopeExtractRegexes
// 6. Fallback "workspace:general"
func ResolveScope(cfg *config.Config, cwd, explicitScope, envScope, extraText string) ScopeInfo {
	return ResolveScopeWithEnv(cfg, cwd, explicitScope, envScope, extraText, os.Getenv)
}

// ResolveScopeWithEnv allows injecting env lookup in tests.
func ResolveScopeWithEnv(cfg *config.Config, cwd, explicitScope, envScope, extraText string, getenv func(string) string) ScopeInfo {
	cleanCwd := ""
	if strings.TrimSpace(cwd) != "" {
		cleanCwd = filepath.Clean(config.ExpandHome(cwd))
	}

	repoScope, repoRoot := detectGitRepoScope(cleanCwd)
	stackTokens, matchedFiles := DetectStackTokens(cleanCwd, repoRoot)

	if s := strings.TrimSpace(explicitScope); s != "" {
		return ScopeInfo{Scope: s, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
	}
	if s := strings.TrimSpace(envScope); s != "" {
		return ScopeInfo{Scope: s, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
	}

	// Path rules: longest matching path prefix wins (supports monorepo subpaths).
	if cfg != nil && cleanCwd != "" && len(cfg.PathRules) > 0 {
		bestLen := -1
		bestScope := ""
		for _, rule := range cfg.PathRules {
			if strings.TrimSpace(rule.Path) == "" || strings.TrimSpace(rule.Scope) == "" {
				continue
			}
			rp := filepath.Clean(config.ExpandHome(rule.Path))
			if pathHasPrefix(cleanCwd, rp) && len(rp) > bestLen {
				bestLen = len(rp)
				bestScope = strings.TrimSpace(rule.Scope)
			}
		}
		if bestScope != "" {
			return ScopeInfo{Scope: bestScope, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
		}
	}

	if repoScope != "" {
		return ScopeInfo{Scope: repoScope, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
	}

	if cfg != nil {
		for _, envName := range cfg.ScopeEnvVars {
			if v := strings.TrimSpace(getenv(envName)); v != "" {
				return ScopeInfo{Scope: v, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
			}
		}
		for _, sr := range cfg.ScopeExtractRegexes {
			if strings.TrimSpace(sr.Pattern) == "" || strings.TrimSpace(sr.ScopeTemplate) == "" {
				continue
			}
			re, err := regexp.Compile(sr.Pattern)
			if err != nil {
				continue
			}
			for _, candidate := range []string{extraText, cleanCwd} {
				if candidate == "" {
					continue
				}
				if loc := re.FindStringSubmatchIndex(candidate); loc != nil {
					expanded := string(re.ExpandString(nil, sr.ScopeTemplate, candidate, loc))
					if expanded = strings.TrimSpace(expanded); expanded != "" {
						return ScopeInfo{Scope: expanded, RepoRoot: repoRoot, StackTokens: stackTokens, MatchedFiles: matchedFiles}
					}
				}
			}
		}
	}

	return ScopeInfo{
		Scope:        "workspace:general",
		RepoRoot:     repoRoot,
		StackTokens:  stackTokens,
		MatchedFiles: matchedFiles,
	}
}

func pathHasPrefix(path, prefix string) bool {
	if path == prefix {
		return true
	}
	if prefix == string(filepath.Separator) {
		return strings.HasPrefix(path, prefix)
	}
	return strings.HasPrefix(path, prefix+string(filepath.Separator))
}

// detectGitRepoScope walks up from startDir to find the nearest .git directory or worktree .git file.
// Pure file I/O, zero git subprocesses.
func detectGitRepoScope(startDir string) (scope string, repoRoot string) {
	if startDir == "" {
		return "", ""
	}
	dir := startDir
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			repoRoot = dir
			var configPath string
			var commonDir string

			if info.IsDir() {
				commonDir = dotGit
				configPath = filepath.Join(dotGit, "config")
			} else {
				// Git worktree: .git is a regular file containing "gitdir: <path>".
				gitDir := parseGitDirFile(dotGit, dir)
				if gitDir != "" {
					commonDir = resolveWorktreeCommonDir(gitDir)
					configPath = filepath.Join(commonDir, "config")
				}
			}

			if configPath != "" {
				if remoteURL := parseGitOriginURL(configPath); remoteURL != "" {
					if slug := normalizeRemoteSlug(remoteURL); slug != "" {
						return "repo:" + slug, repoRoot
					}
				}
			}
			name := localRepoName(commonDir, repoRoot)
			if name != "" {
				return "repo:local/" + name, repoRoot
			}
			return "", repoRoot
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func parseGitDirFile(dotGitFile, worktreeDir string) string {
	data, err := os.ReadFile(dotGitFile)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), "gitdir:") {
			p := strings.TrimSpace(line[len("gitdir:"):])
			if p == "" {
				return ""
			}
			if !filepath.IsAbs(p) {
				p = filepath.Join(worktreeDir, p)
			}
			return filepath.Clean(p)
		}
	}
	return ""
}

func resolveWorktreeCommonDir(gitDir string) string {
	data, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	rel := strings.TrimSpace(string(data))
	if rel == "" {
		return gitDir
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel)
	}
	return filepath.Clean(filepath.Join(gitDir, rel))
}

func parseGitOriginURL(configPath string) string {
	f, err := os.Open(configPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	inOrigin := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inOrigin = sec == `remote "origin"`
			continue
		}
		if inOrigin {
			k, v, ok := strings.Cut(line, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "url") {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func normalizeRemoteSlug(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	var pathPart string
	if strings.Contains(rawURL, "://") {
		u, err := url.Parse(rawURL)
		if err != nil {
			return ""
		}
		pathPart = u.Path
	} else if idx := strings.Index(rawURL, ":"); idx > 0 && !strings.Contains(rawURL[:idx], "/") {
		// SCP-like SSH syntax: git@github.com:owner/repo.git
		pathPart = rawURL[idx+1:]
	} else {
		// Local filesystem path remote: treat as local/<basename>
		base := strings.TrimSuffix(filepath.Base(filepath.Clean(rawURL)), ".git")
		if base == "" || base == "." || base == "/" {
			return ""
		}
		return "local/" + base
	}

	pathPart = strings.Trim(pathPart, "/")
	pathPart = strings.TrimSuffix(pathPart, ".git")
	pathPart = strings.Trim(pathPart, "/")
	if pathPart == "" {
		return ""
	}
	return pathPart
}

func localRepoName(commonDir, repoRoot string) string {
	if commonDir != "" {
		base := filepath.Base(commonDir)
		if base == ".git" {
			return filepath.Base(filepath.Dir(commonDir))
		}
		if trimmed := strings.TrimSuffix(base, ".git"); trimmed != "" {
			return trimmed
		}
	}
	if repoRoot != "" {
		return filepath.Base(repoRoot)
	}
	return ""
}

type stackMarker struct {
	file   string
	tokens []string
}

var defaultStackMarkers = []stackMarker{
	{file: "go.mod", tokens: []string{"go"}},
	{file: "go.work", tokens: []string{"go"}},
	{file: "package.json", tokens: []string{"node", "javascript"}},
	{file: "tsconfig.json", tokens: []string{"typescript"}},
	{file: "Cargo.toml", tokens: []string{"rust"}},
	{file: "pyproject.toml", tokens: []string{"python"}},
	{file: "requirements.txt", tokens: []string{"python"}},
	{file: "Dockerfile", tokens: []string{"docker"}},
	{file: "docker-compose.yml", tokens: []string{"docker"}},
	{file: "docker-compose.yaml", tokens: []string{"docker"}},
	{file: "compose.yml", tokens: []string{"docker"}},
	{file: "wrangler.toml", tokens: []string{"cloudflare", "workers"}},
	{file: "wrangler.jsonc", tokens: []string{"cloudflare", "workers"}},
	{file: "Package.swift", tokens: []string{"swift"}},
	{file: "Makefile", tokens: []string{"make"}},
}

// DetectStackTokens checks common project marker files via os.Stat in < 1ms.
func DetectStackTokens(cwd, repoRoot string) (tokens []string, matchedFiles []string) {
	dirs := []string{}
	if cwd != "" {
		dirs = append(dirs, cwd)
	}
	if repoRoot != "" && repoRoot != cwd {
		dirs = append(dirs, repoRoot)
	}
	for _, dir := range dirs {
		for _, m := range defaultStackMarkers {
			if _, err := os.Stat(filepath.Join(dir, m.file)); err == nil {
				if !slices.Contains(matchedFiles, m.file) {
					matchedFiles = append(matchedFiles, m.file)
				}
				for _, tok := range m.tokens {
					if !slices.Contains(tokens, tok) {
						tokens = append(tokens, tok)
					}
				}
			}
		}
	}
	return tokens, matchedFiles
}

// ScopeTokens splits a scope string into lowercase matching tokens for marks.match_tokens.
func ScopeTokens(scope string) []string {
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		return nil
	}
	out := []string{scope}
	parts := strings.FieldsFunc(scope, func(r rune) bool {
		return r == ':' || r == '/' || r == ' '
	})
	for _, p := range parts {
		if p != "" && p != "repo" && p != "workspace" && p != "local" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}
