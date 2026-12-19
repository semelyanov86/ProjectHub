package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/semelyanov86/ProjectHub/internal/config"
)

type fakeWindow struct{ shows atomic.Int32 }

func TestWindowHandleCarriesOutEarlyShow(t *testing.T) {
	handle := newWindowHandle(func(w *fakeWindow) { w.shows.Add(1) })
	// A second launch reported before the window exists must not be lost.
	handle.Show()
	handle.Show()
	window := &fakeWindow{}
	handle.Publish(window)
	if got := window.shows.Load(); got != 1 {
		t.Fatalf("shows after publish = %d, want 1 (pending requests coalesce)", got)
	}
	handle.Show()
	if got := window.shows.Load(); got != 2 {
		t.Fatalf("shows after ready = %d, want 2", got)
	}
}

func TestWindowHandleWithBeforePublish(t *testing.T) {
	handle := newWindowHandle(func(*fakeWindow) {})
	called := false
	handle.With(func(*fakeWindow) { called = true })
	if called {
		t.Fatal("With ran before the window was published")
	}
	handle.Publish(&fakeWindow{})
	handle.With(func(*fakeWindow) { called = true })
	if !called {
		t.Fatal("With did not run after publish")
	}
}

// TestWindowHandleConcurrentPublish runs early show requests concurrently
// with publishing, as the single-instance listener does; -race checks the
// handle, and the request may never be lost.
func TestWindowHandleConcurrentPublish(t *testing.T) {
	for range 50 {
		handle := newWindowHandle(func(w *fakeWindow) { w.shows.Add(1) })
		window := &fakeWindow{}
		var wg sync.WaitGroup
		wg.Go(handle.Show)
		wg.Go(func() { handle.Publish(window) })
		wg.Wait()
		if window.shows.Load() != 1 {
			t.Fatalf("shows = %d, want exactly 1", window.shows.Load())
		}
	}
}

func TestHideOnClose(t *testing.T) {
	withBehavior := func(behavior config.CloseBehavior) func() (config.Settings, error) {
		return func() (config.Settings, error) {
			settings := config.DefaultSettings()
			settings.CloseBehavior = behavior
			return settings, nil
		}
	}
	unreadable := func() (config.Settings, error) { return config.Settings{}, config.ErrCorruptedConfig }
	cases := []struct {
		name       string
		quitting   bool
		settings   func() (config.Settings, error)
		tray       bool
		want       bool
		wantProbed bool
	}{
		{"tray with host", false, withBehavior(config.CloseBehaviorTray), true, true, true},
		{"tray without host", false, withBehavior(config.CloseBehaviorTray), false, false, true},
		{"quit behaviour skips the probe", false, withBehavior(config.CloseBehaviorQuit), true, false, false},
		{"quitting never hides", true, withBehavior(config.CloseBehaviorTray), true, false, false},
		{"unreadable settings use the default", false, unreadable, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probed := false
			got := hideOnClose(tc.quitting, tc.settings, func() bool {
				probed = true
				return tc.tray
			})
			if got != tc.want || probed != tc.wantProbed {
				t.Fatalf("hideOnClose() = %v (probed %v), want %v (probed %v)", got, probed, tc.want, tc.wantProbed)
			}
		})
	}
}

// TestLoggerHidesPathsAndValues covers R03: by default warnings name the
// failure kind and the OS error, never paths or rejected setting values.
func TestLoggerHidesPathsAndValues(t *testing.T) {
	const privatePath = "/home/alice-private/.config/projecthub/settings.json"
	const rejectedValue = "my-private-terminal --flag=abc123"
	pathErr := &os.PathError{Op: "open", Path: privatePath, Err: errPermission}
	errs := []error{
		fmt.Errorf("refusing to persist window size over unreadable settings: %w", pathErr),
		fmt.Errorf("%w: %s: customTerminal %q is invalid", config.ErrInvalidConfig, privatePath, rejectedValue),
		fmt.Errorf("%w: %s: unexpected end of JSON input", config.ErrCorruptedConfig, privatePath),
	}
	for _, err := range errs {
		var lines []string
		logs := logger{printf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
		logs.Warn("failed to save window size", err)
		out := strings.Join(lines, "\n")
		if strings.Contains(out, "alice-private") || strings.Contains(out, "abc123") || strings.Contains(out, "my-private-terminal") {
			t.Fatalf("log exposes private data: %q", out)
		}
		if !strings.Contains(out, "failed to save window size") {
			t.Fatalf("log misses the action: %q", out)
		}
	}

	var lines []string
	debug := logger{debug: true, printf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
	debug.Warn("failed", pathErr)
	if !strings.Contains(strings.Join(lines, ""), privatePath) {
		t.Fatalf("debug log should keep details: %q", lines)
	}
}

func TestNewLoggerDebugSwitch(t *testing.T) {
	env := func(value string, ok bool) func(string) (string, bool) {
		return func(key string) (string, bool) {
			if key != debugEnv {
				return "", false
			}
			return value, ok
		}
	}
	if newLogger(env("", false)).debug || newLogger(env("0", true)).debug {
		t.Fatal("debug enabled without PROJECTHUB_DEBUG=1")
	}
	if !newLogger(env("1", true)).debug {
		t.Fatal("PROJECTHUB_DEBUG=1 did not enable debug logs")
	}
}

var errPermission = errors.New("permission denied")
