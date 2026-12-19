package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/semelyanov86/ProjectHub/internal/project"
)

// absentRevision is the revision of a catalog whose projects.json does not exist.
const absentRevision = "absent"

var (
	errProjectsNotArray = errors.New("projects must be an array")
	errTooManyProjects  = fmt.Errorf("projects must contain at most %d entries", MaxImportProjects)
)

// projectsDocument is the on-disk shape of projects.json and of exports. The
// projects array is required: a document without it (or a top-level null) is
// not a catalog and is never treated as an empty one.
type projectsDocument struct {
	SchemaVersion *int        `json:"schemaVersion"`
	Projects      projectList `json:"projects"`
}

// projectList decodes a JSON array of projects one element at a time, so a
// document with more entries than limit (when limit > 0) is rejected while it
// is read instead of after the whole array was decoded.
type projectList struct {
	limit    int
	present  bool
	projects []project.Project
}

// UnmarshalJSON implements json.Unmarshaler. JSON null marks the list absent.
func (l *projectList) UnmarshalJSON(data []byte) error {
	l.present, l.projects = false, nil
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("decode projects: %w", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return errProjectsNotArray
	}
	projects := []project.Project{}
	for decoder.More() {
		if l.limit > 0 && len(projects) >= l.limit {
			return errTooManyProjects
		}
		var p project.Project
		if err := decoder.Decode(&p); err != nil {
			return fmt.Errorf("projects[%d]: %w", len(projects), err)
		}
		projects = append(projects, p)
	}
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("decode projects: %w", err)
	}
	l.present = true
	l.projects = projects
	return nil
}

// decodeProjectsDocument parses the projects document read from source. JSON
// syntax errors wrap ErrCorruptedConfig; a document that is not a JSON object
// with a projects array (including a top-level null or a null array), or
// whose entries cannot be decoded, wraps notCatalog. A missing schemaVersion
// is reported as version 0 and hasVersion=false.
func decodeProjectsDocument(data []byte, limit int, notCatalog error, source string) (ProjectsFile, bool, error) {
	document := projectsDocument{Projects: projectList{limit: limit}}
	if err := json.Unmarshal(data, &document); err != nil {
		kind := notCatalog
		switch {
		case errors.Is(err, errTooManyProjects):
			kind = ErrInvalidConfig
		case isSyntaxError(err):
			kind = ErrCorruptedConfig
		}
		return ProjectsFile{}, false, fmt.Errorf("%w: %s: %w", kind, source, err)
	}
	if !document.Projects.present {
		return ProjectsFile{}, false, fmt.Errorf("%w: %s: %w", notCatalog, source, errProjectsNotArray)
	}
	pf := ProjectsFile{Projects: document.Projects.projects}
	if document.SchemaVersion != nil {
		pf.SchemaVersion = *document.SchemaVersion
	}
	return pf, document.SchemaVersion != nil, nil
}

func isSyntaxError(err error) bool {
	_, ok := errors.AsType[*json.SyntaxError](err)
	return ok
}

// projectsSnapshot is an immutable decoded catalog together with the exact
// bytes it was decoded from (or written as). It is reused only while
// projects.json still has exactly these bytes, so it can never be stale: it
// only saves decoding and validating unchanged content again.
type projectsSnapshot struct {
	data []byte
	file ProjectsFile

	indexOnce sync.Once
	index     map[string]int

	revisionOnce sync.Once
	revision     string
}

func newProjectsSnapshot(data []byte, file ProjectsFile) *projectsSnapshot {
	return &projectsSnapshot{data: data, file: file}
}

// byID returns the position of every project ID.
func (s *projectsSnapshot) byID() map[string]int {
	s.indexOnce.Do(func() {
		s.index = make(map[string]int, len(s.file.Projects))
		for i, p := range s.file.Projects {
			s.index[p.ID] = i
		}
	})
	return s.index
}

// Revision identifies the exact content of projects.json.
func (s *projectsSnapshot) Revision() string {
	s.revisionOnce.Do(func() {
		if s.data == nil {
			s.revision = absentRevision
			return
		}
		sum := sha256.Sum256(s.data)
		s.revision = hex.EncodeToString(sum[:])
	})
	return s.revision
}

// compareBufferSize is the chunk size used to compare projects.json with the
// cached snapshot without reading the whole file into a new buffer.
const compareBufferSize = 64 << 10

var compareBuffers = sync.Pool{New: func() any {
	buf := make([]byte, compareBufferSize)
	return &buf
}}

// readIfChanged reads path unless its content equals cached. It returns
// found=false when the file does not exist and data=nil with unchanged=true
// when the content matches cached byte for byte.
func readIfChanged(path string, cached []byte) (data []byte, found, unchanged bool, err error) {
	file, err := os.Open(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, true, false, fmt.Errorf("stat %s: %w", path, err)
	}
	if cached != nil && info.Size() == int64(len(cached)) {
		same, err := sameContent(file, cached)
		if err != nil {
			return nil, true, false, fmt.Errorf("read %s: %w", path, err)
		}
		if same {
			return nil, true, true, nil
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, true, false, fmt.Errorf("read %s: %w", path, err)
		}
	}
	data, err = readAllSized(file, info.Size())
	if err != nil {
		return nil, true, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, true, false, nil
}

// sameContent reports whether reader yields exactly want, comparing in
// fixed-size chunks.
func sameContent(reader io.Reader, want []byte) (bool, error) {
	bufPtr, ok := compareBuffers.Get().(*[]byte)
	if !ok {
		buf := make([]byte, compareBufferSize)
		bufPtr = &buf
	}
	defer compareBuffers.Put(bufPtr)
	buf := *bufPtr
	offset := 0
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if offset+n > len(want) || !bytes.Equal(buf[:n], want[offset:offset+n]) {
				return false, nil
			}
			offset += n
		}
		if errors.Is(err, io.EOF) {
			return offset == len(want), nil
		}
		if err != nil {
			return false, err
		}
	}
}

func readAllSized(reader io.Reader, size int64) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, max(size, 0)+bytes.MinRead))
	if _, err := buf.ReadFrom(reader); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func cloneProject(p project.Project) project.Project {
	if p.LastOpened != nil {
		opened := *p.LastOpened
		p.LastOpened = &opened
	}
	return p
}

func cloneProjects(projects []project.Project) []project.Project {
	out := make([]project.Project, len(projects))
	for i, p := range projects {
		out[i] = cloneProject(p)
	}
	return out
}
