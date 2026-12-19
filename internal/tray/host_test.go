package tray

import (
	"bufio"
	"context"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

// privateBus starts an isolated session bus so tests never touch the
// developer's desktop session. It skips when dbus-daemon is not installed.
func privateBus(t *testing.T) string {
	t.Helper()
	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	//nolint:gosec // The test runs the dbus-daemon found on PATH with fixed arguments.
	cmd := exec.CommandContext(ctx, daemon, "--session", "--nofork", "--nopidfile", "--print-address=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Skipf("cannot start dbus-daemon: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	address, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read bus address: %v", err)
	}
	return strings.TrimSpace(address)
}

func connect(t *testing.T, address string) *dbus.Conn {
	t.Helper()
	conn, err := dbus.Connect(address)
	if err != nil {
		t.Fatalf("connect to private bus: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// exportWatcher publishes a minimal StatusNotifierWatcher on its own
// connection. items == nil leaves RegisteredStatusNotifierItems unimplemented,
// like watchers that only expose the host flag.
func exportWatcher(t *testing.T, address string, hostRegistered bool, items []string) *dbus.Conn {
	t.Helper()
	conn := connect(t, address)
	props := map[string]*prop.Prop{
		"IsStatusNotifierHostRegistered": {Value: hostRegistered, Emit: prop.EmitFalse},
	}
	if items != nil {
		props["RegisteredStatusNotifierItems"] = &prop.Prop{Value: items, Emit: prop.EmitFalse}
	}
	if _, err := prop.Export(conn, watcherPath, map[string]map[string]*prop.Prop{watcherName: props}); err != nil {
		t.Fatalf("export watcher properties: %v", err)
	}
	reply, err := conn.RequestName(watcherName, dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own %s: reply %v, err %v", watcherName, reply, err)
	}
	return conn
}

func TestHostAvailable(t *testing.T) {
	pid := currentPID()
	cases := []struct {
		name    string
		watcher bool
		host    bool
		// items: nil = property not implemented; "self" = an item registered by this process.
		items []string
		pid   uint32
		want  bool
	}{
		{"no watcher (stock GNOME)", false, false, nil, pid, false},
		{"watcher without host", true, false, nil, pid, false},
		{"watcher with host, no item list", true, true, nil, pid, true},
		{"own item registered", true, true, []string{"self"}, pid, true},
		{"own item registered by bus name", true, true, []string{"self-name"}, pid, true},
		{"no item registered", true, true, []string{}, pid, false},
		{"only items of other processes", true, true, []string{"self"}, pid + 1, false},
		{"items of vanished connections", true, true, []string{":1.9999/StatusNotifierItem", "/x"}, pid, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			address := privateBus(t)
			item := connect(t, address)
			items := tc.items
			if items != nil {
				items = make([]string, len(tc.items))
				for i, entry := range tc.items {
					switch entry {
					case "self":
						entry = item.Names()[0] + "/StatusNotifierItem"
					case "self-name":
						entry = item.Names()[0]
					}
					items[i] = entry
				}
			}
			if tc.watcher {
				exportWatcher(t, address, tc.host, items)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if got := hostAvailable(ctx, connect(t, address), tc.pid); got != tc.want {
				t.Errorf("hostAvailable() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHostCheckerUsesPrivateConnection runs the production connection path
// against an isolated bus selected through DBUS_SESSION_BUS_ADDRESS.
func TestHostCheckerUsesPrivateConnection(t *testing.T) {
	address := privateBus(t)
	item := connect(t, address)
	exportWatcher(t, address, true, []string{item.Names()[0] + "/StatusNotifierItem"})
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)

	if !NewHostChecker().Available(t.Context()) {
		t.Fatal("Available() = false, want true for a registered own item")
	}
}

// hangingBus accepts connections and never answers, like a session bus that
// stopped responding. It reports how many connections it accepted.
func hangingBus(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bus")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var accepted atomic.Int32
	var conns []net.Conn
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Errorf("close listener: %v", err)
		}
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			if err := conn.Close(); err != nil {
				t.Errorf("close connection: %v", err)
			}
		}
	})
	return "unix:path=" + path, &accepted
}

// TestHostCheckerBoundsUnresponsiveBus covers D08: connecting, authenticating
// and the calls share the deadline, concurrent callers share one probe, and
// the probe ends (its connection closed) instead of staying blocked.
func TestHostCheckerBoundsUnresponsiveBus(t *testing.T) {
	address, accepted := hangingBus(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	checker := NewHostChecker()
	checker.timeout = 100 * time.Millisecond

	start := time.Now()
	var wg sync.WaitGroup
	results := make([]bool, 5)
	for i := range results {
		wg.Go(func() { results[i] = checker.Available(t.Context()) })
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Available() took %v on an unresponsive bus", elapsed)
	}
	for i, got := range results {
		if got {
			t.Fatalf("Available()[%d] = true on an unresponsive bus", i)
		}
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("concurrent checks opened %d connections, want 1 shared probe", n)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		checker.mu.Lock()
		running := checker.probe != nil
		checker.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe still running after its deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHostCheckerRespectsCallerContext(t *testing.T) {
	address, _ := hangingBus(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if NewHostChecker().Available(ctx) {
		t.Fatal("Available() = true for a cancelled context")
	}
}

func TestHostCheckerWithoutBus(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "missing"))
	if NewHostChecker().Available(t.Context()) {
		t.Fatal("Available() = true without a session bus")
	}
}

// TestWatchHost covers R10: losing the watcher for longer than the grace
// period reports the loss; a watcher that returns in time does not.
func TestWatchHost(t *testing.T) {
	const grace = 150 * time.Millisecond
	t.Run("lost", func(t *testing.T) {
		address := privateBus(t)
		watcher := exportWatcher(t, address, true, nil)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
		lost := make(chan struct{}, 4)
		if err := WatchHost(t.Context(), grace, func() { lost <- struct{}{} }); err != nil {
			t.Fatalf("WatchHost() error = %v", err)
		}
		releaseWatcher(t, watcher)
		select {
		case <-lost:
		case <-time.After(3 * time.Second):
			t.Fatal("onLost was not called after the watcher disappeared")
		}
	})
	t.Run("restored within grace", func(t *testing.T) {
		address := privateBus(t)
		watcher := exportWatcher(t, address, true, nil)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
		lost := make(chan struct{}, 4)
		if err := WatchHost(t.Context(), grace, func() { lost <- struct{}{} }); err != nil {
			t.Fatalf("WatchHost() error = %v", err)
		}
		releaseWatcher(t, watcher)
		reply, err := watcher.RequestName(watcherName, dbus.NameFlagDoNotQueue)
		if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			t.Fatalf("own %s again: reply %v, err %v", watcherName, reply, err)
		}
		select {
		case <-lost:
			t.Fatal("onLost was called although the watcher came back")
		case <-time.After(4 * grace):
		}
	})
	t.Run("stops with context", func(t *testing.T) {
		address := privateBus(t)
		watcher := exportWatcher(t, address, true, nil)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
		ctx, cancel := context.WithCancel(t.Context())
		lost := make(chan struct{}, 4)
		if err := WatchHost(ctx, grace, func() { lost <- struct{}{} }); err != nil {
			t.Fatalf("WatchHost() error = %v", err)
		}
		cancel()
		time.Sleep(50 * time.Millisecond)
		releaseWatcher(t, watcher)
		select {
		case <-lost:
			t.Fatal("onLost was called after the watch ended")
		case <-time.After(4 * grace):
		}
	})
}

func releaseWatcher(t *testing.T, conn *dbus.Conn) {
	t.Helper()
	if _, err := conn.ReleaseName(watcherName); err != nil {
		t.Fatalf("release %s: %v", watcherName, err)
	}
}

// TestWatchHostBoundsUnresponsiveBus covers the watch setup on a bus that
// accepts the connection but never answers: it fails within the timeout
// instead of blocking the caller.
func TestWatchHostBoundsUnresponsiveBus(t *testing.T) {
	address, _ := hangingBus(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	start := time.Now()
	err := WatchHost(t.Context(), time.Second, func() { t.Error("onLost called") })
	if err == nil {
		t.Fatal("WatchHost() succeeded on an unresponsive bus")
	}
	if elapsed := time.Since(start); elapsed > hostCheckTimeout+time.Second {
		t.Fatalf("WatchHost() took %v", elapsed)
	}
}
