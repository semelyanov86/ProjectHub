package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/semelyanov86/ProjectHub/internal/project"
)

const (
	// MaxImportFileSize limits imported projects documents to 10 MiB.
	MaxImportFileSize = 10 << 20
	// MaxImportProjects limits the number of projects in an imported document.
	// It equals the catalog limit, so every catalog fits into one import.
	MaxImportProjects = project.MaxProjects
)

// ErrExportTooLarge indicates the catalog cannot be exported as one document
// that ProjectHub would be able to import again.
var ErrExportTooLarge = errors.New("the project list is too large to export")

// ReadProjectsDocument reads, migrates and validates a schema-1 or schema-2 export.
// The absolute path must refer to a regular file within the import size and count limits;
// the count limit is enforced while the projects array is read.
// Unlike the local catalog, an export requires explicit schemaVersion and projects fields.
func (s *Store) ReadProjectsDocument(path string) ([]project.Project, error) {
	data, err := readImportFile(path)
	if err != nil {
		return nil, err
	}
	pf, hasVersion, err := decodeProjectsDocument(data, MaxImportProjects, ErrInvalidConfig, path)
	if err != nil {
		return nil, err
	}
	if !hasVersion {
		return nil, fmt.Errorf("%w: schemaVersion is required", ErrInvalidConfig)
	}
	if pf.SchemaVersion < 1 || pf.SchemaVersion > CurrentProjectsSchemaVersion {
		return nil, fmt.Errorf("%w: projects schemaVersion %d", ErrUnsupportedSchemaVersion, pf.SchemaVersion)
	}
	if err := normalizeLoadedProjects(&pf); err != nil {
		return nil, fmt.Errorf("validate %s: %w", path, err)
	}
	return pf.Projects, nil
}

func readImportFile(path string) (data []byte, err error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: import path must be absolute", ErrInvalidConfig)
	}
	info, err := os.Stat(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("stat import %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > MaxImportFileSize {
		return nil, fmt.Errorf("%w: import must be a regular file of at most %d bytes", ErrInvalidConfig, MaxImportFileSize)
	}
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open import %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close import %s: %w", path, closeErr))
		}
	}()
	info, err = file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat import %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > MaxImportFileSize {
		return nil, fmt.Errorf("%w: import must be a regular file of at most %d bytes", ErrInvalidConfig, MaxImportFileSize)
	}
	data, err = io.ReadAll(io.LimitReader(file, MaxImportFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read import %s: %w", path, err)
	}
	if len(data) > MaxImportFileSize {
		return nil, fmt.Errorf("%w: import exceeds %d bytes", ErrInvalidConfig, MaxImportFileSize)
	}
	return data, nil
}

// ExportProjects atomically writes the current catalog as a schema-2 document.
// Dest must be absolute and must not refer to either of the store's configuration files.
// The export is refused with ErrExportTooLarge unless ReadProjectsDocument
// could read it back (at most MaxImportProjects projects and
// MaxImportFileSize bytes). The catalog is read under the store lock, but the
// destination, possibly on a slow external drive, is written after it is
// released, so an export never delays catalog or settings changes.
func (s *Store) ExportProjects(dest string) (int, error) {
	if err := s.validateExportDestination(dest); err != nil {
		return 0, err
	}
	snapshot, err := s.projectsSnapshot()
	if err != nil {
		return 0, err
	}
	count := len(snapshot.file.Projects)
	if count > MaxImportProjects {
		return 0, fmt.Errorf("%w: it has %d projects, but an export can hold at most %d so that it can be imported again",
			ErrExportTooLarge, count, MaxImportProjects)
	}
	data, err := encodeJSON(snapshot.file)
	if err != nil {
		return 0, fmt.Errorf("export: %w", err)
	}
	if len(data) > MaxImportFileSize {
		return 0, fmt.Errorf("%w: the export would be %d bytes, but at most %d bytes can be imported again",
			ErrExportTooLarge, len(data), MaxImportFileSize)
	}
	if err := s.settle(writeFileAtomic(filepath.Clean(dest), data)); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) validateExportDestination(dest string) error {
	if !filepath.IsAbs(dest) {
		return fmt.Errorf("%w: export path must be absolute", ErrInvalidConfig)
	}
	dest = filepath.Clean(dest)
	paths := []string{s.SettingsPath(), s.ProjectsPath()}
	for _, path := range paths {
		if dest == filepath.Clean(path) {
			return fmt.Errorf("%w: export path refers to %s", ErrInvalidConfig, path)
		}
	}
	destInfo, err := os.Stat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat export %s: %w", dest, err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat config %s: %w", path, err)
		}
		if os.SameFile(destInfo, info) {
			return fmt.Errorf("%w: export path refers to %s", ErrInvalidConfig, path)
		}
	}
	return nil
}

// ReplaceProjectsWithBackup validates and atomically replaces the catalog under the store lock,
// provided projects.json still has revision expectedRevision (from LoadProjectsWithRevision);
// otherwise nothing is written and the error wraps ErrProjectsChanged.
// An existing readable catalog is backed up byte for byte to a unique, synced 0600 file first.
// A failed backup aborts replacement. The returned path is empty when no catalog existed.
func (s *Store) ReplaceProjectsWithBackup(projects []project.Project, expectedRevision string) (string, error) {
	pf := ProjectsFile{SchemaVersion: CurrentProjectsSchemaVersion, Projects: cloneProjects(projects)}
	if err := pf.Validate(); err != nil {
		return "", err
	}
	backup, replaced, err := s.replaceProjectsWithBackup(pf, expectedRevision)
	if !replaced {
		return backup, err
	}
	s.reportReplaced(err)
	return backup, nil
}

func (s *Store) replaceProjectsWithBackup(pf ProjectsFile, expectedRevision string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, err := s.loadProjectsUnlocked()
	if err != nil {
		return "", false, fmt.Errorf("refusing to replace unreadable existing projects: %w", err)
	}
	if current.Revision() != expectedRevision {
		return "", false, ErrProjectsChanged
	}
	backup, err := s.backupProjectsUnlocked(current.data)
	if err != nil {
		return "", false, err
	}
	replaced, err := s.writeProjectsUnlocked(pf)
	return backup, replaced, err
}

// backupProjectsUnlocked writes data, the exact current content of
// projects.json, to a new synced backup file. It returns "" when there is no
// catalog file. A backup that could not be completed is removed; if even that
// fails, the error names the incomplete file so it is not mistaken for a
// usable backup.
func (s *Store) backupProjectsUnlocked(data []byte) (string, error) {
	if data == nil {
		return "", nil
	}
	base := s.ProjectsPath() + ".bak-" + s.now().UTC().Format("20060102T150405Z")
	for suffix := 0; ; suffix++ {
		path := base
		if suffix > 0 {
			path += "-" + strconv.Itoa(suffix)
		}
		file, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create projects backup %s: %w", path, err)
		}
		err = writeAndClose(file, data)
		if err == nil {
			err = syncDirPath(s.dir)
		}
		if err != nil {
			return "", errors.Join(fmt.Errorf("projects backup %s: %w", path, err), discardBackup(path))
		}
		return path, nil
	}
}

func discardBackup(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("incomplete backup %s was left on disk and must not be used: %w", path, err)
	}
	return nil
}
