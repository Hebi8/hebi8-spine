package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

func defaultListenAddr() string {
	if v := strings.TrimSpace(os.Getenv("SPINE_DESKTOP_LISTEN")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("SPINE_CLIENT_ADDR")); v != "" {
		return v
	}
	return config.DefaultListen
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "spine:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return nil
	}

	if args[0] == "version" || args[0] == "--version" || args[0] == "-v" {
		return cmdVersion(args[1:], stdout)
	}

	paths, err := config.Resolve()
	if err != nil {
		return err
	}

	switch args[0] {
	case "daemon", "serve":
		return cmdDaemon(ctx, paths, args[1:], stdout)
	case "service":
		return cmdService(ctx, paths, args[1:], stdout)
	case "ui", "open":
		return cmdTicket(ctx, paths, args[1:], stdout, true)
	case "ticket":
		return cmdTicket(ctx, paths, args[1:], stdout, false)
	case "status":
		return cmdStatus(ctx, paths, args[1:], stdout)
	case "compile":
		return cmdCompile(ctx, paths, args[1:], stdout)
	case "update":
		return cmdUpdate(ctx, paths, args[1:], stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (run `spine help`)", args[0])
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `spine - Spine Desktop workbench and unified stack CLI

Usage:
  spine daemon   [--listen 127.0.0.1:17880] [--print-token] [--json]
  spine service  <install|uninstall|status> [--listen 127.0.0.1:17880] [--json]
  spine ui|open  [--listen 127.0.0.1:17880] [--json]
  spine status   [--listen 127.0.0.1:17880] [--json]
  spine compile  [--stage0-only] [--dry-run] [--ignore-quiet-window] [--json]
  spine update   [--check] [--force] [--version TAG] [--listen 127.0.0.1:17880] [--json] [all|app|h8s|h8c|webchat]
  spine version  [--json]
`)
}

func bindListenFlag(fs *flag.FlagSet, dst *string) {
	def := defaultListenAddr()
	*dst = def
	fs.StringVar(dst, "listen", def, "loopback listen address (127.0.0.1:PORT)")
	fs.StringVar(dst, "addr", def, "alias for --listen")
}

func cmdDaemon(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var addr string
	bindListenFlag(fs, &addr)
	printToken := fs.Bool("print-token", false, "print pairing token / JSON and exit")
	asJSON := fs.Bool("json", false, "output JSON when used with --print-token")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(addr)
	if err != nil {
		return err
	}
	token, err := config.EnsureToken(paths.TokenFile)
	if err != nil {
		return err
	}
	if *printToken {
		if *asJSON {
			return writeJSON(stdout, map[string]string{
				"endpoint": "http://" + cleanAddr,
				"token":    token,
			})
		}
		fmt.Fprintln(stdout, token)
		return nil
	}

	bridge := spine.NewBridge(paths)
	defer bridge.Close()

	srv, err := daemon.NewServer(daemon.Config{
		ListenAddr:   cleanAddr,
		Paths:        paths,
		Bridge:       bridge,
		PairingToken: token,
	})
	if err != nil {
		return err
	}
	baseURL, errCh, err := srv.Start(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "spine daemon listening on %s (token: %s)\n", baseURL, paths.TokenFile)
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
