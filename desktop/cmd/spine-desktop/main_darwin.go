//go:build darwin

package main

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
	"github.com/egoist/mygo"
)

//go:embed appicon.png
var appIconPNG []byte

func clearBundledQuarantine(exePath string) {
	contentsDir := filepath.Clean(filepath.Join(filepath.Dir(exePath), ".."))
	appBundle := filepath.Dir(contentsDir)
	if filepath.Base(contentsDir) != "Contents" || !strings.HasSuffix(appBundle, ".app") {
		return
	}
	var targets []string
	for _, sub := range []string{
		filepath.Join(contentsDir, "Resources", "bin"),
		filepath.Join(contentsDir, "PlugIns"),
	} {
		info, err := os.Stat(sub)
		if err != nil || !info.IsDir() {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		out, _ := exec.CommandContext(ctx, "xattr", "-r", sub).CombinedOutput()
		cancel()
		if bytes.Contains(out, []byte("com.apple.quarantine")) {
			targets = append(targets, sub)
		}
	}
	if len(targets) == 0 {
		return
	}
	// Strip quarantine only after verifying the enclosing .app bundle signature integrity.
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 4*time.Second)
	verifyErr := exec.CommandContext(verifyCtx, "codesign", "--verify", "--deep", "--strict", appBundle).Run()
	verifyCancel()
	if verifyErr != nil {
		return
	}
	for _, sub := range targets {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = exec.CommandContext(ctx, "xattr", "-dr", "com.apple.quarantine", sub).Run()
		cancel()
	}
}

func showStartupErrorAndExit(startErr error) {
	mygo.App.SetName("Spine")
	mygo.App.SetVersion(buildinfo.Read().Version)
	detail := fmt.Sprintf(
		"本地服务启动失败：%v\n\n请检查 127.0.0.1:17880 端口占用或配对令牌状态，也可在终端执行 `spine status` 查看详情。",
		startErr,
	)
	mygo.App.WhenReady(func() {
		go func() {
			mygo.Dialog.Error("Spine 无法启动", detail)
			mygo.RunOnMain(func() {
				mygo.App.Quit()
			})
			time.AfterFunc(2*time.Second, func() { os.Exit(1) })
		}()
	})
	if runErr := mygo.App.Run(); runErr != nil {
		log.Printf("spine-desktop: startup alert loop failed: %v", runErr)
	}
	os.Exit(1)
}

func main() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("spine-desktop: resolve executable: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("spine-desktop: resolve home dir: %v", err)
	}
	ephemeral := IsEphemeralAppLocation(exe)
	if !ephemeral {
		clearBundledQuarantine(exe)
		if err := EnsureCLISymlink(exe, filepath.Join(home, ".local", "bin")); err != nil {
			log.Printf("spine-desktop: cli symlink skipped: %v", err)
		}
	}
	_ = os.Setenv("PATH", os.Getenv("PATH")+":"+filepath.Join(home, ".local", "bin")+":/opt/homebrew/bin:/usr/local/bin")

	startCtx, startCancel := context.WithTimeout(context.Background(), 6*time.Second)
	ctrl, err := Start(startCtx, Options{
		DisableAutoBootstrap: ephemeral,
		OnRelaunch: func(_ string) {
			mygo.RunOnMain(func() {
				mygo.App.Quit()
			})
			time.AfterFunc(2*time.Second, func() { os.Exit(0) })
		},
	})
	startCancel()
	if err != nil {
		log.Printf("spine-desktop: startup failed: %v", err)
		showStartupErrorAndExit(err)
		return
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		ctrl.Close(shutCtx)
	}()

	mygo.App.SetName("Spine")
	mygo.App.SetVersion(buildinfo.Read().Version)
	// Keep the process and in-process 127.0.0.1:17880 daemon alive with zero WKWebView memory on Cmd+W.
	mygo.App.OnWindowAllClosed(func() {})

	var (
		mainWin *mygo.Window
		opening atomic.Bool
	)
	openWindow := func() {
		if mainWin != nil {
			mainWin.Show()
			mainWin.Focus()
			return
		}
		if !opening.CompareAndSwap(false, true) {
			return
		}
		go func() {
			defer opening.Store(false)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			bootstrapURL := ctrl.BootstrapURL(ctx)
			cancel()

			mygo.RunOnMain(func() {
				if mainWin != nil {
					mainWin.Show()
					mainWin.Focus()
					return
				}
				w := mygo.NewWindow(mygo.WindowOptions{
					Title:                "Spine",
					URL:                  bootstrapURL,
					Width:                1280,
					Height:               840,
					MinWidth:             900,
					MinHeight:            600,
					TitleBarStyle:        mygo.TitleBarHiddenInset,
					TrafficLightPosition: &mygo.Point{X: 16, Y: 14},
					BackgroundColor:      "#12161f",
					Page: mygo.PageOptions{
						TrustedOrigins: []string{ctrl.BaseOrigin()},
					},
				})
				_ = w.SetIcon(appIconPNG)
				mainWin = w
				w.OnClose(func(*mygo.CloseEvent) {
					mainWin = nil
				})
			})
		}()
	}

	mygo.App.WhenReady(openWindow)
	mygo.App.OnActivate(func(visible bool) {
		if !visible {
			openWindow()
		}
	})

	if err := mygo.App.Run(); err != nil {
		log.Printf("spine-desktop: run failed: %v", err)
	}
}
