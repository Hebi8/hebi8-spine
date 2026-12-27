package stack

import (
	"strconv"
	"strings"
)

type semver struct {
	major int
	minor int
	patch int
	pre   []string
	valid bool
}

func parseSemVer(raw string) semver {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre []string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		preStr := s[idx+1:]
		if preStr != "" {
			pre = strings.Split(preStr, ".")
		}
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return semver{}
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat := 0
	var err3 error
	if len(parts) == 3 {
		pat, err3 = strconv.Atoi(parts[2])
	}
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semver{}
	}
	return semver{major: maj, minor: min, patch: pat, pre: pre, valid: true}
}

// CompareSemVer compares two SemVer strings returning -1, 0, or 1.
func CompareSemVer(a, b string) int {
	sa := parseSemVer(a)
	sb := parseSemVer(b)
	if !sa.valid || !sb.valid {
		return strings.Compare(strings.TrimPrefix(strings.TrimSpace(a), "v"), strings.TrimPrefix(strings.TrimSpace(b), "v"))
	}
	if sa.major != sb.major {
		return cmpInt(sa.major, sb.major)
	}
	if sa.minor != sb.minor {
		return cmpInt(sa.minor, sb.minor)
	}
	if sa.patch != sb.patch {
		return cmpInt(sa.patch, sb.patch)
	}
	if len(sa.pre) == 0 && len(sb.pre) == 0 {
		return 0
	}
	if len(sa.pre) == 0 {
		return 1
	}
	if len(sb.pre) == 0 {
		return -1
	}
	n := min(len(sa.pre), len(sb.pre))
	for i := range n {
		if sa.pre[i] == sb.pre[i] {
			continue
		}
		ai, aErr := strconv.Atoi(sa.pre[i])
		bi, bErr := strconv.Atoi(sb.pre[i])
		switch {
		case aErr == nil && bErr == nil:
			return cmpInt(ai, bi)
		case aErr == nil:
			return -1
		case bErr == nil:
			return 1
		default:
			return strings.Compare(sa.pre[i], sb.pre[i])
		}
	}
	return cmpInt(len(sa.pre), len(sb.pre))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// UpdateAvailable returns true when latest is newer than current, or when current is a dev build.
func UpdateAvailable(current, latest string) bool {
	latest = strings.TrimSpace(latest)
	if latest == "" {
		return false
	}
	cur := strings.TrimSpace(current)
	if cur == "" || cur == "devel" || cur == "(devel)" || cur == "unknown" {
		return true
	}
	return CompareSemVer(cur, latest) < 0
}
