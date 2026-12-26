package host

import (
	"fmt"
	"os"
	"runtime"
	"testing"
)

func TestLauncherAlive(t *testing.T) {
	// Non-process instance IDs must return true to preserve synthetic/nonce isolation semantics.
	for _, id := range []string{"", "instance:deadbeef", "other", "shared", "launcher"} {
		if !LauncherAlive(id) {
			t.Errorf("LauncherAlive(%q) = false, want true", id)
		}
	}

	// Malformed or invalid process IDs must return false.
	for _, id := range []string{
		"process:",
		"process:main",
		"process:123",
		"process:123:",
		"process:0:123",
		"process:1:123",
		"process:-42:123",
		"process:notapid:123",
		"process:2147483000:123456",
	} {
		if LauncherAlive(id) {
			t.Errorf("LauncherAlive(%q) = true, want false", id)
		}
	}

	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		pid := os.Getpid()
		_, _, start := process(pid)
		if start == "" {
			t.Fatalf("process(%d) returned empty start time on %s", pid, runtime.GOOS)
		}
		liveID := fmt.Sprintf("process:%d:%s", pid, start)
		if !LauncherAlive(liveID) {
			t.Fatalf("LauncherAlive(%q) = false, want true for current process", liveID)
		}
		// PID reuse guard: same live PID with different start time must return false.
		reusedID := fmt.Sprintf("process:%d:%s-reused", pid, start)
		if LauncherAlive(reusedID) {
			t.Fatalf("LauncherAlive(%q) = true, want false on start-time mismatch", reusedID)
		}
	}
}
