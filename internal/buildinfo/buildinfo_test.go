package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestResolve(t *testing.T) {
	const sha = "abcdef123456"
	if got := resolve("", "", nil); got != (Info{"devel", "unknown"}) {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		module, revision, modified, version, commit string
		want                                        Info
	}{
		{"(devel)", "", "", "", "", Info{"devel", "unknown"}},
		{"v0.1.0", "", "", "", "", Info{"v0.1.0", "unknown"}},
		{"v1.0.0-rc.1", sha, "", "", "", Info{"v1.0.0-rc.1", sha}},
		{"v0.0.0-20261013104500-0123456789ab", "", "", "", "", Info{"devel", "unknown"}},
		{"v0.1.1-0.20261013104500-0123456789ab", "ABCDEF123456abcd", "", "", "wrong", Info{"devel-" + sha, sha}},
		{"v0.1.1-rc.1.0.20261013104500-0123456789ab+dirty", sha, "", "", "", Info{"devel-" + sha + "-dirty", sha}},
		{"v0.1.0+dirty", "bad", "", "", "", Info{"devel-dirty", "unknown"}},
		{"v0.1.0", sha, "true", "", "", Info{"devel-" + sha + "-dirty", sha}},
		{"v0.1.0", sha, "true", "v1.0.0", " 012345ABCDEFabcdef ", Info{"v1.0.0", "012345abcdef"}},
		{"v0.01.0", "", "", "", "", Info{"devel", "unknown"}},
	} {
		info := &debug.BuildInfo{Main: debug.Module{Version: tc.module}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: tc.revision}, {Key: "vcs.modified", Value: tc.modified}}}
		if got := resolve(tc.version, tc.commit, info); got != tc.want {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}
