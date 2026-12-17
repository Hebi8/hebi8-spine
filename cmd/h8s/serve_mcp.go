package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/Hebi8/hebi8-spine/internal/remotemcp"
)

func runServeMCP(ctx context.Context, args []string, out io.Writer) error {
	var opts remotemcp.Options
	fs := flag.NewFlagSet("serve-mcp", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&opts.Listen, "listen", "127.0.0.1:17881", "HTTP listen address behind the TLS proxy")
	fs.StringVar(&opts.DB, "db", "", "read-only snapshot file")
	fs.StringVar(&opts.PublicURL, "public-url", "", "public HTTPS origin")
	fs.StringVar(&opts.StateDir, "state-dir", "", "private OAuth state directory")
	fs.StringVar(&opts.H8CSock, "h8c-sock", "", "h8c control socket `PATH` for read-only transcript tools (all-domain grants only)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || opts.DB == "" || opts.PublicURL == "" || opts.StateDir == "" {
		return fmt.Errorf("usage: h8s serve-mcp --db PATH --public-url URL --state-dir DIR [--listen ADDR] [--h8c-sock PATH]")
	}
	opts.Version = version
	return remotemcp.Serve(ctx, opts, out)
}
