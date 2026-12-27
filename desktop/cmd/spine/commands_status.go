package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/h8c"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

func cmdStatus(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var addr string
	bindListenFlag(fs, &addr)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(addr)
	if err != nil {
		return err
	}

	bridge := spine.NewBridge(paths)
	defer bridge.Close()

	h8sStatus, err := bridge.Status(ctx)
	if err != nil {
		return err
	}

	daemonOnline := false
	var healthResp struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
	}
	if callLocalDaemon(ctx, cleanAddr, "", http.MethodGet, "health", nil, &healthResp, 1500*time.Millisecond) == nil &&
		healthResp.OK && healthResp.Service == "spine-desktop" {
		daemonOnline = true
	}

	h8cOnline := false
	if paths.H8CSocket != "" {
		hCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		if _, err := h8c.NewClient(paths.H8CSocket).Status(hCtx); err == nil {
			h8cOnline = true
		}
		cancel()
	}

	mgr := stack.NewManager(stack.Options{Paths: paths})
	st, _ := mgr.Status(ctx, false, false)

	endpoint := "http://" + cleanAddr
	report := map[string]any{
		"daemon_online":        daemonOnline,
		"daemon_endpoint":      endpoint,
		"h8c_online":           h8cOnline,
		"spine_has_snapshot":   h8sStatus.HasSnapshot,
		"spine_snapshot_rev":   h8sStatus.Rev,
		"spine_pending_outbox": h8sStatus.PendingOutboxCount,
		"components":           st.Components,
	}
	if *asJSON {
		return writeJSON(stdout, report)
	}
	if daemonOnline {
		fmt.Fprintf(stdout, "Daemon:   online (%s)\n", endpoint)
	} else {
		fmt.Fprintf(stdout, "Daemon:   offline (%s)\n", endpoint)
	}
	fmt.Fprintf(stdout, "Spine:    has_snapshot=%v rev=%d pending_outbox=%d\n",
		h8sStatus.HasSnapshot, h8sStatus.Rev, h8sStatus.PendingOutboxCount)
	fmt.Fprintf(stdout, "H8C:      online=%v (%s)\n", h8cOnline, paths.H8CSocket)
	if wc, ok := st.Components["webchat"]; ok {
		running := wc.ServiceRunning != nil && *wc.ServiceRunning
		fmt.Fprintf(stdout, "WebChat:  installed=%v running=%v (%s)\n", wc.Installed, running, paths.WebChatURL)
	}
	return nil
}
