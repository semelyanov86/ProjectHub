package desktop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/config"
	"github.com/semelyanov86/ProjectHub/internal/project"
)

// importPreviewLifetime bounds how long a prepared import can be applied.
const importPreviewLifetime = 10 * time.Minute

// ImportMode selects how imported projects are combined with the catalog.
type ImportMode string

// Import modes.
const (
	// ImportMerge adds new projects and skips already registered directories.
	ImportMerge ImportMode = "merge"
	// ImportReplace replaces the whole catalog after a backup is written.
	ImportReplace ImportMode = "replace"
)

// ImportPreview summarises a selected import file before it is applied.
type ImportPreview struct {
	Cancelled bool   `json:"cancelled"`
	Token     string `json:"token"`
	FileName  string `json:"fileName"`
	// Total is the number of projects in the file.
	Total int `json:"total"`
	// Eligible projects have a directory on this computer.
	Eligible int `json:"eligible"`
	// New is the number of eligible projects whose directory is not registered yet.
	New int `json:"new"`
	// Duplicates is the number of eligible projects already registered (skipped on merge).
	Duplicates int `json:"duplicates"`
	// Current is the size of the current catalog (replaced on replace).
	Current int `json:"current"`
	// Skipped lists projects that will never be imported (missing directory).
	Skipped []project.Skip `json:"skipped"`
}

// ImportRequest applies a prepared import.
type ImportRequest struct {
	Token string     `json:"token"`
	Mode  ImportMode `json:"mode"`
	// ReplaceConfirmed must be true for ImportReplace.
	ReplaceConfirmed bool `json:"replaceConfirmed"`
}

// ImportReport describes the outcome of an applied import.
type ImportReport struct {
	Mode    ImportMode     `json:"mode"`
	Added   int            `json:"added"`
	Skipped []project.Skip `json:"skipped"`
	// BackupPath is the copy of the previous catalog written before a replace.
	BackupPath string `json:"backupPath"`
	// Stale reports that a replace was not applied because the project list
	// or the imported directories changed after the preview the user
	// confirmed. Preview then describes the current situation and carries a
	// new token; replacing needs a new confirmation.
	Stale   bool           `json:"stale"`
	Preview *ImportPreview `json:"preview,omitempty"`
}

// ExportResult describes a completed or cancelled export.
type ExportResult struct {
	Cancelled bool   `json:"cancelled"`
	Path      string `json:"path"`
	Count     int    `json:"count"`
}

// pendingImport is a prepared import. eligible and revision record exactly
// what the preview showed, so a replace can verify that nothing changed.
type pendingImport struct {
	token    string
	fileName string
	imported []project.Project
	eligible []project.Project
	revision string
	expires  time.Time
}

// PrepareImport lets the user choose a ProjectHub JSON export, validates it,
// and returns a preview. Nothing is modified until ApplyImport is called with
// the returned token.
func (s *Service) PrepareImport(ctx context.Context) (ImportPreview, error) {
	path, err := s.deps.Dialogs.ChooseImportFile(ctx)
	if err != nil {
		return ImportPreview{}, fmt.Errorf("file picker: %w", err)
	}
	if path == "" {
		return ImportPreview{Cancelled: true, Skipped: []project.Skip{}}, nil
	}
	imported, err := s.deps.Transfer.ReadProjectsDocument(path)
	if err != nil {
		return ImportPreview{}, fmt.Errorf("import %s: %w", baseName(path), err)
	}
	return s.preview(ctx, baseName(path), imported)
}

// preview compares imported projects with the current catalog and the
// directories on this computer, and stores the result as the pending import.
func (s *Service) preview(ctx context.Context, fileName string, imported []project.Project) (ImportPreview, error) {
	current, revision, err := s.deps.Transfer.LoadProjectsWithRevision()
	if err != nil {
		return ImportPreview{}, err
	}
	token, err := randomToken()
	if err != nil {
		return ImportPreview{}, err
	}

	registered := make(map[string]struct{}, len(current))
	for _, p := range current {
		registered[project.PathKey(p.Path)] = struct{}{}
	}
	eligible, skipped := s.splitByDirectory(ctx, imported)
	preview := ImportPreview{
		Token:    token,
		FileName: fileName,
		Total:    len(imported),
		Eligible: len(eligible),
		Current:  len(current),
		Skipped:  skipped,
	}
	for _, p := range eligible {
		if _, dup := registered[project.PathKey(p.Path)]; dup {
			preview.Duplicates++
		} else {
			preview.New++
		}
	}

	s.setPending(&pendingImport{
		token: token, fileName: fileName, imported: imported, eligible: eligible,
		revision: revision, expires: s.now().Add(s.previewLifetime),
	})
	return preview, nil
}

// ApplyImport merges or replaces the catalog with a prepared import. Merge is
// the default; replace requires ReplaceConfirmed and writes a backup first.
//
// A replace is applied only to exactly what the user confirmed: when the
// catalog changed after the preview, or a directory appeared, disappeared or
// stopped responding, nothing is replaced and the report carries a new
// preview (Stale) that needs a new confirmation.
func (s *Service) ApplyImport(ctx context.Context, request ImportRequest) (ImportReport, error) {
	pending, err := s.takePending(request)
	if err != nil {
		return ImportReport{}, err
	}
	// Directories may have disappeared since the preview.
	eligible, vanished := s.splitByDirectory(ctx, pending.imported)
	if err := ctx.Err(); err != nil {
		s.restorePending(pending)
		return ImportReport{}, err
	}

	if request.Mode == ImportReplace {
		return s.applyReplace(ctx, pending, eligible, vanished)
	}

	report, err := s.deps.Catalog.MergeImported(eligible)
	if err != nil {
		s.restorePending(pending)
		return ImportReport{}, fmt.Errorf("merge projects: %w", err)
	}
	return ImportReport{Mode: ImportMerge, Added: len(report.Added), Skipped: append(vanished, report.Skipped...)}, nil
}

func (s *Service) applyReplace(
	ctx context.Context,
	pending *pendingImport,
	eligible []project.Project,
	skipped []project.Skip,
) (ImportReport, error) {
	if !samePaths(eligible, pending.eligible) {
		return s.stalePreview(ctx, pending)
	}
	backup, err := s.deps.Transfer.ReplaceProjectsWithBackup(eligible, pending.revision)
	if errors.Is(err, config.ErrProjectsChanged) {
		return s.stalePreview(ctx, pending)
	}
	if err != nil {
		s.restorePending(pending)
		return ImportReport{}, fmt.Errorf("replace projects: %w", err)
	}
	return ImportReport{Mode: ImportReplace, Added: len(eligible), Skipped: skipped, BackupPath: backup}, nil
}

// stalePreview answers a replace whose confirmation no longer matches the
// catalog or the directories: nothing was written, and a fresh preview of the
// same file replaces the old token.
func (s *Service) stalePreview(ctx context.Context, pending *pendingImport) (ImportReport, error) {
	preview, err := s.preview(ctx, pending.fileName, pending.imported)
	if err != nil {
		return ImportReport{}, fmt.Errorf("the project list or the imported folders changed; review the import again: %w", err)
	}
	return ImportReport{Mode: ImportReplace, Skipped: []project.Skip{}, Stale: true, Preview: &preview}, nil
}

// samePaths reports whether a and b list the same directories in the same order.
func samePaths(a, b []project.Project) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if project.PathKey(a[i].Path) != project.PathKey(b[i].Path) {
			return false
		}
	}
	return true
}

// DiscardImport forgets a prepared import that the user cancelled.
func (s *Service) DiscardImport(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil && s.pending.token == token {
		s.clearPendingLocked()
	}
}

func (s *Service) takePending(request ImportRequest) (*pendingImport, error) {
	switch request.Mode {
	case ImportMerge:
	case ImportReplace:
		if !request.ReplaceConfirmed {
			return nil, ErrConfirmationRequired
		}
	default:
		return nil, fmt.Errorf("unsupported import mode %q", request.Mode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	if p == nil {
		return nil, ErrImportExpired
	}
	if s.now().After(p.expires) {
		// Release the expired preview right away instead of holding its
		// projects until the next import.
		s.clearPendingLocked()
		return nil, ErrImportExpired
	}
	if p.token != request.Token {
		return nil, ErrImportExpired
	}
	s.clearPendingLocked()
	return p, nil
}

// restorePending keeps a failed import retryable until it expires. An expired
// preview, or one superseded by a newer preview, is not restored.
func (s *Service) restorePending(p *pendingImport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil && !s.now().After(p.expires) {
		s.setPendingLocked(p)
	}
}

func (s *Service) setPending(p *pendingImport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPendingLocked(p)
}

// setPendingLocked stores p and schedules its removal when it expires, so an
// abandoned preview does not keep the imported projects in memory. The timer
// references only the token, never the preview itself.
func (s *Service) setPendingLocked(p *pendingImport) {
	s.clearPendingLocked()
	s.pending = p
	token := p.token
	s.pendingTimer = time.AfterFunc(max(p.expires.Sub(s.now()), 0)+time.Millisecond, func() {
		s.expirePending(token)
	})
}

func (s *Service) clearPendingLocked() {
	if s.pendingTimer != nil {
		s.pendingTimer.Stop()
		s.pendingTimer = nil
	}
	s.pending = nil
}

func (s *Service) expirePending(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Each preview has its own timer (replaced together with the preview), so
	// a matching token means this preview's lifetime is over.
	if s.pending != nil && s.pending.token == token {
		s.clearPendingLocked()
	}
}

// ExportProjects lets the user choose a destination and writes the catalog as
// a ProjectHub JSON document.
func (s *Service) ExportProjects(ctx context.Context) (ExportResult, error) {
	name := "projecthub-projects-" + s.now().Format("2006-01-02") + ".json"
	dest, err := s.deps.Dialogs.ChooseExportFile(ctx, name)
	if err != nil {
		return ExportResult{}, fmt.Errorf("file picker: %w", err)
	}
	if dest == "" {
		return ExportResult{Cancelled: true}, nil
	}
	count, err := s.deps.Transfer.ExportProjects(dest)
	if err != nil {
		return ExportResult{}, fmt.Errorf("export projects: %w", err)
	}
	return ExportResult{Path: dest, Count: count}, nil
}

// splitByDirectory separates projects whose directory exists on this computer
// from those that are skipped. Directories are checked with the bounded
// checker in chunks, each with its own deadline, so an unresponsive mount
// marks its projects inaccessible instead of blocking the import.
func (s *Service) splitByDirectory(ctx context.Context, projects []project.Project) ([]project.Project, []project.Skip) {
	eligible := make([]project.Project, 0, len(projects))
	skipped := []project.Skip{}
	for start := 0; start < len(projects); start += MaxInspectBatch {
		chunk := projects[start:min(start+MaxInspectBatch, len(projects))]
		paths := make([]string, len(chunk))
		for i, p := range chunk {
			paths[i] = p.Path
		}
		for i, state := range s.dirs.States(ctx, paths, directoryCheckTimeout) {
			p := chunk[i]
			if state != DirectoryPresent {
				skipped = append(skipped, project.Skip{Path: p.Path, Name: p.Name, Reason: skipReason(state)})
				continue
			}
			eligible = append(eligible, p)
		}
	}
	return eligible, skipped
}

func skipReason(state DirectoryState) string {
	switch state {
	case DirectoryMissing:
		return "directory does not exist on this computer"
	case DirectoryNotDirectory:
		return "path is not a directory"
	case DirectoryInaccessible:
		return "directory is not accessible"
	case DirectoryPresent:
		return ""
	default:
		return strings.ReplaceAll(string(state), "_", " ")
	}
}

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate import token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
