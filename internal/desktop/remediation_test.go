package desktop

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/config"
	"github.com/semelyanov86/ProjectHub/internal/launcher"
	"github.com/semelyanov86/ProjectHub/internal/project"
)

func confirmedReplace(token string) ImportRequest {
	return ImportRequest{Token: token, Mode: ImportReplace, ReplaceConfirmed: true}
}

func assertNoBackupFiles(t *testing.T, store *config.Store) {
	t.Helper()
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), config.ProjectsFileName+".bak-") {
			t.Fatalf("unexpected backup %s", entry.Name())
		}
	}
}

// TestReplaceAfterCatalogChangedNeedsNewConfirmation covers D01: the catalog
// changed after the preview, so the confirmed replace is not applied; a new
// preview of the same file is returned and must be confirmed again.
func TestReplaceAfterCatalogChangedNeedsNewConfirmation(t *testing.T) {
	f := newImportFixture(t)
	preview := prepareTestImport(t, f.Service)
	added := addTestProject(t, f.Service, projectDirectory(t, "added after preview"))
	before := readTestFile(t, f.store.ProjectsPath())

	fresh := applyStaleReplace(t, f, preview.Token, before)
	if fresh.Token == preview.Token || fresh.Current != preview.Current+1 || fresh.Eligible != 2 {
		t.Fatalf("new preview = %+v, want a new token and the current catalog size", fresh)
	}
	if _, err := f.ApplyImport(t.Context(), confirmedReplace(preview.Token)); !errors.Is(err, ErrImportExpired) {
		t.Fatalf("old token error = %v, want ErrImportExpired", err)
	}

	report, err := f.ApplyImport(t.Context(), confirmedReplace(fresh.Token))
	if err != nil || report.Stale || report.Added != 2 || report.BackupPath == "" {
		t.Fatalf("confirmed fresh replace = %+v, %v", report, err)
	}
	if !bytes.Equal(before, readTestFile(t, report.BackupPath)) {
		t.Fatal("backup does not contain the catalog with the project added after the first preview")
	}
	if _, err := f.deps.Catalog.Get(added.ID); !errors.Is(err, project.ErrProjectNotFound) {
		t.Fatalf("project added after the preview: %v (the new preview showed it would be replaced)", err)
	}
}

// applyStaleReplace applies a confirmed replace that must be refused as
// stale without touching the catalog (before) or writing a backup, and
// returns the new preview.
func applyStaleReplace(t *testing.T, f *importFixture, token string, before []byte) *ImportPreview {
	t.Helper()
	report, err := f.ApplyImport(t.Context(), confirmedReplace(token))
	if err != nil {
		t.Fatalf("ApplyImport() error = %v", err)
	}
	if !report.Stale || report.Preview == nil || report.Added != 0 || report.BackupPath != "" || report.Preview.Token == "" {
		t.Fatalf("report = %+v, want a stale replace with a new preview", report)
	}
	if !bytes.Equal(before, readTestFile(t, f.store.ProjectsPath())) {
		t.Fatal("a stale replace modified the catalog")
	}
	assertNoBackupFiles(t, f.store)
	return report.Preview
}

// TestReplaceAfterDirectoriesVanishedNeedsNewConfirmation reproduces the
// audit scenario: after a "2 → 2" preview a project is added and both
// eligible import directories disappear. Previously the catalog was emptied.
func TestReplaceAfterDirectoriesVanishedNeedsNewConfirmation(t *testing.T) {
	f := newImportFixture(t)
	preview := prepareTestImport(t, f.Service)
	addTestProject(t, f.Service, projectDirectory(t, "third"))
	for _, p := range f.imported[:2] {
		if err := os.Rename(p.Path, p.Path+"-renamed"); err != nil {
			t.Fatal(err)
		}
	}
	before := readTestFile(t, f.store.ProjectsPath())

	fresh := applyStaleReplace(t, f, preview.Token, before)
	if fresh.Eligible != 0 || fresh.Current != 3 {
		t.Fatalf("new preview = %+v, want 0 eligible of 3 current", fresh)
	}
}

// TestReplaceWhenOnlyDirectoriesChanged covers a directory that appeared
// after the preview without any catalog change: the eligible set differs, so
// replacing needs a new confirmation too.
func TestReplaceWhenOnlyDirectoriesChanged(t *testing.T) {
	f := newImportFixture(t)
	preview := prepareTestImport(t, f.Service)
	if err := os.Mkdir(f.imported[2].Path, 0o700); err != nil {
		t.Fatal(err)
	}
	report, err := f.ApplyImport(t.Context(), confirmedReplace(preview.Token))
	if err != nil || !report.Stale || report.Preview.Eligible != 3 {
		t.Fatalf("ApplyImport() = %+v, %v; want a stale replace with 3 eligible", report, err)
	}
}

// TestApplyImportCancelled keeps the preview when the request is cancelled
// before anything was written.
func TestApplyImportCancelled(t *testing.T) {
	f := newImportFixture(t)
	preview := prepareTestImport(t, f.Service)
	before := readTestFile(t, f.store.ProjectsPath())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.ApplyImport(ctx, confirmedReplace(preview.Token)); !errors.Is(err, context.Canceled) {
		t.Fatalf("ApplyImport(cancelled) error = %v", err)
	}
	if !bytes.Equal(before, readTestFile(t, f.store.ProjectsPath())) {
		t.Fatal("a cancelled import changed the catalog")
	}
	if _, err := f.ApplyImport(t.Context(), ImportRequest{Token: preview.Token, Mode: ImportMerge}); err != nil {
		t.Fatalf("token lost after cancellation: %v", err)
	}
}

func pendingImportHeld(s *Service) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != nil
}

// TestExpiredPreviewIsReleased covers D15: an expired preview is dropped from
// memory by its timer, and an apply that finds it expired drops it at once.
func TestExpiredPreviewIsReleased(t *testing.T) {
	t.Run("timer", func(t *testing.T) {
		f := newImportFixture(t)
		f.previewLifetime = 20 * time.Millisecond
		prepareTestImport(t, f.Service)
		deadline := time.Now().Add(2 * time.Second)
		for pendingImportHeld(f.Service) {
			if time.Now().After(deadline) {
				t.Fatal("expired preview is still held")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	t.Run("apply", func(t *testing.T) {
		f := newImportFixture(t)
		preview := prepareTestImport(t, f.Service)
		future := f.now().Add(importPreviewLifetime + time.Second)
		f.now = func() time.Time { return future }
		if _, err := f.ApplyImport(t.Context(), ImportRequest{Token: "wrong", Mode: ImportMerge}); !errors.Is(err, ErrImportExpired) {
			t.Fatalf("ApplyImport() error = %v", err)
		}
		if pendingImportHeld(f.Service) {
			t.Fatal("expired preview kept after an apply attempt")
		}
		if _, err := f.ApplyImport(t.Context(), ImportRequest{Token: preview.Token, Mode: ImportMerge}); !errors.Is(err, ErrImportExpired) {
			t.Fatalf("ApplyImport() error = %v", err)
		}
	})
	t.Run("newer preview keeps its own timer", func(t *testing.T) {
		f := newImportFixture(t)
		first := prepareTestImport(t, f.Service)
		second := prepareTestImport(t, f.Service)
		f.expirePending(first.Token)
		if !pendingImportHeld(f.Service) {
			t.Fatal("the timer of a replaced preview dropped the newer one")
		}
		if _, err := f.ApplyImport(t.Context(), ImportRequest{Token: second.Token, Mode: ImportMerge}); err != nil {
			t.Fatalf("newer preview: %v", err)
		}
	})
}

// TestDropIgnoredAfterCancellation covers D07: a drop that arrives or is
// processed after the application context ended adds nothing and emits
// nothing.
func TestDropIgnoredAfterCancellation(t *testing.T) {
	h := newTestService(t)
	paths := []string{projectDirectory(t, "one"), projectDirectory(t, "two")}
	results := []DropResult{}
	handler := NewDropHandler(h.Service, func(result DropResult) { results = append(results, result) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	handler.Handle(ctx, paths)
	handler.Handle(ctx, paths[:1])
	if len(results) != 0 {
		t.Fatalf("cancelled drop emitted %+v", results)
	}
	if projects := listTestProjects(t, h.Service); len(projects) != 0 {
		t.Fatalf("cancelled drop added %+v", projects)
	}
}

// TestDropCancelledWhileValidating cancels the context while the directories
// are validated; the transaction is not started.
func TestDropCancelledWhileValidating(t *testing.T) {
	h := newTestService(t)
	ctx, cancel := context.WithCancel(t.Context())
	paths := []string{projectDirectory(t, "one"), projectDirectory(t, "two")}
	validate := h.deps.ValidateDir
	catalog := project.NewCatalog(h.store, func(path string) (string, error) {
		cancel() // ProjectHub quits while the first directory is checked.
		return validate(path)
	})
	results := []DropResult{}
	h.deps.Catalog = catalog
	handler := NewDropHandler(h.Service, func(result DropResult) { results = append(results, result) })
	handler.Handle(ctx, paths)
	if len(results) != 0 {
		t.Fatalf("drop cancelled during validation emitted %+v", results)
	}
	if projects := listTestProjects(t, h.Service); len(projects) != 0 {
		t.Fatalf("drop cancelled during validation added %+v", projects)
	}
}

func TestDropShutdownWaitsForRunningDrop(t *testing.T) {
	h := newTestService(t)
	entered, release := make(chan struct{}), make(chan struct{})
	validate := h.deps.ValidateDir
	h.deps.Catalog = project.NewCatalog(h.store, func(path string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return validate(path)
	})
	var emitted atomic.Int32
	handler := NewDropHandler(h.Service, func(DropResult) { emitted.Add(1) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.Handle(t.Context(), []string{projectDirectory(t, "one"), projectDirectory(t, "two")})
	}()
	<-entered
	if handler.Shutdown(30 * time.Millisecond) {
		t.Fatal("Shutdown() reported idle while a drop was running")
	}
	close(release)
	<-done
	if !handler.Shutdown(time.Second) {
		t.Fatal("Shutdown() did not finish after the drop completed")
	}
	before := emitted.Load()
	handler.Handle(t.Context(), []string{projectDirectory(t, "late"), projectDirectory(t, "later")})
	if projects := listTestProjects(t, h.Service); len(projects) != 2 {
		t.Fatalf("projects = %+v, want only the first drop", projects)
	}
	if emitted.Load() != before+1 {
		t.Fatal("a drop after shutdown was not rejected")
	}
}

// TestDirectoryCheckerBoundsBlockedChecks covers D09: repeated requests while
// checks hang never run more checks than the limit, requests for the same
// path share one check, and every check ends once the filesystem answers.
func TestDirectoryCheckerBoundsBlockedChecks(t *testing.T) {
	const limit = 4
	release := make(chan struct{})
	var active, peak, calls atomic.Int32
	checker := newDirectoryChecker(func(string) DirectoryState {
		calls.Add(1)
		raiseTo(&peak, active.Add(1))
		<-release
		active.Add(-1)
		return DirectoryPresent
	}, limit)

	paths := make([]string, 24)
	for i := range paths {
		paths[i] = "/mnt/stale/" + string(rune('a'+i))
	}
	for range 4 {
		assertStates(t, checker.States(t.Context(), paths, 15*time.Millisecond), DirectoryInaccessible)
	}
	if got := calls.Load(); got != limit || active.Load() > limit {
		t.Fatalf("%d checks started (%d running) for blocked paths, want %d (repeated requests share them)",
			got, active.Load(), limit)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for active.Load() != 0 || len(checker.slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("checks did not finish: active %d, slots %d", active.Load(), len(checker.slots))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if peak.Load() > limit {
		t.Fatalf("peak %d checks, want at most %d", peak.Load(), limit)
	}
	assertStates(t, checker.States(t.Context(), paths, time.Second), DirectoryPresent)
}

// raiseTo records n as the new maximum of peak.
func raiseTo(peak *atomic.Int32, n int32) {
	for {
		old := peak.Load()
		if n <= old || peak.CompareAndSwap(old, n) {
			return
		}
	}
}

func assertStates(t *testing.T, states []DirectoryState, want DirectoryState) {
	t.Helper()
	for i, state := range states {
		if state != want {
			t.Fatalf("state[%d] = %q, want %q", i, state, want)
		}
	}
}

func TestDirectoryCheckerSharesConcurrentChecks(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	checker := newDirectoryChecker(func(string) DirectoryState {
		calls.Add(1)
		<-release
		return DirectoryMissing
	}, maxActiveDirectoryChecks)
	var wg sync.WaitGroup
	results := make([]DirectoryState, 8)
	for i := range results {
		wg.Go(func() {
			state, answered := checker.State(t.Context(), "/same/path", 2*time.Second)
			if !answered {
				t.Error("State() did not answer")
			}
			results[i] = state
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("%d checks for one path, want 1", calls.Load())
	}
	for _, state := range results {
		if state != DirectoryMissing {
			t.Fatalf("shared answer = %q", state)
		}
	}
}

// TestOpenProjectUnresponsiveDirectory covers R01: a directory that does not
// answer is reported without starting anything or recording the launch.
func TestOpenProjectUnresponsiveDirectory(t *testing.T) {
	h := newTestService(t)
	p := addTestProject(t, h.Service, projectDirectory(t, "slow mount"))
	release := make(chan struct{})
	defer close(release)
	h.dirs = newDirectoryChecker(func(string) DirectoryState {
		<-release
		return DirectoryPresent
	}, maxActiveDirectoryChecks)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	// The service's own deadline is longer than ctx; ctx decides here.
	_, err := h.OpenProject(ctx, p.ID, launcher.TargetZed)
	var launchErr *LaunchError
	if !errors.As(err, &launchErr) || !errors.Is(err, launcher.ErrLaunchCancelled) {
		t.Fatalf("OpenProject() error = %v, want a cancelled launch", err)
	}
	if _, starts := h.runner.commands(); len(starts) != 0 {
		t.Fatalf("started %d applications", len(starts))
	}
	if got := getTestProject(t, h.Service, p.ID); got.LastOpened != nil {
		t.Fatal("cancelled launch was recorded")
	}
}

func TestOpenProjectDirectoryCheckTimeout(t *testing.T) {
	h := newTestService(t)
	p := addTestProject(t, h.Service, projectDirectory(t, "slow mount"))
	release := make(chan struct{})
	defer close(release)
	checker := newDirectoryChecker(func(string) DirectoryState {
		<-release
		return DirectoryPresent
	}, maxActiveDirectoryChecks)
	h.dirs = checker
	// Occupy every slot so the next check cannot even start.
	for i := range maxActiveDirectoryChecks {
		checker.States(t.Context(), []string{"/busy/" + string(rune('A'+i))}, time.Millisecond)
	}
	start := time.Now()
	_, err := h.OpenProject(t.Context(), p.ID, launcher.TargetZed)
	if !errors.Is(err, ErrDirectoryUnresponsive) {
		t.Fatalf("OpenProject() error = %v, want ErrDirectoryUnresponsive", err)
	}
	if elapsed := time.Since(start); elapsed > directoryCheckTimeout+time.Second {
		t.Fatalf("OpenProject() took %v", elapsed)
	}
	if !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("message = %q", err.Error())
	}
	if _, starts := h.runner.commands(); len(starts) != 0 {
		t.Fatalf("started %d applications", len(starts))
	}
}

// TestImportPreviewWithUnresponsiveDirectory reports a directory that does
// not answer as inaccessible instead of blocking the preview.
func TestImportPreviewWithUnresponsiveDirectory(t *testing.T) {
	f := newImportFixture(t)
	release := make(chan struct{})
	defer close(release)
	slow := f.imported[1].Path
	f.dirs = newDirectoryChecker(func(path string) DirectoryState {
		if path == slow {
			<-release
		}
		return directoryState(path)
	}, maxActiveDirectoryChecks)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	preview, err := f.PrepareImport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Eligible != 1 {
		t.Fatalf("preview = %+v, want the unresponsive directory skipped", preview)
	}
	assertSkippedPath(t, preview.Skipped, slow, "not accessible")
}

// TestInspectProjectsLooksUpOnlyRequestedProjects covers D14 at the service
// level: results follow the requested IDs and unknown IDs are omitted.
func TestInspectProjectsLooksUpOnlyRequestedProjects(t *testing.T) {
	h := newTestService(t)
	a := addTestProject(t, h.Service, projectDirectory(t, "a"))
	b := addTestProject(t, h.Service, projectDirectory(t, "b"))
	if err := os.Remove(b.Path); err != nil {
		t.Fatal(err)
	}
	got, err := h.InspectProjects(t.Context(), []string{b.ID, "unknown", a.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ProjectID != b.ID || got[0].Directory != DirectoryMissing ||
		got[1].ProjectID != a.ID || got[1].Directory != DirectoryPresent || got[1].Path != filepath.Clean(a.Path) {
		t.Fatalf("InspectProjects() = %+v", got)
	}
}
