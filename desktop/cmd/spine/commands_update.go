package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

func probeDaemonForUpdate(ctx context.Context, cleanAddr string) (bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	baseOrigin := "http://" + cleanAddr
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseOrigin+"/api/v1/health", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Origin", baseOrigin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	resp.Body.Close()
	var health struct {
		OK      bool   `json:"ok"`
		Service string `json:"service"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &health) != nil || !health.OK || health.Service != "spine-desktop" {
		return false, fmt.Errorf("port %s is occupied by a non-spine service (HTTP %d); refusing to send pairing token or run conflicting offline update", cleanAddr, resp.StatusCode)
	}
	return true, nil
}

func cmdVersion(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	info := buildinfo.Read()
	if *asJSON {
		return writeJSON(stdout, info)
	}
	fmt.Fprintf(stdout, "spine %s\ncommit %s\n", info.Version, info.Commit)
	return nil
}

func cmdUpdate(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	var target string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a == "--version" || a == "--listen" || a == "--addr") && i+1 < len(args) {
			flagArgs = append(flagArgs, a, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			continue
		}
		if target == "" {
			target = a
		} else {
			return fmt.Errorf("unexpected extra argument %q", a)
		}
	}

	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var addr string
	bindListenFlag(fs, &addr)
	checkOnly := fs.Bool("check", false, "check latest versions without installing")
	force := fs.Bool("force", false, "force reinstall even if already up to date")
	version := fs.String("version", "", "install a specific release tag")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if target == "" {
		target = "all"
	}

	cleanAddr, err := daemon.VerifyLoopbackListen(addr)
	if err != nil {
		return err
	}

	if !*checkOnly {
		online, probeErr := probeDaemonForUpdate(ctx, cleanAddr)
		if probeErr != nil {
			return probeErr
		}
		if online {
			tok := readExistingToken(paths.TokenFile)
			if tok == "" {
				return fmt.Errorf("spine daemon is running at http://%s, but pairing token at %s is missing or unreadable", cleanAddr, paths.TokenFile)
			}
			var res stack.InstallResult
			if derr := callLocalDaemon(ctx, cleanAddr, tok, http.MethodPost, "stack/install", stack.InstallRequest{
				Target:  target,
				Force:   *force,
				Version: *version,
			}, &res, 5*time.Minute); derr != nil {
				return derr
			}
			return printUpdateResult(stdout, res, *asJSON)
		}
	}

	mgr := stack.NewManager(stack.Options{
		Paths: paths,
		OnAppInstalled: func(_ string) {
			if runtime.GOOS == "darwin" {
				targetSvc := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchAgentLabel)
				if _, perr := launchctlRunner(context.Background(), "print", targetSvc); perr == nil {
					_, _ = launchctlRunner(context.Background(), "kickstart", "-k", targetSvc)
				}
			}
		},
	})

	if *checkOnly {
		st, err := mgr.Status(ctx, true, *force)
		if err != nil {
			return err
		}
		if target != "all" {
			comp, ok := st.Components[target]
			if !ok {
				return fmt.Errorf("unknown component %q (expected all, app, h8s, h8c, or webchat)", target)
			}
			st.Components = map[string]stack.ComponentStatus{target: comp}
		}
		if *asJSON {
			return writeJSON(stdout, st)
		}
		for _, name := range []string{"app", "h8s", "h8c", "webchat"} {
			c, ok := st.Components[name]
			if !ok {
				continue
			}
			cur := c.CurrentVersion
			if !c.Installed {
				cur = "not installed"
			} else if cur == "" {
				cur = "unknown"
			}
			lat := c.LatestVersion
			if lat == "" {
				if c.CheckError != "" {
					lat = "error: " + c.CheckError
				} else {
					lat = "unknown"
				}
			}
			state := "up-to-date"
			if !c.Installed {
				state = "not-installed"
			} else if c.CheckError != "" {
				state = "check-error"
			} else if c.UpdateAvailable {
				state = "update-available"
			}
			fmt.Fprintf(stdout, "%-7s current=%-14s latest=%-14s (%s)\n", name, cur, lat, state)
		}
		return nil
	}

	res, err := mgr.Install(ctx, stack.InstallRequest{
		Target:  target,
		Force:   *force,
		Version: *version,
	})
	if err != nil {
		return err
	}
	return printUpdateResult(stdout, res, *asJSON)
}

func printUpdateResult(stdout io.Writer, res stack.InstallResult, asJSON bool) error {
	if asJSON {
		return writeJSON(stdout, res)
	}
	for _, r := range res.Results {
		fmt.Fprintf(stdout, "%-7s %s (%s)\n", r.Target, r.Message, r.Path)
	}
	return nil
}
