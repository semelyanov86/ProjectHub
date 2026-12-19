package main

import (
	"log"
	"sync"

	"github.com/semelyanov86/ProjectHub/internal/config"
	"github.com/semelyanov86/ProjectHub/internal/tray"
)

// debugEnv enables detailed log messages (with paths and rejected values)
// when set to 1.
const debugEnv = "PROJECTHUB_DEBUG"

// windowHandle publishes the main window to callbacks that can run before the
// window exists or before the application has started, such as a second
// launch reported by the single-instance listener. A show request that
// arrives early is remembered and carried out once the window is published.
type windowHandle[W any] struct {
	show func(W)

	mu          sync.Mutex
	window      W
	ready       bool
	showPending bool
}

func newWindowHandle[W any](show func(W)) *windowHandle[W] {
	return &windowHandle[W]{show: show}
}

// Show brings the window forward, or does so as soon as it is published.
func (h *windowHandle[W]) Show() {
	h.mu.Lock()
	if !h.ready {
		h.showPending = true
		h.mu.Unlock()
		return
	}
	window := h.window
	h.mu.Unlock()
	h.show(window)
}

// Publish makes the window available and carries out an early show request.
func (h *windowHandle[W]) Publish(window W) {
	h.mu.Lock()
	h.window, h.ready = window, true
	pending := h.showPending
	h.showPending = false
	h.mu.Unlock()
	if pending {
		h.show(window)
	}
}

// With runs fn with the window once it is published; earlier calls do nothing.
func (h *windowHandle[W]) With(fn func(W)) {
	h.mu.Lock()
	window, ready := h.window, h.ready
	h.mu.Unlock()
	if ready {
		fn(window)
	}
}

// hideOnClose decides whether closing the main window hides it to the tray
// instead of quitting. Nothing is hidden while ProjectHub quits. The tray
// check (bounded D-Bus calls) runs only for the "tray" close behaviour;
// unreadable settings fall back to the default behaviour.
func hideOnClose(quitting bool, settings func() (config.Settings, error), trayAvailable func() bool) bool {
	if quitting {
		return false
	}
	behavior := config.DefaultSettings().CloseBehavior
	if current, err := settings(); err == nil {
		behavior = current.CloseBehavior
	}
	return behavior == config.CloseBehaviorTray && tray.HideOnClose(behavior, trayAvailable())
}

// logger writes warnings without file paths or configuration values unless
// detailed diagnostics were requested with PROJECTHUB_DEBUG=1.
type logger struct {
	debug  bool
	printf func(format string, args ...any)
}

func newLogger(lookupEnv func(string) (string, bool)) logger {
	value, _ := lookupEnv(debugEnv)
	return logger{debug: value == "1", printf: log.Printf}
}

// Warn logs a warning about a failed action.
func (l logger) Warn(action string, err error) {
	l.printf("warning: %s", l.message(action, err))
}

func (l logger) message(action string, err error) string {
	if l.debug {
		return action + ": " + err.Error()
	}
	return action + ": " + config.Diagnostic(err) + " (set " + debugEnv + "=1 for details)"
}
