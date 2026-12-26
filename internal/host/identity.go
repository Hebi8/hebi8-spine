// Package host collects launch signals shared by the local Hook and stdio adapter.
// None of these values can be supplied by a tool call.
package host

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
)

type Signals struct {
	SessionID  string
	InstanceID string
	NativeKey  string
	Ambiguous  bool
}

func FirstEnv(names []string, getenv func(string) string) string {
	for _, k := range names {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func Identify(cfg *config.Config, getenv func(string) string, launcher string) Signals {
	s := Signals{SessionID: FirstEnv(cfg.HostSessionIDEnvs, getenv), InstanceID: launcher}
	if id := FirstEnv(cfg.HostInstanceIDEnvs, getenv); id != "" {
		// A launch nonce stays local. Never put the original value in the cache or outbox.
		s.InstanceID = fmt.Sprintf("instance:%x", sha256.Sum256([]byte(id)))
	}
	for _, e := range []struct{ env, prefix string }{
		{"CLAUDE_CODE_SESSION_ID", "claude-code:"},
		{"CODEX_THREAD_ID", "codex:"},
		{"ANTIGRAVITY_CONVERSATION_ID", "antigravity:"},
	} {
		if v := strings.TrimSpace(getenv(e.env)); v != "" {
			if s.NativeKey != "" || guard.ValidateSessionKey(e.prefix+v) != nil {
				s.NativeKey = ""
				s.Ambiguous = true
				break
			}
			s.NativeKey = e.prefix + v
		}
	}
	return s
}

// Launcher joins children of the same host process even when neither receives a
// native session variable. A shell running the Hook command is not the launcher.
// Kernel birth identity avoids PID reuse. Never scan arbitrary ancestors.
func Launcher() string {
	pid := os.Getppid()
	if pid <= 1 {
		return ""
	}
	name, parent, start := process(pid)
	switch name {
	case "sh", "bash", "zsh", "dash", "fish":
		if parent <= 1 {
			return ""
		}
		pid = parent
		_, _, start = process(pid)
	}
	if start == "" {
		return ""
	}
	return fmt.Sprintf("process:%d:%s", pid, start)
}

// LauncherAlive reports whether a process-based launcher instance ID still refers
// to the same live OS process (matching both PID and kernel start time to prevent
// PID reuse). Non-"process:" IDs return true so synthetic/nonce instance isolation
// semantics remain unchanged.
func LauncherAlive(instanceID string) bool {
	rest, ok := strings.CutPrefix(instanceID, "process:")
	if !ok {
		return true
	}
	pidStr, start, ok := strings.Cut(rest, ":")
	if !ok || start == "" {
		return false
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 1 {
		return false
	}
	_, _, curStart := process(pid)
	return curStart != "" && curStart == start
}
