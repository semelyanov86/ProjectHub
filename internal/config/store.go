package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/project"
)

// ErrProjectsChanged indicates projects.json changed after the revision a
// conditional write was based on (see ReplaceProjectsWithBackup).
var ErrProjectsChanged = errors.New("the project list changed in the meantime")

// Store manages atomic persistence of ProjectHub JSON configuration files.
type Store struct {
	mu  sync.RWMutex
	dir string
	now func() time.Time

	// projects memoises the decoded catalog for the exact bytes of
	// projects.json that were last read or written (see projectsSnapshot).
	projects atomic.Pointer[projectsSnapshot]

	hookMu           sync.Mutex
	onProjectsChange func()
	onDurability     func(error)
}

// DefaultDir resolves the ProjectHub configuration directory following the XDG Base Directory Specification.
func DefaultDir() (string, error) {
	baseDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(baseDir, AppConfigDirName), nil
}

// NewStore creates a Store rooted at dir. If dir is empty, DefaultDir is used.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		resolved, err := DefaultDir()
		if err != nil {
			return nil, err
		}
		dir = resolved
	}
	cleanDir := filepath.Clean(dir)
	if !filepath.IsAbs(cleanDir) {
		return nil, fmt.Errorf("%w: config directory %q must be absolute", ErrInvalidConfig, dir)
	}
	return &Store{dir: cleanDir, now: time.Now}, nil
}

// OnProjectsChanged registers fn to be called after every write that replaced
// projects.json (catalog mutations and replacement imports), including writes
// whose durability could not be confirmed. fn runs after the store lock is
// released and must not block; it replaces any earlier hook.
func (s *Store) OnProjectsChanged(fn func()) {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.onProjectsChange = fn
}

// OnDurabilityWarning registers fn to receive errors wrapping
// ErrDurabilityUnconfirmed: writes that replaced their file (and are reported
// as successful) but whose directory could not be synced. fn runs after the
// store lock is released and must not block. Without a hook the warning is
// logged without paths.
func (s *Store) OnDurabilityWarning(fn func(error)) {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.onDurability = fn
}

func (s *Store) notifyProjectsChanged() {
	s.hookMu.Lock()
	fn := s.onProjectsChange
	s.hookMu.Unlock()
	if fn != nil {
		fn()
	}
}

// settle reports a write that replaced its file but could not be confirmed on
// disk to the durability hook and turns it into a success; other errors are
// returned unchanged. err must come from a single write: settle never sees a
// durability warning joined with an unrelated failure.
func (s *Store) settle(err error) error {
	if err == nil || !errors.Is(err, ErrDurabilityUnconfirmed) {
		return err
	}
	s.hookMu.Lock()
	fn := s.onDurability
	s.hookMu.Unlock()
	if fn != nil {
		fn(err)
	} else {
		log.Printf("warning: %s", Diagnostic(err))
	}
	return nil
}

// Dir returns the resolved configuration directory path.
func (s *Store) Dir() string {
	return s.dir
}

// EnsureFiles creates settings.json and projects.json with defaults when they
// do not exist yet, so a fresh installation has its configuration on disk after
// the first launch. Existing files, including unreadable or corrupted ones, are
// never modified.
func (s *Store) EnsureFiles() error {
	s.mu.Lock()
	settingsErr := createIfMissing(s.SettingsPath(), DefaultSettings())
	var projectsErr error
	if settingsErr == nil || errors.Is(settingsErr, ErrDurabilityUnconfirmed) {
		projectsErr = createIfMissing(s.ProjectsPath(), DefaultProjectsFile())
	}
	s.mu.Unlock()
	// Each file is settled on its own: a durability warning for one must
	// never turn a real failure of the other into a success.
	return errors.Join(s.settle(settingsErr), s.settle(projectsErr))
}

func createIfMissing(path string, payload any) error {
	_, err := os.Lstat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check %s: %w", path, err)
	}
	return writeJSONAtomic(path, payload)
}

// SettingsPath returns the full path to settings.json.
func (s *Store) SettingsPath() string {
	return filepath.Join(s.dir, SettingsFileName)
}

// ProjectsPath returns the full path to projects.json.
func (s *Store) ProjectsPath() string {
	return filepath.Join(s.dir, ProjectsFileName)
}

// LoadSettings reads settings.json from disk, returning DefaultSettings if the file does not exist yet.
// Corrupted JSON or invalid configuration files are never overwritten and return a descriptive error.
func (s *Store) LoadSettings() (Settings, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.loadSettingsUnlocked()
}

func (s *Store) loadSettingsUnlocked() (Settings, error) {
	settings := DefaultSettings()
	settings.SchemaVersion = 0
	path := s.SettingsPath()
	found, err := readJSONObject(path, &settings)
	if err != nil {
		return Settings{}, err
	}
	if !found {
		return DefaultSettings(), nil
	}
	if settings.SchemaVersion == 0 {
		settings.SchemaVersion = 1
	}
	if settings.SchemaVersion == 1 {
		migrateSettingsV1(&settings)
	}
	if settings.CustomTerminal.Args == nil {
		settings.CustomTerminal.Args = []string{}
	}
	if settings.CloseBehavior == "" {
		settings.CloseBehavior = CloseBehaviorTray
	}
	if err := settings.Validate(); err != nil {
		return Settings{}, fmt.Errorf("validate %s: %w", path, err)
	}
	return settings, nil
}

func normalizeSettings(settings *Settings) {
	if settings.CustomTerminal.Args == nil {
		settings.CustomTerminal.Args = []string{}
	}
	if settings.SchemaVersion == 0 {
		settings.SchemaVersion = CurrentSettingsSchemaVersion
	}
	if settings.CloseBehavior == "" {
		settings.CloseBehavior = CloseBehaviorTray
	}
}

// SaveSettings validates and atomically writes settings.json.
// If an existing settings.json on disk is unreadable, corrupted, or uses an unsupported
// schema version, SaveSettings refuses to overwrite it so user data is never lost.
func (s *Store) SaveSettings(settings Settings) error {
	normalizeSettings(&settings)
	if err := settings.Validate(); err != nil {
		return err
	}

	s.mu.Lock()
	err := s.saveSettingsUnlocked(settings)
	s.mu.Unlock()
	return s.settle(err)
}

func (s *Store) saveSettingsUnlocked(settings Settings) error {
	if _, err := s.loadSettingsUnlocked(); err != nil {
		return fmt.Errorf("refusing to overwrite unreadable existing settings: %w", err)
	}
	return writeJSONAtomic(s.SettingsPath(), settings)
}

// SavePreferences validates and writes settings edited in the user interface
// and returns what was saved. The window geometry belongs to the native window
// (see SaveWindowSize), so the stored width and height are kept instead of the
// submitted ones, in the same locked transaction: a save based on an older
// copy of the settings can never restore an outdated window size.
func (s *Store) SavePreferences(settings Settings) (Settings, error) {
	normalizeSettings(&settings)

	s.mu.Lock()
	saved, err := s.savePreferencesUnlocked(settings)
	s.mu.Unlock()
	if err := s.settle(err); err != nil {
		return Settings{}, err
	}
	return saved, nil
}

func (s *Store) savePreferencesUnlocked(settings Settings) (Settings, error) {
	current, err := s.loadSettingsUnlocked()
	if err != nil {
		return Settings{}, fmt.Errorf("refusing to overwrite unreadable existing settings: %w", err)
	}
	settings.Window.Width = current.Window.Width
	settings.Window.Height = current.Window.Height
	if err := settings.Validate(); err != nil {
		return Settings{}, err
	}
	if err := writeJSONAtomic(s.SettingsPath(), settings); err != nil {
		return settings, err
	}
	return settings, nil
}

// SaveWindowSize persists updated window dimensions when RememberSize is enabled.
// Invalid sizes (such as minimized 0x0 bounds) are ignored, and unreadable existing
// settings files are never overwritten.
func (s *Store) SaveWindowSize(width, height int) error {
	if width < minWindowDimension || width > maxWindowWidth ||
		height < minWindowDimension || height > maxWindowHeight {
		return nil
	}

	s.mu.Lock()
	err := s.saveWindowSizeUnlocked(width, height)
	s.mu.Unlock()
	return s.settle(err)
}

func (s *Store) saveWindowSizeUnlocked(width, height int) error {
	current, err := s.loadSettingsUnlocked()
	if err != nil {
		return fmt.Errorf("refusing to persist window size over unreadable settings: %w", err)
	}
	if !current.Window.RememberSize {
		return nil
	}
	if current.Window.Width == width && current.Window.Height == height {
		return nil
	}
	current.Window.Width = width
	current.Window.Height = height
	return writeJSONAtomic(s.SettingsPath(), current)
}

// LoadProjectsFile reads projects.json from disk, returning DefaultProjectsFile if it does not exist yet.
func (s *Store) LoadProjectsFile() (ProjectsFile, error) {
	snapshot, err := s.projectsSnapshot()
	if err != nil {
		return ProjectsFile{}, err
	}
	return ProjectsFile{SchemaVersion: snapshot.file.SchemaVersion, Projects: cloneProjects(snapshot.file.Projects)}, nil
}

// LoadProjects satisfies project.Storage by returning the validated list of projects.
func (s *Store) LoadProjects() ([]project.Project, error) {
	snapshot, err := s.projectsSnapshot()
	if err != nil {
		return nil, err
	}
	return cloneProjects(snapshot.file.Projects), nil
}

// LoadProjectsWithRevision returns the catalog together with its revision,
// read in one step. The revision identifies the exact content of
// projects.json and can be passed to ReplaceProjectsWithBackup.
func (s *Store) LoadProjectsWithRevision() ([]project.Project, string, error) {
	snapshot, err := s.projectsSnapshot()
	if err != nil {
		return nil, "", err
	}
	return cloneProjects(snapshot.file.Projects), snapshot.Revision(), nil
}

// LookupProjects satisfies project.Storage: it returns copies of the projects
// with the given IDs, in the order of ids; unknown IDs are omitted. Only the
// requested records are copied, so inspecting a large catalog in batches does
// not copy the whole catalog for every batch.
func (s *Store) LookupProjects(ids []string) ([]project.Project, error) {
	snapshot, err := s.projectsSnapshot()
	if err != nil {
		return nil, err
	}
	index := snapshot.byID()
	found := make([]project.Project, 0, len(ids))
	for _, id := range ids {
		if i, ok := index[id]; ok {
			found = append(found, cloneProject(snapshot.file.Projects[i]))
		}
	}
	return found, nil
}

// projectsSnapshot returns the current catalog. The snapshot is shared and
// must never be modified.
func (s *Store) projectsSnapshot() (*projectsSnapshot, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadProjectsUnlocked()
}

// loadProjectsUnlocked reads projects.json and returns its snapshot. The file
// is read on every call so external changes are always seen; decoding and
// validation are skipped when its content equals the cached snapshot.
func (s *Store) loadProjectsUnlocked() (*projectsSnapshot, error) {
	path := s.ProjectsPath()
	cached := s.projects.Load()
	var cachedData []byte
	if cached != nil {
		cachedData = cached.data
	}
	data, found, unchanged, err := readIfChanged(path, cachedData)
	if err != nil {
		return nil, err
	}
	if !found {
		return newProjectsSnapshot(nil, DefaultProjectsFile()), nil
	}
	if unchanged {
		return cached, nil
	}
	pf, _, err := decodeProjectsDocument(data, 0, ErrCorruptedConfig, path)
	if err != nil {
		return nil, err
	}
	if err := normalizeLoadedProjects(&pf); err != nil {
		return nil, fmt.Errorf("validate %s: %w", path, err)
	}
	snapshot := newProjectsSnapshot(data, pf)
	s.projects.Store(snapshot)
	return snapshot, nil
}

// writeProjectsUnlocked writes pf to projects.json and caches it as the
// current snapshot. It reports whether the file was replaced; err is then nil
// or wraps ErrDurabilityUnconfirmed. The caller holds the write lock.
func (s *Store) writeProjectsUnlocked(pf ProjectsFile) (bool, error) {
	data, err := encodeJSON(pf)
	if err != nil {
		return false, fmt.Errorf("%s: %w", s.ProjectsPath(), err)
	}
	err = writeFileAtomic(s.ProjectsPath(), data)
	if err != nil && !errors.Is(err, ErrDurabilityUnconfirmed) {
		return false, err
	}
	s.projects.Store(decodeSnapshot(data, s.ProjectsPath()))
	return true, err
}

// decodeSnapshot decodes bytes that were just written, so the cached
// snapshot is exactly what reading the file returns (timestamps included).
// It returns nil, which makes the next read decode the file, if that fails.
func decodeSnapshot(data []byte, path string) *projectsSnapshot {
	pf, _, err := decodeProjectsDocument(data, 0, ErrCorruptedConfig, path)
	if err != nil || normalizeLoadedProjects(&pf) != nil {
		return nil
	}
	return newProjectsSnapshot(data, pf)
}

// SaveProjectsFile validates and atomically writes projects.json.
// If an existing projects.json on disk is unreadable, corrupted, or uses an unsupported
// schema version, SaveProjectsFile refuses to overwrite it.
func (s *Store) SaveProjectsFile(pf ProjectsFile) error {
	if pf.SchemaVersion == 0 {
		pf.SchemaVersion = CurrentProjectsSchemaVersion
	}
	pf.Projects = cloneProjects(pf.Projects)
	if err := pf.Validate(); err != nil {
		return err
	}
	replaced, err := s.saveProjectsFile(pf)
	if !replaced {
		return err
	}
	s.reportReplaced(err)
	return nil
}

func (s *Store) saveProjectsFile(pf ProjectsFile) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.loadProjectsUnlocked(); err != nil {
		return false, fmt.Errorf("refusing to overwrite unreadable existing projects: %w", err)
	}
	return s.writeProjectsUnlocked(pf)
}

// reportReplaced runs the hooks after projects.json was replaced; err is nil
// or wraps ErrDurabilityUnconfirmed.
func (s *Store) reportReplaced(err error) {
	if settleErr := s.settle(err); settleErr != nil {
		// Unreachable: callers pass only nil or durability errors.
		log.Printf("warning: %s", Diagnostic(settleErr))
	}
	s.notifyProjectsChanged()
}

// UpdateProjects applies mutate to a deep copy of the catalog under the store lock.
// Mutator errors are returned unchanged, and invalid or unreadable catalogs are never overwritten.
// The returned committed projects are a deep copy and are never nil. A write
// that replaced projects.json but could not be confirmed on disk is reported
// as successful (see OnDurabilityWarning), so callers never retry a change
// that has already been applied.
func (s *Store) UpdateProjects(mutate func([]project.Project) ([]project.Project, error)) ([]project.Project, error) {
	committed, err := s.updateProjects(mutate)
	if committed == nil {
		return nil, err
	}
	s.reportReplaced(err)
	return committed, nil
}

// updateProjects returns non-nil committed projects exactly when projects.json
// was replaced; err is then nil or wraps ErrDurabilityUnconfirmed.
func (s *Store) updateProjects(mutate func([]project.Project) ([]project.Project, error)) ([]project.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, err := s.loadProjectsUnlocked()
	if err != nil {
		return nil, err
	}
	updated, err := mutate(cloneProjects(current.file.Projects))
	if err != nil {
		return nil, err
	}
	pf := ProjectsFile{SchemaVersion: CurrentProjectsSchemaVersion, Projects: cloneProjects(updated)}
	if err := pf.Validate(); err != nil {
		return nil, err
	}
	replaced, err := s.writeProjectsUnlocked(pf)
	if !replaced {
		return nil, err
	}
	return cloneProjects(pf.Projects), err
}

// readJSONObject decodes the JSON object stored at path into target, which
// holds the defaults for absent fields. It reports found=false when the file
// does not exist. Content that is not a JSON object (for example null or an
// array) is reported as corrupted rather than silently loaded as defaults.
func readJSONObject(path string, target any) (bool, error) {
	cleanPath := filepath.Clean(path)
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", cleanPath, err)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return true, fmt.Errorf("%w: %s: the document must be a JSON object", ErrCorruptedConfig, cleanPath)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return true, fmt.Errorf("%w: %s: %w", ErrCorruptedConfig, cleanPath, err)
	}
	return true, nil
}
