// Command bacon-desktop is the app of bacon for the tray (the menu bar on
// macOS): it keeps bacon serve running while it runs, shows the monitor in a
// window of its own, and stops the containers and bacon serve when it quits,
// like the apps of Docker. All else is the bacon command.
package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/shibukawa/bacon/gui/icon"
)

//go:embed assets
var assets embed.FS

// autostart names the app's entry for login. On Windows the name would be
// "bacon" from the app's name, and that is the entry of bacon service in the
// same Run key. On macOS the bundle's identifier is used, whatever this says.
var autostart = application.AutostartOptions{Identifier: "bacon-desktop"}

func main() {
	files, _ := fs.Sub(assets, "assets")
	var window *application.WebviewWindow
	show := func() {
		if window != nil {
			window.Show()
			window.Focus()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var exe string
	var quitting atomic.Bool
	app := application.New(application.Options{
		Name:        "bacon",
		Description: "Linux containers without a Linux kernel",
		Assets:      application.AssetOptions{Handler: application.AssetFileServerFS(files)},
		Icon:        icon.App(256),
		Mac:         application.MacOptions{ActivationPolicy: application.ActivationPolicyAccessory},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "io.github.shibukawa.bacon.desktop",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { show() },
		},
		// Quitting stops the containers and bacon serve, as Docker's apps do.
		OnShutdown: func() {
			cancel()
			if exe != "" {
				bacon(exe, "serve", "stop")
			}
		},
	})

	window = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:  "bacon",
		Width:  1280,
		Height: 820,
		URL:    "/",
		Mac:    application.MacWindow{InvisibleTitleBarHeight: 0},
	})
	// Closing the window keeps the app in the tray.
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if !quitting.Load() {
			window.Hide()
			e.Cancel()
		}
	})

	tray := app.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(icon.Tray(44, true))
	} else {
		tray.SetIcon(icon.Tray(64, false))
	}
	if runtime.GOOS == "linux" {
		tray.SetLabel("bacon") // the item's name; elsewhere it would be text beside the icon
	}
	tray.SetTooltip("bacon")
	menu := app.NewMenu()
	status := menu.Add("Starting bacon serve…").SetEnabled(false)
	menu.AddSeparator()
	menu.Add("Open bacon").OnClick(func(*application.Context) { show() })
	login := menu.AddCheckbox("Open at Login", false)
	if st, err := app.Autostart.Status(); err == nil {
		login.SetChecked(st.Enabled)
	}
	login.OnClick(func(c *application.Context) {
		var err error
		if c.ClickedMenuItem().Checked() {
			err = app.Autostart.EnableWithOptions(autostart)
		} else {
			err = app.Autostart.Disable()
		}
		if err != nil {
			app.Dialog.Error().SetTitle("bacon").SetMessage(err.Error()).Show()
		}
	})
	menu.AddSeparator()
	var running atomic.Int64
	menu.Add("Quit bacon").OnClick(func(*application.Context) {
		quit := func() {
			quitting.Store(true)
			status.SetLabel("Stopping…")
			app.Quit()
		}
		if n := running.Load(); n > 0 {
			q := app.Dialog.Question().SetTitle("Quit bacon?").
				SetMessage(fmt.Sprintf("%d running %s will be stopped.", n, plural(int(n), "container", "containers")))
			q.AddButton("Quit").OnClick(quit)
			q.AddButton("Cancel").SetAsDefault()
			q.Show()
			return
		}
		quit()
	})
	tray.SetMenu(menu)
	tray.OnClick(show)

	fail := func(err error) {
		status.SetLabel("bacon serve is not running")
		window.ExecJS(fmt.Sprintf("document.getElementById('msg').textContent = %q", err.Error()))
	}
	go func() {
		var err error
		if exe, err = findBacon(); err != nil {
			fail(err)
			return
		}
		// bacon serve, unless one runs: then this one is kept for as long as
		// the app runs.
		if _, err := bacon(exe, "service", "start"); err != nil {
			fail(err)
			return
		}
		e, err := connect()
		if err != nil {
			fail(err)
			return
		}
		go e.hold(ctx)
		if url, err := bacon(exe, "ui", "--print"); err == nil {
			window.SetURL(url)
		} else {
			fail(err)
		}
		for ctx.Err() == nil {
			names, err := e.running()
			switch {
			case err != nil:
				status.SetLabel("bacon serve is not running")
			case len(names) == 0:
				status.SetLabel("No containers running")
			default:
				label := fmt.Sprintf("%d %s running", len(names), plural(len(names), "container", "containers"))
				status.SetLabel(label)
				tray.SetTooltip("bacon: " + strings.Join(names, ", "))
			}
			running.Store(int64(len(names)))
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}()

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
