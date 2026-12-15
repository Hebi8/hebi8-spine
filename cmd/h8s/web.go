package main

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/web"
)

func runWeb(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", cfg.Web.Listen, "127.0.0.1:PORT")
	tokenFile := fs.String("token-file", cfg.Web.TokenFile, "path to private web pairing token")
	printToken := fs.Bool("print-token", false, "print pairing token and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected web arguments")
	}
	if *listen == "" {
		*listen = config.DefaultWebListen
	}
	if err := config.ValidateWebListen(*listen); err != nil {
		return err
	}
	if *tokenFile == "" {
		*tokenFile = paths.WebTokenFile()
	}
	token, err := web.PairingToken(config.ExpandHome(*tokenFile))
	if err != nil {
		return err
	}
	if *printToken {
		_, err = fmt.Fprintln(stdout, token)
		return err
	}
	return web.Serve(ctx, paths, cfg, *listen, token, stdout)
}
