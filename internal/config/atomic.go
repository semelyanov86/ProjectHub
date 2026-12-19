package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrDurabilityUnconfirmed marks a write that already replaced its file but
// whose directory could not be synced afterwards. The new content is in place
// and visible to every reader; it may only be lost if the system crashes
// before the kernel flushes the directory entry. Store methods report such
// writes as successful and pass the error to the OnDurabilityWarning hook, so
// callers never retry or roll back a change that has in fact been applied.
var ErrDurabilityUnconfirmed = errors.New("file was replaced, but the change could not be confirmed on disk")

// syncDirectory flushes a directory's entries. Tests replace it to simulate a
// failure after the rename.
var syncDirectory = (*os.File).Sync

// encodeJSON returns the indented document ProjectHub writes to disk.
func encodeJSON(payload any) ([]byte, error) {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	return append(encoded, '\n'), nil
}

func writeJSONAtomic(path string, payload any) error {
	data, err := encodeJSON(payload)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return writeFileAtomic(path, data)
}

// writeFileAtomic replaces path with data: write a 0600 temporary file in the
// same directory, sync and close it, rename it over path and sync the
// directory. The directory is opened before the rename, so every failure
// up to and including the rename leaves the existing file untouched (and the
// temporary file removed). A failure after the rename wraps
// ErrDurabilityUnconfirmed.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	dirFile, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	replaced := false
	defer func() {
		if closeErr := dirFile.Close(); closeErr != nil {
			closeErr = fmt.Errorf("close directory %s: %w", dir, closeErr)
			if replaced && err == nil {
				closeErr = fmt.Errorf("%w: %w", ErrDurabilityUnconfirmed, closeErr)
			}
			err = errors.Join(err, closeErr)
		}
	}()

	tmpPath, err := writeTempFile(dir, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return errors.Join(fmt.Errorf("replace %s: %w", path, err), removeTemporary(tmpPath))
	}
	replaced = true
	if err := syncDirectory(dirFile); err != nil {
		return fmt.Errorf("%w: sync directory %s: %w", ErrDurabilityUnconfirmed, dir, err)
	}
	return nil
}

// writeTempFile writes data to a new synced 0600 file in dir and returns its
// path. On failure the temporary file is removed; a failed removal is
// reported together with the original error.
func writeTempFile(dir string, data []byte) (string, error) {
	tmpFile, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	if err := writeAndClose(tmpFile, data); err != nil {
		return "", errors.Join(fmt.Errorf("temp file %s: %w", tmpPath, err), removeTemporary(tmpPath))
	}
	return tmpPath, nil
}

// writeAndClose sets 0600 permissions, writes, syncs and closes file. The file
// is always closed; a close error after an earlier failure is joined to it.
func writeAndClose(file *os.File, data []byte) error {
	err := writeSynced(file, data)
	if closeErr := file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close: %w", closeErr))
	}
	return err
}

func writeSynced(file *os.File, data []byte) error {
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("set permissions: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	return nil
}

// syncDirPath flushes the entries of dir (for example a newly created file).
func syncDirPath(dir string) (err error) {
	dirFile, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return fmt.Errorf("open directory %s: %w", dir, err)
	}
	defer func() {
		if closeErr := dirFile.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close directory %s: %w", dir, closeErr))
		}
	}()
	if err := syncDirectory(dirFile); err != nil {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}

func removeTemporary(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove temporary file %s: %w", path, err)
	}
	return nil
}
