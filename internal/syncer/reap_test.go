package syncer

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func countChildProcessesOnLinux(ppid int) (total int, zombies int) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, 0
	}
	wantPPid := strconv.Itoa(ppid)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(ent.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "status"))
		if err != nil {
			continue
		}
		var state, gotPPid string
		for _, line := range strings.Split(string(raw), "\n") {
			if after, ok := strings.CutPrefix(line, "State:"); ok {
				state = strings.TrimSpace(after)
			} else if after, ok := strings.CutPrefix(line, "PPid:"); ok {
				gotPPid = strings.TrimSpace(after)
			}
		}
		if gotPPid == wantPPid {
			total++
			if strings.HasPrefix(state, "Z") {
				zombies++
			}
		}
	}
	return total, zombies
}

func TestStartBackgroundSyncReapedLeavesZeroZombieChildren(t *testing.T) {
	for range 3 {
		// Pass -test.run=^$ so the test binary child exits immediately with status 0 without running tests.
		if err := startBackgroundSync(true, "-test.run=^$"); err != nil {
			t.Fatalf("startBackgroundSync(reap=true): %v", err)
		}
	}
	if runtime.GOOS != "linux" {
		time.Sleep(100 * time.Millisecond)
		return
	}
	ppid := os.Getpid()
	deadline := time.Now().Add(3 * time.Second)
	for {
		total, zombies := countChildProcessesOnLinux(ppid)
		if total == 0 && zombies == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected all reaped background sync children to be waited, remaining=%s", fmt.Sprintf("total=%d zombies=%d", total, zombies))
		}
		time.Sleep(25 * time.Millisecond)
	}
}
