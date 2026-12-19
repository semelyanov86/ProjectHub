package desktop

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/semelyanov86/ProjectHub/internal/config"
	"github.com/semelyanov86/ProjectHub/internal/git"
	"github.com/semelyanov86/ProjectHub/internal/launcher"
	"github.com/semelyanov86/ProjectHub/internal/project"
)

// benchmarkInspectBatch matches INSPECT_BATCH_SIZE in frontend/src/stores/git.ts.
const benchmarkInspectBatch = 24

// BenchmarkInspectProjectsFullRefresh measures one full frontend refresh: the
// whole catalog inspected in successive batches of 24 IDs. Directories are
// synthetic and missing, so no Git process is involved and the benchmark
// isolates catalog reading, decoding, copying and indexing.
func BenchmarkInspectProjectsFullRefresh(b *testing.B) {
	for _, size := range []int{240, 2400, 10000} {
		b.Run(fmt.Sprintf("projects=%d", size), func(b *testing.B) {
			svc, ids := newBenchmarkService(b, size)
			b.ReportAllocs()
			for b.Loop() {
				for start := 0; start < len(ids); start += benchmarkInspectBatch {
					batch := ids[start:min(start+benchmarkInspectBatch, len(ids))]
					results, err := svc.InspectProjects(b.Context(), batch)
					if err != nil {
						b.Fatal(err)
					}
					if len(results) != len(batch) {
						b.Fatalf("got %d results for %d ids", len(results), len(batch))
					}
				}
			}
		})
	}
}

func newBenchmarkService(b *testing.B, size int) (*Service, []string) {
	b.Helper()
	store, err := config.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	missingRoot := filepath.Join(b.TempDir(), "missing")
	created := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	projects := make([]project.Project, size)
	ids := make([]string, size)
	for i := range projects {
		ids[i] = fmt.Sprintf("p%06d", i)
		projects[i] = project.Project{
			ID:          ids[i],
			Name:        fmt.Sprintf("Synthetic project %d", i),
			Description: "Synthetic benchmark project",
			Path:        filepath.Join(missingRoot, ids[i]),
			CreatedAt:   created,
			UpdatedAt:   created,
		}
	}
	if err := store.SaveProjectsFile(config.ProjectsFile{SchemaVersion: config.CurrentProjectsSchemaVersion, Projects: projects}); err != nil {
		b.Fatal(err)
	}
	svc := NewService(Deps{
		Catalog:  project.NewCatalog(store, launcher.ValidateProjectDir),
		Settings: store,
		Transfer: store,
		Inspector: git.NewInspector(nil, func(string) (string, error) {
			return "", os.ErrNotExist
		}, 4, time.Second),
		ValidateDir: launcher.ValidateProjectDir,
	})
	return svc, ids
}
