package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
	"github.com/Hebi8/hebi8-spine/desktop/internal/daemon"
	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

var browserOpener = defaultOpenBrowser

func defaultOpenBrowser(ctx context.Context, targetURL string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	return exec.CommandContext(ctx, opener, targetURL).Run()
}

func readExistingToken(tokenFile string) string {
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func callLocalDaemon(ctx context.Context, cleanAddr, token, method, apiPath string, reqBody any, respDst any, timeout time.Duration) error {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, "http://"+cleanAddr+"/api/v1/"+apiPath, bodyReader)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("daemon rejected pairing token (401 unauthorized)")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(payload, &apiErr) == nil && apiErr.Error != "" {
			return fmt.Errorf("daemon %s (%d): %s", apiPath, resp.StatusCode, apiErr.Error)
		}
		return fmt.Errorf("daemon %s returned HTTP %d", apiPath, resp.StatusCode)
	}
	if respDst != nil && len(payload) > 0 {
		return json.Unmarshal(payload, respDst)
	}
	return nil
}

func cmdTicket(ctx context.Context, paths config.Paths, args []string, stdout io.Writer, openUI bool) error {
	name := "ticket"
	if openUI {
		name = "ui"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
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
	token := readExistingToken(paths.TokenFile)
	if token == "" {
		return fmt.Errorf("missing pairing token at %s (start Spine.app or run `spine daemon` first)", paths.TokenFile)
	}
	var resp struct {
		Nonce string `json:"nonce"`
	}
	if err := callLocalDaemon(ctx, cleanAddr, token, http.MethodPost, "auth/nonce", nil, &resp, 3*time.Second); err != nil {
		return fmt.Errorf("daemon unreachable at http://%s: %w", cleanAddr, err)
	}
	if strings.TrimSpace(resp.Nonce) == "" {
		return errors.New("daemon returned empty bootstrap nonce")
	}
	endpoint := "http://" + cleanAddr
	bootstrapURL := endpoint + "/#bootstrap=" + url.QueryEscape(resp.Nonce)
	if openUI {
		if err := browserOpener(ctx, bootstrapURL); err != nil {
			return err
		}
	}
	if *asJSON {
		return writeJSON(stdout, map[string]any{"endpoint": endpoint, "nonce": resp.Nonce, "url": bootstrapURL, "opened": openUI})
	}
	if openUI {
		fmt.Fprintf(stdout, "Opened workbench at %s\n", endpoint)
		return nil
	}
	fmt.Fprintln(stdout, bootstrapURL)
	return nil
}

func cmdCompile(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("compile", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stage0Only := fs.Bool("stage0-only", false, "pass --stage0-only to h8s compile")
	dryRun := fs.Bool("dry-run", false, "pass --dry-run to h8s compile")
	ignoreQuiet := fs.Bool("ignore-quiet-window", false, "pass --ignore-quiet-window to h8s compile")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	bridge := spine.NewBridge(paths)
	defer bridge.Close()

	var flags []string
	if *stage0Only {
		flags = append(flags, "--stage0-only")
	}
	if *dryRun {
		flags = append(flags, "--dry-run")
	}
	if *ignoreQuiet {
		flags = append(flags, "--ignore-quiet-window")
	}
	if *asJSON {
		flags = append(flags, "--json")
	}

	res, err := bridge.Compile(ctx, flags...)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(stdout, res)
	}
	fmt.Fprintln(stdout, res.Output)
	return nil
}
