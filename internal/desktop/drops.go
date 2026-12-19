package desktop

import (
	"context"
	"sync"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/project"
)

// EventProjectsDropped is emitted to the frontend after directories were
// dropped onto the window from the file manager.
const EventProjectsDropped = "projects:dropped"

// dropShutdownPoll is how often Shutdown checks whether a drop finished.
const dropShutdownPoll = 10 * time.Millisecond

// DropResult is the payload of EventProjectsDropped. Exactly one field is set:
// Draft for a single valid directory (the frontend opens the Add dialog),
// Report for several directories (already registered), or Error.
type DropResult struct {
	Draft  *DirectoryDraft      `json:"draft,omitempty"`
	Report *project.BatchReport `json:"report,omitempty"`
	Error  string               `json:"error,omitempty"`
}

// DropHandler processes native file drops. It is deliberately not a bound
// service: paths are accepted only from the native drop event, never from
// JavaScript.
type DropHandler struct {
	svc  *Service
	emit func(DropResult)
	// busy is held while a drop is processed and, after Shutdown, forever.
	busy sync.Mutex
}

// NewDropHandler creates a DropHandler that reports results through emit.
func NewDropHandler(svc *Service, emit func(DropResult)) *DropHandler {
	return &DropHandler{svc: svc, emit: emit}
}

// Handle validates dropped paths. One directory produces a draft for the Add
// dialog; several are registered immediately with their directory names.
// Nothing is processed or emitted once ctx (the application context) has
// ended: a drop that arrives while ProjectHub quits is ignored, and a drop
// that is cancelled before its catalog transaction starts adds nothing. A
// transaction that has started always completes atomically.
func (h *DropHandler) Handle(ctx context.Context, paths []string) {
	if len(paths) == 0 || ctx.Err() != nil {
		return
	}
	if !h.busy.TryLock() {
		h.emitUnlessDone(ctx, DropResult{Error: "Another drop is still being processed."})
		return
	}
	defer h.busy.Unlock()

	if len(paths) == 1 {
		draft, err := h.svc.describeDirectory(ctx, paths[0])
		if err != nil {
			h.emitUnlessDone(ctx, DropResult{Error: err.Error()})
			return
		}
		h.emitUnlessDone(ctx, DropResult{Draft: &draft})
		return
	}

	report, err := h.svc.deps.Catalog.AddDirectories(ctx, paths)
	if err != nil {
		h.emitUnlessDone(ctx, DropResult{Error: err.Error()})
		return
	}
	h.emitUnlessDone(ctx, DropResult{Report: &report})
}

// emitUnlessDone reports a result unless the application is shutting down and
// its window can no longer show it.
func (h *DropHandler) emitUnlessDone(ctx context.Context, result DropResult) {
	if ctx.Err() == nil {
		h.emit(result)
	}
}

// Shutdown stops accepting drops and waits at most timeout for a drop that is
// being processed, so its catalog transaction can finish before the process
// exits. It reports whether no drop was running when it returned.
func (h *DropHandler) Shutdown(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for !h.busy.TryLock() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(dropShutdownPoll)
	}
	// busy stays locked: later drops are rejected.
	return true
}
