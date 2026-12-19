package tray

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	watcherName      = "org.kde.StatusNotifierWatcher"
	watcherPath      = dbus.ObjectPath("/StatusNotifierWatcher")
	hostCheckTimeout = 500 * time.Millisecond
)

// HostChecker answers whether ProjectHub's tray icon can currently be shown.
// Every check uses its own private session-bus connection whose connect,
// authentication and calls share one deadline, so an unresponsive bus can
// never block the caller longer than the timeout, and godbus's shared
// connection (used by the Wails tray) is never touched or closed. At most one
// probe runs at a time; concurrent callers share its answer.
type HostChecker struct {
	timeout time.Duration
	connect func(context.Context) (*dbus.Conn, error)
	pid     uint32

	mu    sync.Mutex
	probe *hostProbe
}

type hostProbe struct {
	done      chan struct{}
	available bool
}

// NewHostChecker creates a HostChecker for the current session bus.
func NewHostChecker() *HostChecker {
	return &HostChecker{timeout: hostCheckTimeout, connect: connectSessionBus, pid: currentPID()}
}

func currentPID() uint32 {
	pid := os.Getpid()
	if pid < 0 || pid > int(^uint32(0)) {
		return 0
	}
	return uint32(pid)
}

// connectSessionBus opens a private connection bound to ctx: when ctx ends,
// godbus closes the connection, which interrupts a blocked authentication or
// Hello. It never starts a bus daemon.
func connectSessionBus(ctx context.Context) (*dbus.Conn, error) {
	conn, err := dbus.SessionBusPrivateNoAutoStartup(dbus.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	if err := conn.Auth(nil); err != nil {
		return nil, closeAfter(conn, err)
	}
	if err := conn.Hello(); err != nil {
		return nil, closeAfter(conn, err)
	}
	return conn, nil
}

// closeAfter closes conn after err and reports both errors.
func closeAfter(conn *dbus.Conn, err error) error {
	return errors.Join(err, conn.Close())
}

// Available reports whether the session has a StatusNotifierItem host that
// displays ProjectHub's icon. Stock GNOME has none; Ubuntu's default session
// provides one through the Ubuntu AppIndicators extension, KDE Plasma and
// most other desktops provide one natively. Any D-Bus failure or a missing
// answer within the timeout (or before ctx ends) is treated as "no tray", so
// callers fall back to behaviour that never leaves the application running
// invisibly.
func (c *HostChecker) Available(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	probe := c.startProbe(ctx)
	select {
	case <-probe.done:
		return probe.available
	case <-ctx.Done():
		return false
	}
}

// startProbe joins the running probe or starts one. The probe is bounded by
// its own deadline, independent of the caller that started it, so later
// callers can still use its answer.
func (c *HostChecker) startProbe(ctx context.Context) *hostProbe {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.probe != nil {
		return c.probe
	}
	probe := &hostProbe{done: make(chan struct{})}
	c.probe = probe
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	go func() {
		defer cancel()
		available := c.check(probeCtx)
		c.mu.Lock()
		c.probe = nil
		probe.available = available
		c.mu.Unlock()
		close(probe.done)
	}()
	return probe
}

func (c *HostChecker) check(ctx context.Context) bool {
	conn, err := c.connect(ctx)
	if err != nil {
		return false
	}
	available := hostAvailable(ctx, conn, c.pid)
	if err := conn.Close(); err != nil {
		return false
	}
	return available
}

// hostAvailable reports whether a watcher with a registered host exists and,
// when the watcher lists its items, whether one of them belongs to process
// pid. Watchers that do not expose RegisteredStatusNotifierItems are trusted
// on the host flag alone.
func hostAvailable(ctx context.Context, conn *dbus.Conn, pid uint32) bool {
	var owned bool
	err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, watcherName).Store(&owned)
	if err != nil || !owned {
		return false
	}
	watcher := conn.Object(watcherName, watcherPath)
	var registered dbus.Variant
	err = watcher.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, watcherName, "IsStatusNotifierHostRegistered").
		Store(&registered)
	if err != nil {
		return false
	}
	if value, ok := registered.Value().(bool); !ok || !value {
		return false
	}
	var items dbus.Variant
	err = watcher.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, watcherName, "RegisteredStatusNotifierItems").
		Store(&items)
	if err != nil {
		return ctx.Err() == nil
	}
	entries, ok := items.Value().([]string)
	if !ok {
		return true
	}
	return ownsItem(ctx, conn, entries, pid)
}

// ownsItem reports whether an entry of RegisteredStatusNotifierItems was
// registered by process pid. Watchers record an item as its bus name,
// optionally followed by its object path.
func ownsItem(ctx context.Context, conn *dbus.Conn, entries []string, pid uint32) bool {
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "/")
		if name == "" {
			continue
		}
		var owner uint32
		err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, name).Store(&owner)
		if err == nil && owner == pid {
			return true
		}
	}
	return false
}

// WatchHost calls onLost when the StatusNotifierWatcher disappears and does
// not come back within grace, so a window hidden to a tray that no longer
// exists can be shown again. It runs on its own private connection until ctx
// ends. A watcher that returns in time is used again (Wails re-registers the
// icon). If the bus connection itself is lost, onLost is called as well.
func WatchHost(ctx context.Context, grace time.Duration, onLost func()) error {
	// The connection lives as long as watchCtx; setting it up must finish
	// within hostCheckTimeout, otherwise watchCtx is cancelled, which closes
	// the connection and ends a blocked handshake.
	watchCtx, cancel := context.WithCancel(ctx)
	setupDone := make(chan struct{})
	expired := time.AfterFunc(hostCheckTimeout, func() {
		select {
		case <-setupDone:
		default:
			cancel()
		}
	})
	conn, err := setupWatch(watchCtx)
	close(setupDone)
	expired.Stop()
	if err == nil && watchCtx.Err() != nil {
		err = closeAfter(conn, fmt.Errorf("watch the tray host: %w", context.DeadlineExceeded))
	}
	if err != nil {
		cancel()
		return err
	}
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	go func() {
		defer cancel()
		watchHost(watchCtx, conn, signals, grace, onLost)
	}()
	return nil
}

func setupWatch(ctx context.Context) (*dbus.Conn, error) {
	conn, err := connectSessionBus(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.AddMatchSignalContext(ctx,
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, watcherName),
	); err != nil {
		return nil, closeAfter(conn, err)
	}
	return conn, nil
}

func watchHost(ctx context.Context, conn *dbus.Conn, signals <-chan *dbus.Signal, grace time.Duration, onLost func()) {
	// Closing the connection also closes signals.
	defer conn.Close() //nolint:errcheck // The watch is over; nothing can act on a close error.
	var lost <-chan time.Time
	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, lost = nil, nil
		}
	}
	defer stopTimer()
	for {
		select {
		case <-ctx.Done():
			return
		case <-lost:
			timer, lost = nil, nil
			onLost()
		case signal, ok := <-signals:
			if !ok {
				if ctx.Err() == nil {
					onLost()
				}
				return
			}
			newOwner, isOwnerChange := ownerChange(signal)
			switch {
			case !isOwnerChange:
			case newOwner == "":
				if timer == nil {
					timer = time.NewTimer(grace)
					lost = timer.C
				}
			default:
				stopTimer()
			}
		}
	}
}

// ownerChange extracts the new owner from a NameOwnerChanged signal for the
// watcher name.
func ownerChange(signal *dbus.Signal) (string, bool) {
	if signal == nil || signal.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(signal.Body) != 3 {
		return "", false
	}
	name, ok := signal.Body[0].(string)
	if !ok || name != watcherName {
		return "", false
	}
	newOwner, ok := signal.Body[2].(string)
	return newOwner, ok
}
