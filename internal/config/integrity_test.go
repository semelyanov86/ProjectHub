package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/project"
)

const alphaID = "alpha"

// failDirectorySync makes every directory sync fail until the test ends.
func failDirectorySync(t *testing.T, failure error) {
	t.Helper()
	original := syncDirectory
	syncDirectory = func(*os.File) error { return failure }
	t.Cleanup(func() { syncDirectory = original })
}

func recordHooks(store *Store) (changes *int, warnings *[]error) {
	changes, warnings = new(int), new([]error)
	store.OnProjectsChanged(func() { *changes++ })
	store.OnDurabilityWarning(func(err error) { *warnings = append(*warnings, err) })
	return changes, warnings
}

// TestDirectorySyncFailureAfterRename covers D02: once the rename replaced
// the file, the write is reported as successful (the new content is what
// every reader sees), the change hook runs, and the durability warning is
// delivered separately, so callers never retry or roll back an applied change.
func TestDirectorySyncFailureAfterRename(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveProjectsFile(ProjectsFile{Projects: []project.Project{testProject("a")}}); err != nil {
		t.Fatal(err)
	}
	changes, warnings := recordHooks(store)
	failDirectorySync(t, syscall.EIO)

	committed, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
		return append(projects, testProject("b")), nil
	})
	if err != nil || len(committed) != 2 {
		t.Fatalf("UpdateProjects() = %d projects, %v; want success", len(committed), err)
	}
	if *changes != 1 {
		t.Fatalf("change hook ran %d times, want 1", *changes)
	}
	if len(*warnings) != 1 || !errors.Is((*warnings)[0], ErrDurabilityUnconfirmed) || !errors.Is((*warnings)[0], syscall.EIO) {
		t.Fatalf("durability warnings = %v", *warnings)
	}
	if loaded, err := store.LoadProjects(); err != nil || len(loaded) != 2 {
		t.Fatalf("LoadProjects() = %+v, %v; want the replaced catalog", loaded, err)
	}

	settings := DefaultSettings()
	settings.Theme = ThemeDark
	if err := store.SaveSettings(settings); err != nil || len(*warnings) != 2 {
		t.Fatalf("SaveSettings() error = %v, warnings %d; want success with a warning", err, len(*warnings))
	}
}

// TestUnconfirmedBackupAbortsReplace: the backup is synced before the
// catalog is touched, so a backup that cannot be confirmed aborts the
// replacement.
func TestUnconfirmedBackupAbortsReplace(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveProjectsFile(ProjectsFile{Projects: []project.Project{testProject("a")}}); err != nil {
		t.Fatal(err)
	}
	before := readTestFile(t, store.ProjectsPath())
	failDirectorySync(t, syscall.EIO)
	backup, err := store.ReplaceProjectsWithBackup([]project.Project{testProject("c")}, currentRevision(t, store))
	if !errors.Is(err, syscall.EIO) || backup != "" {
		t.Fatalf("ReplaceProjectsWithBackup() = %q, %v; want the unconfirmed backup to abort", backup, err)
	}
	assertNoBackups(t, store)
	assertFileBytes(t, store.ProjectsPath(), before)
}

// TestDirectoryWithoutReadPermission reproduces the audit scenario (a 0300
// directory): the directory cannot be opened for syncing, so the write fails
// before the rename and nothing changes.
func TestDirectoryWithoutReadPermission(t *testing.T) {
	store := newTestStore(t)
	original := encodeTestJSON(t, ProjectsFile{SchemaVersion: 2, Projects: []project.Project{testProject("a")}})
	writeTestFile(t, store.ProjectsPath(), original)
	changes, warnings := recordHooks(store)
	//nolint:gosec // Owner-only write and traversal without read reproduces the audited failure.
	if err := os.Chmod(store.Dir(), 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		//nolint:gosec // Restore owner-only access for cleanup.
		if err := os.Chmod(store.Dir(), 0o700); err != nil {
			t.Errorf("restore permissions: %v", err)
		}
	})

	_, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
		return append(projects, testProject("b")), nil
	})
	if err == nil || errors.Is(err, ErrDurabilityUnconfirmed) {
		t.Fatalf("UpdateProjects() error = %v, want a failure before the rename", err)
	}
	if *changes != 0 || len(*warnings) != 0 {
		t.Fatalf("hooks ran for a failed write: changes %d, warnings %v", *changes, *warnings)
	}
	assertFileBytes(t, store.ProjectsPath(), original)
}

// TestWriteFailureBeforeRenameKeepsFileAndRemovesTemporary covers a failed
// rename (projects.json is a directory): the error is reported, and no
// temporary file is left behind.
func TestWriteFailureBeforeRenameKeepsFileAndRemovesTemporary(t *testing.T) {
	store := newTestStore(t)
	if err := os.MkdirAll(filepath.Join(store.ProjectsPath(), "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := writeJSONAtomic(store.ProjectsPath(), DefaultProjectsFile())
	if err == nil || errors.Is(err, ErrDurabilityUnconfirmed) {
		t.Fatalf("writeJSONAtomic() error = %v, want a rename failure", err)
	}
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Fatalf("temporary file %s left behind", entry.Name())
		}
	}
}

// TestIncompleteBackupIsReported covers R04: when a backup cannot be
// completed and the incomplete file cannot be removed either, the error says
// so explicitly, and the catalog is not replaced.
func TestIncompleteBackupIsReported(t *testing.T) {
	store := newTestStore(t)
	original := encodeTestJSON(t, ProjectsFile{SchemaVersion: 2, Projects: []project.Project{testProject("a")}})
	writeTestFile(t, store.ProjectsPath(), original)
	revision := currentRevision(t, store)
	original2 := syncDirectory
	syncDirectory = func(*os.File) error {
		// Deny removal of the incomplete backup, then fail the sync.
		//nolint:gosec // Read and traversal only, to make the cleanup fail.
		if err := os.Chmod(store.Dir(), 0o500); err != nil {
			return err
		}
		return syscall.EIO
	}
	t.Cleanup(func() {
		syncDirectory = original2
		//nolint:gosec // Restore owner-only access for cleanup.
		if err := os.Chmod(store.Dir(), 0o700); err != nil {
			t.Errorf("restore permissions: %v", err)
		}
	})

	_, err := store.ReplaceProjectsWithBackup([]project.Project{testProject("b")}, revision)
	if err == nil || !errors.Is(err, syscall.EIO) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("ReplaceProjectsWithBackup() error = %v, want the sync and cleanup failures", err)
	}
	if !strings.Contains(err.Error(), "must not be used") {
		t.Fatalf("error does not mark the incomplete backup: %v", err)
	}
	assertFileBytes(t, store.ProjectsPath(), original)
}

// TestStructurallyInvalidCatalogIsNeverOverwritten covers D03.
func TestStructurallyInvalidCatalogIsNeverOverwritten(t *testing.T) {
	documents := []string{
		`null`,
		`[]`,
		`"projects"`,
		`42`,
		`{}`,
		`{"schemaVersion":2}`,
		`{"schemaVersion":2,"projects":null}`,
		`{"schemaVersion":2,"theme":"dark"}`,
		`{"schemaVersion":2,"projects":{}}`,
		`{"schemaVersion":2,"projects":"none"}`,
		`{"schemaVersion":"2","projects":[]}`,
		`{"schemaVersion":2,"projects":[1]}`,
	}
	for _, document := range documents {
		t.Run(document, func(t *testing.T) {
			store := newTestStore(t)
			writeTestFile(t, store.ProjectsPath(), []byte(document))
			changes, _ := recordHooks(store)

			if _, err := store.LoadProjects(); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("LoadProjects() error = %v, want ErrCorruptedConfig", err)
			}
			_, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
				return append(projects, testProject("a")), nil
			})
			if !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("UpdateProjects() error = %v, want ErrCorruptedConfig", err)
			}
			if err := store.SaveProjectsFile(DefaultProjectsFile()); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("SaveProjectsFile() error = %v, want ErrCorruptedConfig", err)
			}
			if _, err := store.ReplaceProjectsWithBackup(nil, absentRevision); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("ReplaceProjectsWithBackup() error = %v, want ErrCorruptedConfig", err)
			}
			if err := store.EnsureFiles(); err != nil {
				t.Fatalf("EnsureFiles() error = %v", err)
			}
			if *changes != 0 {
				t.Fatalf("change hook ran %d times", *changes)
			}
			assertFileBytes(t, store.ProjectsPath(), []byte(document))
			assertNoBackups(t, store)
		})
	}
}

// TestValidCatalogShapesStillLoad keeps the accepted documents loading: v1
// without schemaVersion, an empty array and a missing file.
func TestValidCatalogShapesStillLoad(t *testing.T) {
	for _, document := range []string{
		`{"projects":[]}`,
		`{"schemaVersion":null,"projects":[]}`,
		`{"schemaVersion":1,"projects":[]}`,
		`{"schemaVersion":2,"projects":[]}`,
		` {"schemaVersion":2,"projects":[],"unknown":{"nested":[1,2]}} `,
	} {
		store := newTestStore(t)
		writeTestFile(t, store.ProjectsPath(), []byte(document))
		if projects, err := store.LoadProjects(); err != nil || len(projects) != 0 {
			t.Fatalf("LoadProjects(%s) = %+v, %v", document, projects, err)
		}
		assertFileBytes(t, store.ProjectsPath(), []byte(document))
	}
	store := newTestStore(t)
	if projects, err := store.LoadProjects(); err != nil || len(projects) != 0 {
		t.Fatalf("LoadProjects() without a file = %+v, %v", projects, err)
	}
	if _, err := os.Stat(store.ProjectsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loading created projects.json: %v", err)
	}
}

func TestStructurallyInvalidSettingsAreNeverOverwritten(t *testing.T) {
	for _, document := range []string{`null`, `[]`, `"dark"`, `7`} {
		t.Run(document, func(t *testing.T) {
			store := newTestStore(t)
			writeTestFile(t, store.SettingsPath(), []byte(document))
			if _, err := store.LoadSettings(); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("LoadSettings() error = %v, want ErrCorruptedConfig", err)
			}
			if err := store.SaveSettings(DefaultSettings()); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("SaveSettings() error = %v, want ErrCorruptedConfig", err)
			}
			if err := store.SaveWindowSize(800, 600); !errors.Is(err, ErrCorruptedConfig) {
				t.Fatalf("SaveWindowSize() error = %v, want ErrCorruptedConfig", err)
			}
			assertFileBytes(t, store.SettingsPath(), []byte(document))
		})
	}
}

func numberedProject(i int) project.Project {
	return testProject(fmt.Sprintf("p%06d", i))
}

// TestExportCountLimitMatchesImport covers D04 at the count boundary.
func TestExportCountLimitMatchesImport(t *testing.T) {
	for _, tc := range []struct {
		count   int
		wantErr error
	}{
		{MaxImportProjects, nil},
		{MaxImportProjects + 1, ErrExportTooLarge},
	} {
		t.Run(strconv.Itoa(tc.count), func(t *testing.T) {
			store := newTestStore(t)
			projects := make([]project.Project, tc.count)
			for i := range projects {
				projects[i] = numberedProject(i)
			}
			if err := store.SaveProjectsFile(ProjectsFile{Projects: projects}); err != nil {
				t.Fatal(err)
			}
			assertExportRoundTrip(t, store, tc.count, tc.wantErr)
		})
	}
}

// TestExportSizeLimitMatchesImport covers D04 at the size boundary: an export
// of exactly MaxImportFileSize bytes is written and imported again, one byte
// more is refused before anything is written.
func TestExportSizeLimitMatchesImport(t *testing.T) {
	projects := sizedCatalog(t, MaxImportFileSize)
	for _, tc := range []struct {
		name    string
		extra   int
		wantErr error
	}{
		{"exact limit", 0, nil},
		{"one byte over", 1, ErrExportTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			catalog := cloneProjects(projects)
			catalog[0].Description += strings.Repeat("x", tc.extra)
			if err := store.SaveProjectsFile(ProjectsFile{Projects: catalog}); err != nil {
				t.Fatal(err)
			}
			data := readTestFile(t, store.ProjectsPath())
			if len(data) != MaxImportFileSize+tc.extra {
				t.Fatalf("catalog size = %d, want %d", len(data), MaxImportFileSize+tc.extra)
			}
			assertExportRoundTrip(t, store, len(catalog), tc.wantErr)
		})
	}
}

// sizedCatalog builds projects whose encoded document is exactly size bytes,
// adjusting the descriptions (at most maxDescription characters each) of the
// first two projects.
func sizedCatalog(t *testing.T, size int) []project.Project {
	t.Helper()
	const maxDescription = 2000
	full := strings.Repeat("d", maxDescription)
	encodedSize := func(projects []project.Project) int {
		data, err := encodeJSON(ProjectsFile{SchemaVersion: CurrentProjectsSchemaVersion, Projects: projects})
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	one := []project.Project{numberedProject(0)}
	one[0].Description = full
	two := append(cloneProjects(one), numberedProject(1))
	two[1].Description = full
	step := encodedSize(two) - encodedSize(one)
	count := 1 + (size-encodedSize(one)+step-1)/step
	projects := make([]project.Project, count)
	for i := range projects {
		projects[i] = numberedProject(i)
		projects[i].Description = full
	}
	over := encodedSize(projects) - size
	for i := 0; over > 0; i++ {
		cut := min(over, maxDescription)
		projects[i].Description = full[:maxDescription-cut]
		over -= cut
	}
	if got := encodedSize(projects); got != size {
		t.Fatalf("sized catalog = %d bytes, want %d", got, size)
	}
	return projects
}

func assertExportRoundTrip(t *testing.T, store *Store, count int, wantErr error) {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "export.json")
	exported, err := store.ExportProjects(dest)
	if !errors.Is(err, wantErr) {
		t.Fatalf("ExportProjects() = %d, %v; want %v", exported, err, wantErr)
	}
	if wantErr != nil {
		if _, statErr := os.Stat(dest); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused export created %s: %v", dest, statErr)
		}
		return
	}
	imported, err := store.ReadProjectsDocument(dest)
	if err != nil || len(imported) != count || exported != count {
		t.Fatalf("ReadProjectsDocument(export) = %d projects, %v; exported %d, want %d", len(imported), err, exported, count)
	}
}

// TestReadProjectsDocumentStopsAtCountLimit shows that the count limit is
// enforced while the array is decoded: element MaxImportProjects+1 (here an
// invalid one) is never decoded.
func TestReadProjectsDocumentStopsAtCountLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"schemaVersion":2,"projects":[`)
	for range MaxImportProjects {
		b.WriteString(`{},`)
	}
	b.WriteString(`1]}`)
	path := filepath.Join(t.TempDir(), "import.json")
	writeTestFile(t, path, []byte(b.String()))
	_, err := newTestStore(t).ReadProjectsDocument(path)
	if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, errTooManyProjects) {
		t.Fatalf("ReadProjectsDocument() error = %v, want errTooManyProjects", err)
	}
}

// TestSavePreferencesKeepsWindowSize covers D13: settings saved from an older
// copy never restore an outdated window size.
func TestSavePreferencesKeepsWindowSize(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveSettings(DefaultSettings()); err != nil {
		t.Fatal(err)
	}
	stale, err := store.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveWindowSize(1111, 777); err != nil {
		t.Fatal(err)
	}
	stale.Theme = ThemeDark
	saved, err := NewService(store).UpdateSettings(stale)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Window.Width != 1111 || saved.Window.Height != 777 || saved.Theme != ThemeDark {
		t.Fatalf("UpdateSettings() = %+v, want the stored size and the new theme", saved.Window)
	}
	assertStoredWindowSize(t, store, 1111, 777)

	// Other window preferences are still saved.
	saved.Window.RememberSize = false
	saved.Window.Width = 1
	if saved, err = store.SavePreferences(saved); err != nil || saved.Window.RememberSize || saved.Window.Width != 1111 {
		t.Fatalf("SavePreferences() = %+v, %v", saved.Window, err)
	}
}

// TestSnapshotNeverServesStaleData covers the D14 cache: an external change
// of the same length is seen, returned slices are independent copies, and
// lookups return only the requested projects in order.
func TestSnapshotNeverServesStaleData(t *testing.T) {
	store := newTestStore(t)
	first := []project.Project{testProject(alphaID), testProject("bravo")}
	if err := store.SaveProjectsFile(ProjectsFile{Projects: first}); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadProjects()
	if err != nil {
		t.Fatal(err)
	}
	loaded[0].Name = "mutated by caller"
	found, err := store.LookupProjects([]string{"bravo", "missing", alphaID})
	if err != nil || len(found) != 2 || found[0].ID != "bravo" || found[1].ID != alphaID || found[1].Name != alphaID {
		t.Fatalf("LookupProjects() = %+v, %v", found, err)
	}

	data := readTestFile(t, store.ProjectsPath())
	changed := strings.Replace(string(data), `"name": "alpha"`, `"name": "alphb"`, 1)
	if len(changed) != len(data) || changed == string(data) {
		t.Fatal("test edit must keep the size")
	}
	writeTestFile(t, store.ProjectsPath(), []byte(changed))
	found, err = store.LookupProjects([]string{alphaID})
	if err != nil || len(found) != 1 || found[0].Name != "alphb" {
		t.Fatalf("LookupProjects() after external edit = %+v, %v", found, err)
	}
}

func TestSnapshotAfterFileRemoved(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveProjectsFile(ProjectsFile{Projects: []project.Project{testProject(alphaID)}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.ProjectsPath()); err != nil {
		t.Fatal(err)
	}
	if projects, err := store.LoadProjects(); err != nil || len(projects) != 0 {
		t.Fatalf("LoadProjects() after removal = %+v, %v", projects, err)
	}
	_, revision, err := store.LoadProjectsWithRevision()
	if err != nil || revision != absentRevision {
		t.Fatalf("revision without a file = %q, %v", revision, err)
	}
}

// TestReplaceRefusesChangedCatalog covers the store side of D01.
func TestReplaceRefusesChangedCatalog(t *testing.T) {
	store := newTestStore(t)
	if err := store.SaveProjectsFile(ProjectsFile{Projects: []project.Project{testProject("a")}}); err != nil {
		t.Fatal(err)
	}
	revision := currentRevision(t, store)
	if _, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
		return append(projects, testProject("b")), nil
	}); err != nil {
		t.Fatal(err)
	}
	before := readTestFile(t, store.ProjectsPath())
	backup, err := store.ReplaceProjectsWithBackup(nil, revision)
	if !errors.Is(err, ErrProjectsChanged) || backup != "" {
		t.Fatalf("ReplaceProjectsWithBackup() = %q, %v; want ErrProjectsChanged", backup, err)
	}
	assertFileBytes(t, store.ProjectsPath(), before)
	assertNoBackups(t, store)
}

// TestConcurrentCatalogAccess runs updates, lookups and full loads together;
// -race checks the shared snapshot, and no update may be lost.
func TestConcurrentCatalogAccess(t *testing.T) {
	store := newTestStore(t)
	const writers = 20
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			if _, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
				return append(projects, numberedProject(i)), nil
			}); err != nil {
				t.Errorf("UpdateProjects(): %v", err)
			}
		})
		wg.Go(func() {
			if _, err := store.LookupProjects([]string{numberedProject(i).ID}); err != nil {
				t.Errorf("LookupProjects(): %v", err)
			}
			if _, _, err := store.LoadProjectsWithRevision(); err != nil {
				t.Errorf("LoadProjectsWithRevision(): %v", err)
			}
		})
	}
	wg.Wait()
	projects, err := store.LoadProjects()
	if err != nil || len(projects) != writers {
		t.Fatalf("LoadProjects() = %d projects, %v; want %d", len(projects), err, writers)
	}
	ids := make([]string, writers)
	for i := range ids {
		ids[i] = numberedProject(i).ID
	}
	found, err := store.LookupProjects(ids)
	if err != nil || len(found) != writers {
		t.Fatalf("LookupProjects(all) = %d, %v", len(found), err)
	}
	for i, p := range found {
		if !reflect.DeepEqual(p.ID, ids[i]) {
			t.Fatalf("LookupProjects order: %q at %d, want %q", p.ID, i, ids[i])
		}
	}
}

func TestDiagnosticOmitsPaths(t *testing.T) {
	const secret = "/home/someone/private"
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %s: bad", ErrCorruptedConfig, secret), "corrupted configuration file"},
		{fmt.Errorf("%w: %s", ErrInvalidConfig, secret), "invalid configuration"},
		{&os.PathError{Op: "open", Path: secret, Err: syscall.EACCES}, "configuration error: permission denied"},
		{fmt.Errorf("%w: %w", ErrDurabilityUnconfirmed, &os.PathError{Op: "sync", Path: secret, Err: syscall.EIO}), "could not be confirmed on disk: input/output error"},
		{fmt.Errorf("x: %w", ErrProjectsChanged), "changed in the meantime"},
		{fmt.Errorf("x: %w", ErrExportTooLarge), "too large to export"},
		{fmt.Errorf("%w: %s", ErrUnsupportedSchemaVersion, secret), "unsupported configuration schema version"},
	}
	for _, tc := range cases {
		got := Diagnostic(tc.err)
		if strings.Contains(got, "someone") || !strings.Contains(got, tc.want) {
			t.Errorf("Diagnostic(%v) = %q, want it to contain %q and no path", tc.err, got, tc.want)
		}
	}
	if Diagnostic(nil) != "" {
		t.Error("Diagnostic(nil) is not empty")
	}
}

// TestCachedCatalogEqualsFileAfterWrite: the snapshot cached after a write is
// exactly what a fresh reader decodes from the file (timestamps included).
func TestCachedCatalogEqualsFileAfterWrite(t *testing.T) {
	store := newTestStore(t)
	p := testProject(alphaID)
	now := time.Now() // carries a monotonic reading and the local zone
	p.CreatedAt, p.UpdatedAt, p.LastOpened = now, now, &now
	if _, err := store.UpdateProjects(func(projects []project.Project) ([]project.Project, error) {
		return append(projects, p), nil
	}); err != nil {
		t.Fatal(err)
	}
	cached, err := store.LoadProjects()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := NewStore(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	fromFile, err := fresh.LoadProjects()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cached, fromFile) {
		t.Fatalf("cached catalog %+v differs from the file %+v", cached, fromFile)
	}
}

// TestEnsureFilesReportsFailureAfterDurabilityWarning: an unconfirmed write of
// settings.json must not hide a real failure to create projects.json.
func TestEnsureFilesReportsFailureAfterDurabilityWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	store := newTestStore(t)
	_, warnings := recordHooks(store)
	original := syncDirectory
	syncDirectory = func(dir *os.File) error {
		// settings.json is in place; making the directory read-only lets
		// creating projects.json fail for real.
		//nolint:gosec // Read and traversal only, to make the next write fail.
		if err := os.Chmod(dir.Name(), 0o500); err != nil {
			return err
		}
		return syscall.EIO
	}
	t.Cleanup(func() {
		syncDirectory = original
		//nolint:gosec // Restore owner-only access for cleanup.
		if err := os.Chmod(store.Dir(), 0o700); err != nil {
			t.Errorf("restore permissions: %v", err)
		}
	})

	err := store.EnsureFiles()
	if !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrDurabilityUnconfirmed) {
		t.Fatalf("EnsureFiles() = %v; want the projects.json failure only", err)
	}
	if len(*warnings) != 1 || !errors.Is((*warnings)[0], syscall.EIO) {
		t.Fatalf("durability warnings = %v; want the settings.json warning", *warnings)
	}
	if _, statErr := os.Stat(store.ProjectsPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("projects.json: %v; want it missing", statErr)
	}
}
