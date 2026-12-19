package config

import (
	"errors"
	"strings"
	"syscall"
)

// Diagnostic describes err for logs without file paths or configuration
// values: only the kind of failure and the operating system error, if any.
// Error messages shown in the user interface keep their details; logs may be
// collected or attached to bug reports, so they must not expose the home
// directory or rejected setting values.
func Diagnostic(err error) string {
	if err == nil {
		return ""
	}
	var parts []string
	switch {
	case errors.Is(err, ErrDurabilityUnconfirmed):
		parts = append(parts, "the change was saved, but could not be confirmed on disk")
	case errors.Is(err, ErrCorruptedConfig):
		parts = append(parts, "corrupted configuration file")
	case errors.Is(err, ErrUnsupportedSchemaVersion):
		parts = append(parts, "unsupported configuration schema version")
	case errors.Is(err, ErrInvalidConfig):
		parts = append(parts, "invalid configuration")
	case errors.Is(err, ErrProjectsChanged):
		parts = append(parts, "the project list changed in the meantime")
	case errors.Is(err, ErrExportTooLarge):
		parts = append(parts, "the project list is too large to export")
	default:
		parts = append(parts, "configuration error")
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		parts = append(parts, errno.Error())
	}
	return strings.Join(parts, ": ")
}
