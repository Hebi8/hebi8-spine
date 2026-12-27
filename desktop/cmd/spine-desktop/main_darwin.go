//go:build darwin

package main

import (
	"context"
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
	"github.com/egoist/mygo"
)

//go:embed appicon.png
var appIconPNG []byte

func main() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("spine-desktop: resolve executable: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("spine-desktop: resolve home dir: %v", err)
	}
	if err := EnsureCLISymlink(exe, filepath.Join(home, ".local", "bin")); err != nil {
		log.Printf("spine-desktop: cli symlink skipped: %v", err)
	}
	_ = os.Setenv("PATH", os.Getenv("PATH")+":"+filepath.Join(home, ".local", "bin")+":/opt/homebrew/bin:/usr/local/bin")

	startCtx, startCancel := context.WithTimeout(context.Background(), 6*time.Second)
	ctrl, err := Start(startCtx, Options{
		OnRelaunch: func(_ string) {
			mygo.RunOnMain(func() {
				mygo.App.Quit()
			})
			time.AfterFunc(2*time.Second, func() { os.Exit(0) })
		},
	})
	startCancel()
	if err != nil {
		log.Fatalf("spine-desktop: %v", err)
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
