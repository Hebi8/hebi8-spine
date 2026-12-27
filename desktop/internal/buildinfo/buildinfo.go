package buildinfo

import (
	"runtime/debug"
	"strings"
)

// Stamped at link time via:
// -ldflags "-X github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo.version=... -X github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo.commit=..."
var (
	version = "devel"
	commit  = "unknown"
)

// Info describes the compiled binary version and VCS commit.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Read returns stamped version and commit metadata, falling back to Go build info.
func Read() Info {
	bi, _ := debug.ReadBuildInfo()
	return readFrom(version, commit, bi)
}

func readFrom(stampedVersion, stampedCommit string, bi *debug.BuildInfo) Info {
	v := strings.TrimSpace(stampedVersion)
	c := strings.TrimSpace(stampedCommit)

	if bi != nil {
		if v == "" || v == "devel" {
			if mv := strings.TrimSpace(bi.Main.Version); mv != "" && mv != "(devel)" {
				v = mv
			}
		}
		if c == "" || c == "unknown" {
			var rev string
			var dirty bool
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = strings.TrimSpace(s.Value)
				case "vcs.modified":
					dirty = s.Value == "true"
				}
			}
			if rev != "" {
				if len(rev) > 12 {
					rev = rev[:12]
				}
				if dirty {
					rev += "-dirty"
				}
				c = rev
			}
		}
	}

	if v == "" {
		v = "devel"
	}
	if c == "" {
		c = "unknown"
	}
	return Info{Version: v, Commit: c}
}
