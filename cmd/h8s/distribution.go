package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/setup"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/update"
)

// Release stamps supplied via -ldflags -X.
var (
	version string
	commit  string
)

func runVersion(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: h8s version [--json]")
	}
	info := buildinfo.Read(version, commit)
	if *asJSON {
		return json.NewEncoder(out).Encode(struct {
			buildinfo.Info
			SchemaVersion int `json:"schema_version"`
		}{info, store.SchemaVersion})
	}
	_, err := fmt.Fprintf(out, "h8s %s\ncommit %s\nschema %d\n", info.Version, info.Commit, store.SchemaVersion)
	return err
}

func runSetup(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts setup.Options
	fs.BoolVar(&opts.Uninstall, "uninstall", false, "remove hooks and MCP")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "preview file changes")
	fs.StringVar(&opts.Bin, "bin", "", "path to h8s")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"uninstall": true, "dry-run": true, "json": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return fmt.Errorf("expected at most one setup target")
	}
	opts.Target = fs.Arg(0)
	res, err := setup.Run(opts)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(res)
	}
	if res.DryRun {
		fmt.Fprintln(out, "Dry run. No files written.")
	}
	for _, c := range res.Clients {
		switch {
		case c.Skipped:
			fmt.Fprintf(out, "%s skipped (no configuration found)\n", c.Name)
		case !c.Changed:
			if !opts.Uninstall {
				fmt.Fprintf(out, "%s unchanged\n", c.Name)
			}
		default:
			for _, file := range c.Files {
				fmt.Fprintf(out, "%s %s %s\n", c.Name, file.Action, file.Path)
			}
		}
	}
	return nil
}

func runUpdate(ctx context.Context, paths config.Paths, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts update.Options
	fs.BoolVar(&opts.Check, "check", false, "check without installing")
	fs.StringVar(&opts.Version, "version", "", "release tag")
	fs.BoolVar(&opts.Force, "force", false, "allow downgrade, reinstall or replacement of a dirty build")
	fs.StringVar(&opts.CodeSignIdentity, "codesign", "", "macOS signing identity")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected update argument %q", fs.Arg(0))
	}
	res, err := update.New(paths.DataDir, buildinfo.Read(version, commit)).Run(ctx, opts)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(res)
	}
	switch {
	case res.Updated:
		fmt.Fprintf(out, "updated h8s %s -> %s (%s)\n", res.CurrentVersion, res.TargetVersion, res.Executable)
	case res.UpToDate:
		fmt.Fprintf(out, "h8s %s is up to date\n", res.CurrentVersion)
	case res.UpdateAvailable:
		fmt.Fprintf(out, "update available: h8s %s -> %s\n", res.CurrentVersion, res.TargetVersion)
	default:
		fmt.Fprintf(out, "h8s %s (target %s)\n", res.CurrentVersion, res.TargetVersion)
	}
	for _, note := range res.Notes {
		fmt.Fprintln(out, note)
	}
	return nil
}
