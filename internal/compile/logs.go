package compile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

func appendCompileLog(paths config.Paths, nowMs int64, event string, details map[string]any) {
	if paths.DataDir == "" {
		return
	}
	_ = os.MkdirAll(paths.LogsDir(), 0o700)
	ts := time.UnixMilli(nowMs).UTC()
	if nowMs <= 0 {
		ts = time.Now().UTC()
		nowMs = ts.UnixMilli()
	}
	logPath := filepath.Join(paths.LogsDir(), fmt.Sprintf("compile-%s.jsonl", ts.Format("2006-01")))
	rec := make(map[string]any, len(details)+2)
	rec["ts"] = nowMs
	rec["event"] = event
	for k, v := range details {
		rec[k] = v
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	b = append(b, '\n')
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}
