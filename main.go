// Package main boots the ProjectHub Wails 3 desktop application and registers
// backend services exposed to the Vue frontend.
package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/semelyanov86/ProjectHub/internal/app"
	"github.com/semelyanov86/ProjectHub/internal/config"
	"github.com/semelyanov86/ProjectHub/internal/desktop"
	"github.com/semelyanov86/ProjectHub/internal/git"
	"github.com/semelyanov86/ProjectHub/internal/launcher"
	"github.com/semelyanov86/ProjectHub/internal/process"
	"github.com/semelyanov86/ProjectHub/internal/project"
	"github.com/semelyanov86/ProjectHub/internal/tray"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/appicon.png
var appIcon []byte

//go:embed build/icons/tray.png
var trayIcon []byte

// versionFile is the single source of the application version.
//
//go:embed VERSION
var versionFile string

const (
	applicationID       = "io.github.semelyanov86.projecthub"
	gitConcurrency      = 4
	gitInspectTimeout   = 3 * time.Second
	mainWindowName      = "main"
	mainWindowMinWidth  = 380
	mainWindowMinHeight = 480
	// dropShutdownTimeout bounds how long quitting waits for a drop that is
	// being processed.
	dropShutdownTimeout = 2 * time.Second
	// trayLossGrace is how long the tray host may be gone (for example while
	// GNOME Shell restarts or an extension is reloaded) before a window hidden
	// to the tray is shown again.
	trayLossGrace = 30 * time.Second
)

func main() {
	version := strings.TrimSpace(versionFile)
	if handled := handleCommandLine(os.Args[1:], version); handled {
		return
	}
	run(version)
}

// handleCommandLine answers --version and --help without starting the GUI,
// so both work without a display (for example in package checks).
func handleCommandLine(args []string, version string) bool {
	for _, arg := range args {
		switch arg {
		case "--version", "-v":
			fmt.Printf("ProjectHub %s\n", version)
			return true
		case "--help", "-h":
			fmt.Printf(`ProjectHub %s — manage and open development projects

Usage: projecthub [--version] [--help]

Starting ProjectHub while it is already running focuses the existing window.
Settings and the project catalog are stored in $XDG_CONFIG_HOME/projecthub
(default ~/.config/projecthub).
`, version)
			return true
		}
	}
	return false
}

func run(version string) {
	logs := newLogger(os.LookupEnv)
	configStore, err := config.NewStore("")
	if err != nil {
		log.Fatal(logs.message("failed to initialize configuration store", err))
	}

	initialSettings := loadInitialSettings(configStore, logs)
	catalog := project.NewCatalog(configStore, launcher.ValidateProjectDir)
	desktopService := newDesktopService(configStore, catalog)
	trayHost := tray.NewHostChecker()

	// The window is published once the application has started; callbacks
	// that run earlier (a second launch) are carried out at that point.
	mainWindow := newWindowHandle(func(window *application.WebviewWindow) {
		if window.IsMinimised() {
			window.UnMinimise()
		}
		window.Show()
		window.Focus()
	})
	// quitting is set once ProjectHub is shutting down, so the close hook no
	// longer turns window closes into "hide to tray".
	var quitting atomic.Bool

	configService := config.NewServiceWithHook(configStore, func(saved config.Settings) {
		mainWindow.With(func(window *application.WebviewWindow) {
			window.SetAlwaysOnTop(saved.Window.AlwaysOnTop)
		})
	})

	wailsApp := application.New(application.Options{
		Name:        "ProjectHub",
		Description: "Manage and open development projects",
		Icon:        appIcon,
		Services: []application.Service{
			application.NewService(app.NewService(app.Options{
				Version:       version,
				ConfigDir:     configStore.Dir(),
				TrayAvailable: trayHost.Available,
			})),
			application.NewService(configService),
			application.NewService(desktopService),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Linux: application.LinuxOptions{
			ProgramName:   "projecthub",
			ApplicationID: applicationID,
		},
		// A second launch focuses the running window (also when it is hidden
		// in the tray) instead of starting another process that could race on
		// projects.json; the running instance keeps its state. The listener
		// starts before the window exists, so the request goes through the
		// window handle.
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: applicationID,
			OnSecondInstanceLaunch: func(_ application.SecondInstanceData) {
				mainWindow.Show()
			},
		},
	})

	window := newMainWindow(wailsApp, initialSettings)

	// Writes that replaced a file but could not be confirmed on disk are
	// reported as successful; the user is told the change may not survive a
	// crash.
	configStore.OnDurabilityWarning(func(err error) {
		logs.Warn("configuration change not confirmed on disk", err)
		wailsApp.Event.Emit(desktop.EventNotice, desktop.Notice{
			Level:  desktop.NoticeWarning,
			Title:  "Change saved, but not confirmed on disk",
			Detail: "The change may be lost after a crash or power failure. Check free space and permissions of the configuration folder.",
		})
	})

	quit := func() {
		quitting.Store(true)
		wailsApp.Quit()
	}
	systemTray := tray.New(wailsApp, trayIcon, catalog.List, tray.Actions{
		ShowWindow: mainWindow.Show,
		OpenSettings: func() {
			mainWindow.Show()
			wailsApp.Event.Emit(desktop.EventOpenSettings)
		},
		OpenProject: func(id string) {
			openFromTray(wailsApp, desktopService, catalog, mainWindow.Show, id)
		},
		Quit: quit,
	})
	configStore.OnProjectsChanged(systemTray.Refresh)
	systemTray.Start(wailsApp.Context())

	installDropHandler(wailsApp, window, desktopService, &quitting)
	installCloseHook(wailsApp, window, configStore, trayHost, &quitting, logs)

	wailsApp.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		mainWindow.Publish(window)
		go watchTrayHost(wailsApp, window, &quitting, logs)
	})

	if err := wailsApp.Run(); err != nil {
		log.Fatal(err)
	}
}

func newMainWindow(wailsApp *application.App, settings config.Settings) *application.WebviewWindow {
	width, height := config.ResolveInitialWindowSize(settings)
	return wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:           mainWindowName,
		Title:          "ProjectHub",
		Width:          width,
		Height:         height,
		MinWidth:       mainWindowMinWidth,
		MinHeight:      mainWindowMinHeight,
		AlwaysOnTop:    settings.Window.AlwaysOnTop,
		EnableFileDrop: true,
		BackgroundColour: application.NewRGB(
			15,
			17,
			23,
		),
		Linux: application.LinuxWindow{
			Icon:             appIcon,
			WebviewGpuPolicy: application.WebviewGpuPolicyOnDemand,
		},
		URL: "/",
	})
}

// installDropHandler validates native drops in Go; the frontend only receives
// the result. Drops are ignored once ProjectHub quits: the application
// context is cancelled before shutdown tasks run, so a drop that is still
// validating stops before its catalog transaction, and one that already
// writes gets a moment to finish.
func installDropHandler(
	wailsApp *application.App,
	window *application.WebviewWindow,
	service *desktop.Service,
	quitting *atomic.Bool,
) {
	drops := desktop.NewDropHandler(service, func(result desktop.DropResult) {
		wailsApp.Event.Emit(desktop.EventProjectsDropped, result)
	})
	window.OnWindowEvent(events.Common.WindowFilesDropped, func(event *application.WindowEvent) {
		if wailsApp.Context().Err() != nil {
			return
		}
		files := event.Context().DroppedFiles()
		go drops.Handle(wailsApp.Context(), files)
	})
	wailsApp.OnShutdown(func() {
		quitting.Store(true)
		if !drops.Shutdown(dropShutdownTimeout) {
			log.Print("warning: quitting while a drop is still being processed")
		}
	})
}

// watchTrayHost shows a window hidden to the tray again when the tray host
// disappears for longer than trayLossGrace (for example when the desktop's
// AppIndicator extension is disabled), so ProjectHub never stays running
// without any visible way to reach it.
func watchTrayHost(wailsApp *application.App, window *application.WebviewWindow, quitting *atomic.Bool, logs logger) {
	err := tray.WatchHost(wailsApp.Context(), trayLossGrace, func() {
		if quitting.Load() || wailsApp.Context().Err() != nil || window.IsVisible() {
			return
		}
		window.Show()
		window.Focus()
	})
	if err != nil {
		logs.Warn("cannot watch the tray host", err)
	}
}

// loadInitialSettings creates the configuration on first launch and loads the
// settings needed before the window exists. Existing files are never touched:
// unreadable settings are reported and the window starts with defaults.
func loadInitialSettings(store *config.Store, logs logger) config.Settings {
	if err := store.EnsureFiles(); err != nil {
		logs.Warn("failed to create default configuration", err)
	}
	settings, err := store.LoadSettings()
	if err != nil {
		logs.Warn("failed to load settings; using default window geometry", err)
		return config.DefaultSettings()
	}
	return settings
}

func newDesktopService(store *config.Store, catalog *project.Catalog) *desktop.Service {
	runner := process.NewOSRunner()
	return desktop.NewService(desktop.Deps{
		Catalog:     catalog,
		Settings:    store,
		Transfer:    store,
		Launcher:    launcher.New(runner, launcher.NewResolver()),
		Inspector:   git.NewInspector(runner, nil, gitConcurrency, gitInspectTimeout),
		Dialogs:     desktop.WailsDialogs{},
		ValidateDir: launcher.ValidateProjectDir,
	})
}

// installCloseHook saves the window size and decides what closing the window
// does. RegisterHook runs before Wails's internal WindowClosing listener
// destroys the window, so Size() still returns the live dimensions and the
// close can be cancelled to hide the window to the tray. While ProjectHub is
// quitting (tray Quit, session logout) every close goes through.
func installCloseHook(
	wailsApp *application.App,
	window *application.WebviewWindow,
	store *config.Store,
	trayHost *tray.HostChecker,
	quitting *atomic.Bool,
	logs logger,
) {
	window.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		if window.IsVisible() {
			width, height := window.Size()
			if err := store.SaveWindowSize(width, height); err != nil {
				logs.Warn("failed to save window size", err)
			}
		}
		ctx := wailsApp.Context()
		hide := hideOnClose(quitting.Load() || ctx.Err() != nil, store.LoadSettings, func() bool {
			return trayHost.Available(ctx)
		})
		if hide {
			event.Cancel()
			window.Hide()
		}
	})
}

// openFromTray opens a recent project in its effective editor. Failures bring
// the window forward with an error notification, because the tray menu has
// no other way to report them.
func openFromTray(
	wailsApp *application.App,
	service *desktop.Service,
	catalog *project.Catalog,
	showWindow func(),
	id string,
) {
	ctx, cancel := context.WithTimeout(wailsApp.Context(), 30*time.Second)
	defer cancel()
	result, err := service.OpenProjectDefault(ctx, id)
	if err != nil {
		title := "Could not open project"
		if p, getErr := catalog.Get(id); getErr == nil {
			title = "Could not open " + p.Name
		}
		showWindow()
		wailsApp.Event.Emit(desktop.EventNotice, desktop.Notice{
			Level:  desktop.NoticeError,
			Title:  title,
			Detail: err.Error(),
		})
		return
	}
	if result.Warning != "" {
		// A hidden window would let the warning toast expire unseen.
		showWindow()
		wailsApp.Event.Emit(desktop.EventNotice, desktop.Notice{
			Level:  desktop.NoticeWarning,
			Title:  "Opened " + result.Project.Name,
			Detail: result.Warning,
		})
	}
	wailsApp.Event.Emit(desktop.EventProjectsChanged)
}
