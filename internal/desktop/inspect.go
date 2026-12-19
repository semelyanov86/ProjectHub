package desktop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/git"
)

// MaxInspectBatch caps the number of projects inspected per call; the
// frontend requests larger catalogs in successive batches.
const MaxInspectBatch = 64

// directoryCheckTimeout bounds the existence checks of one batch, so a
// directory on an unresponsive network mount (stale NFS or SSHFS) is reported
// as inaccessible instead of blocking the whole refresh.
const directoryCheckTimeout = 2 * time.Second

// maxActiveDirectoryChecks bounds the filesystem checks running at the same
// time across all calls. A check blocked by an unresponsive mount keeps its
// slot (and its goroutine) until the system call returns, so repeated
// refreshes cannot accumulate blocked checks beyond this limit.
const maxActiveDirectoryChecks = MaxInspectBatch

// DirectoryState describes whether a project's directory is usable.
type DirectoryState string

// Directory states.
const (
	DirectoryPresent      DirectoryState = "present"
	DirectoryMissing      DirectoryState = "missing"
	DirectoryInaccessible DirectoryState = "inaccessible"
	DirectoryNotDirectory DirectoryState = "not_directory"
)

// ProjectInspection is the live state of one project's directory.
type ProjectInspection struct {
	ProjectID string         `json:"projectId"`
	Path      string         `json:"path"`
	Directory DirectoryState `json:"directory"`
	// Git is populated only when Directory is DirectoryPresent.
	Git       git.Inspection `json:"git"`
	CheckedAt time.Time      `json:"checkedAt"`
}

// InspectProjects checks directory existence and Git state of the given
// projects with bounded concurrency. Unknown IDs are omitted from the result.
func (s *Service) InspectProjects(ctx context.Context, ids []string) ([]ProjectInspection, error) {
	if len(ids) > MaxInspectBatch {
		return nil, fmt.Errorf("inspect at most %d projects per call (got %d)", MaxInspectBatch, len(ids))
	}
	projects, err := s.deps.Catalog.Lookup(ids)
	if err != nil {
		return nil, err
	}

	results := make([]ProjectInspection, len(projects))
	paths := make([]string, len(projects))
	for i, p := range projects {
		results[i] = ProjectInspection{ProjectID: p.ID, Path: p.Path}
		paths[i] = p.Path
	}

	var gitDirs []string
	var gitIndexes []int
	for i, state := range s.dirs.States(ctx, paths, directoryCheckTimeout) {
		results[i].Directory = state
		if state == DirectoryPresent {
			gitDirs = append(gitDirs, results[i].Path)
			gitIndexes = append(gitIndexes, i)
		}
	}

	inspections := s.deps.Inspector.InspectMany(ctx, gitDirs)
	for k, inspection := range inspections {
		results[gitIndexes[k]].Git = inspection
	}
	checked := s.now().UTC()
	for i := range results {
		results[i].CheckedAt = checked
	}
	return results, nil
}

// directoryChecker runs directory checks with a global concurrency limit.
// Concurrent requests for the same path share one check, a slot is taken
// before a check goroutine starts and released only when the check has really
// returned, and callers wait for answers at most until their deadline.
type directoryChecker struct {
	check func(string) DirectoryState
	slots chan struct{}

	mu       sync.Mutex
	inflight map[string]*directoryCall
}

type directoryCall struct {
	done  chan struct{}
	state DirectoryState
}

func newDirectoryChecker(check func(string) DirectoryState, limit int) *directoryChecker {
	return &directoryChecker{
		check:    check,
		slots:    make(chan struct{}, limit),
		inflight: make(map[string]*directoryCall),
	}
}

// States checks paths concurrently and waits at most timeout, or until ctx
// ends. Paths whose check has not answered by then (including checks that
// could not start because every slot is taken) are reported as
// DirectoryInaccessible: not proven missing, only not confirmed usable.
func (c *directoryChecker) States(ctx context.Context, paths []string, timeout time.Duration) []DirectoryState {
	states, _ := c.checkPaths(ctx, paths, timeout)
	return states
}

// State checks one path. answered is false when no answer arrived in time.
func (c *directoryChecker) State(ctx context.Context, path string, timeout time.Duration) (DirectoryState, bool) {
	states, answered := c.checkPaths(ctx, []string{path}, timeout)
	return states[0], answered[0]
}

func (c *directoryChecker) checkPaths(ctx context.Context, paths []string, timeout time.Duration) ([]DirectoryState, []bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	states := make([]DirectoryState, len(paths))
	answered := make([]bool, len(paths))
	calls := make([]*directoryCall, len(paths))
	for i := range states {
		states[i] = DirectoryInaccessible
	}
	for i, path := range paths {
		call, ok := c.start(ctx, path)
		if !ok {
			break
		}
		calls[i] = call
	}
	for i, call := range calls {
		if call == nil {
			continue
		}
		select {
		case <-call.done:
			states[i], answered[i] = call.state, true
		case <-ctx.Done():
			// Past the deadline, keep only the answers that already arrived.
			select {
			case <-call.done:
				states[i], answered[i] = call.state, true
			default:
			}
		}
	}
	return states, answered
}

// start joins the running check of path or starts a new one once a slot is
// free. It returns false when ctx ends before that.
func (c *directoryChecker) start(ctx context.Context, path string) (*directoryCall, bool) {
	if call := c.running(path); call != nil {
		return call, true
	}
	select {
	case c.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	c.mu.Lock()
	if call, ok := c.inflight[path]; ok {
		c.mu.Unlock()
		<-c.slots
		return call, true
	}
	call := &directoryCall{done: make(chan struct{})}
	c.inflight[path] = call
	c.mu.Unlock()

	go func() {
		state := c.check(path)
		c.mu.Lock()
		delete(c.inflight, path)
		call.state = state
		c.mu.Unlock()
		<-c.slots
		close(call.done)
	}()
	return call, true
}

func (c *directoryChecker) running(path string) *directoryCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inflight[path]
}

func directoryState(path string) DirectoryState {
	info, err := os.Stat(path)
	switch {
	case err == nil && info.IsDir():
		return DirectoryPresent
	case err == nil:
		return DirectoryNotDirectory
	case errors.Is(err, fs.ErrNotExist):
		return DirectoryMissing
	default:
		return DirectoryInaccessible
	}
}
