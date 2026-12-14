package update

import (
	"cmp"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
)

type BuildState struct {
	Version, Commit             string
	IsDevel, IsDirty, HasSemVer bool
}

func ClassifyBuild(version, commit string) BuildState {
	v := strings.TrimSpace(version)
	if v == "" || v == "(devel)" {
		v = "devel"
	}
	return BuildState{
		Version: v, Commit: commit,
		IsDevel:   v == "devel" || strings.HasPrefix(v, "devel-"),
		IsDirty:   strings.HasSuffix(v, "+dirty") || strings.HasSuffix(v, "-dirty"),
		HasSemVer: buildinfo.IsTag(strings.TrimSuffix(v, "+dirty")),
	}
}

// compareTags compares validated tags. Numeric identifiers have no leading
// zeroes, so length then lexical order also handles arbitrarily large numbers.
func compareTags(a, b string) int {
	ac, ap, _ := strings.Cut(a[1:], "-")
	bc, bp, _ := strings.Cut(b[1:], "-")
	if ac != bc {
		return compareParts(ac, bc)
	}
	if ap == "" || bp == "" {
		return strings.Compare(bp, ap)
	}
	return compareParts(ap, bp)
}

func compareParts(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		x, y := as[i], bs[i]
		if x == y {
			continue
		}
		nx, ny := strings.Trim(x, "0123456789") == "", strings.Trim(y, "0123456789") == ""
		switch {
		case nx && ny:
			return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y))
		case nx:
			return -1
		case ny:
			return 1
		default:
			return strings.Compare(x, y)
		}
	}
	return cmp.Compare(len(as), len(bs))
}
