// Command h8s-webchat is an opt-in foreground collector. It never schedules or
// installs a service. Only --review may invoke a configured model provider.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/webchat"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "h8s-webchat:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	fs := flag.NewFlagSet("h8s-webchat", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	review := fs.Bool("review", false, "review one task card via the explicitly configured generator")
	task := fs.Bool("task", false, "process one local task preview or archive request on stdin")
	native := fs.Bool("native", false, "also inspect the selected Gemini window using existing macOS Accessibility access")
	check := fs.Bool("check-native", false, "only check macOS Accessibility availability without requesting permission")
	watch := fs.Duration("watch", 0, "repeat in the foreground at this interval (default once)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if fs.NArg() != 0 || *watch < 0 || (*watch > 0 && *watch < time.Second) {
		return errors.New("expected no positional arguments and --watch >= 1s or 0")
	}
	if (*task || *review) && (*check || *native || *watch != 0 || (*review && *task)) {
		return errors.New("--task and --review must run separately")
	}
	if *check {
		if err := webchat.NativeAccess(); err != nil {
			return err
		}
		fmt.Fprintln(out, "macOS Accessibility access available")
		return nil
	}
	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	if *task || *review {
		cfg, err := config.Load(paths.ConfigFile())
		if err != nil {
			return err
		}
		if *review {
			return webchat.Review(ctx, paths, cfg, os.Stdin, out)
		}
		return webchat.Task(ctx, paths, cfg, os.Stdin, out)
	}
	var lastError string
	for {
		res, err := once(ctx, paths, *native)
		if ctx.Err() != nil {
			return nil
		}
		// Native access can fail after web data is already queued or
		// delivered. Report those effects even on a nonzero exit.
		if (*watch == 0 && err == nil) || res.Captured+res.Delivered > 0 {
			if err := json.NewEncoder(out).Encode(res); err != nil {
				return err
			}
		}
		if *watch == 0 {
			return err
		}
		if err == nil {
			lastError = ""
		} else if err.Error() != lastError {
			lastError = err.Error()
			fmt.Fprintln(diagnostics, "h8s-webchat:", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*watch):
		}
	}
}

func once(ctx context.Context, paths config.Paths, native bool) (webchat.Result, error) {
	cfg, err := config.Load(paths.ConfigFile())
	if err != nil {
		return webchat.Result{}, err
	}
	return webchat.Collect(ctx, paths, cfg, native)
}
