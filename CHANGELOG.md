# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.0.1] - 2026-12-19

### Fixed

- Import: confirming **Replace** no longer applies a preview that became outdated. If the catalog or the imported folders changed after the preview, nothing is replaced and the dialog shows the updated preview for a new confirmation. Expired previews are released from memory.
- Configuration writes: a failure to flush the directory after the new file is already in place is reported as a warning instead of an error, so the application, the tray and the user no longer see a saved change as failed. An incomplete backup before a replacement aborts the replacement and is reported.
- Valid JSON of the wrong shape (for example a `projects.json` without a `projects` array, or a top-level array or `null`) is reported as corrupted and is never overwritten by the next change.
- Export refuses catalogs larger than the import limits (10,000 projects, 10 MiB), and the catalog itself is limited to 10,000 projects, so every export can be imported again.
- Helper commands that fail (for example `gio open`) no longer leave their child processes running. Editors and terminals started by ProjectHub keep running after it quits.
- Opening a project, importing and dropping folders stop when the operation is cancelled instead of starting applications or changing the catalog afterwards. Quitting waits briefly for a drop that is being saved.
- Tray host detection is bounded in time even when the session bus does not answer, and a window hidden to the tray is shown again when the tray host disappears.
- Directory checks on unresponsive mounts no longer accumulate: checks of the same directory are shared, their number is bounded, and repeated refreshes do not start new ones while old ones are blocked.
- Project IDs such as `constructor` or `__proto__` no longer break the project list; Git and directory states are dropped when a project is removed or its path changes, and late answers no longer overwrite newer ones.
- A late answer to an edit or favorite toggle no longer brings back a project that was removed, and changing the theme no longer overwrites the remembered window size with an outdated value.

### Performance

- Refreshing Git and directory states reuses the decoded catalog while `projects.json` is unchanged (the file is still compared on every read, so changes made outside ProjectHub are seen at once) and looks up only the requested projects: a full refresh of 10,000 projects takes about 0.1 s instead of about 6 s. The frontend looks projects up by ID through an index.

### Security

- Log messages leave out file paths and configuration values unless `PROJECTHUB_DEBUG=1` is set.
- CI and release builds scan the packaged binary and the sources with `govulncheck` and the production npm dependencies with `npm audit`; findings fail the build.
- Packages are built with Go 1.27.5 (`toolchain go1.27.5` in `go.mod`), which fixes GO-2026-7038 (`encoding/json`, reachable when importing a project list) and the `net/http`, `mime/multipart` and `net/textproto` advisories GO-2026-7052, 7051, 7049, 7039 and 7037. Imports also stop reading at the 10,001st project instead of decoding the whole list first.

## [1.0.0] - 2026-11-15

First public release.

### Added

- Project catalog: add, edit, remove and favorite local project directories with descriptions, per-project default editors and last-opened tracking. Removing a project never touches its files.
- All, Favorites and Recent tabs, search by name, description or path, sorting by name or last opened, keyboard navigation, Open with and context menus, dialogs and toast notifications.
- Launching projects in Zed and Sublime Text, in Ghostty (single-instance `+new-window` with an independent-window fallback) or a custom terminal with an argument template and six presets, and in the system file manager (`gio open`, then `xdg-open`) or a custom one. Executable detection with authoritative overrides in Settings.
- Read-only Git integration: branch or detached HEAD, tracked-file changes indicator, ahead/behind tooltip, per-project error badges, and missing-directory flags; refreshed on startup, on request, after catalog changes and when the window regains focus.
- Native folder drag & drop, JSON import with preview and merge/replace modes (replacement keeps a byte-exact backup), and JSON export.
- System tray icon (StatusNotifierItem) with Open ProjectHub, up to eight recently opened projects, Settings… and Quit. Closing the window keeps ProjectHub in the tray by default; the `closeBehavior` setting switches to quitting. Without a tray host (for example stock GNOME without the AppIndicator extension) closing the window always quits.
- Single instance: starting ProjectHub again shows and focuses the running window, including when it is hidden in the tray, and keeps its state.
- `projecthub --version` and `projecthub --help` work without a display.
- Debian package `projecthub_<version>_<arch>.deb` built with `task deb` (Wails 3 / nFPM): binary in `/usr/bin`, desktop entry `io.github.semelyanov86.projecthub.desktop`, AppStream metadata, hicolor icons from 16 px to 512 px plus SVG, man page, copyright and changelog. Runtime dependencies are checked against `dpkg-shlibdeps` on every build.
- Application icon: a project folder carrying a hub of linked nodes, with a simplified variant for 16–24 px and the tray.
- `task install` / `task uninstall` (apt with confirmation), `task deb:verify`, `task deb:smoke`, `task version:check`, `task icons`, an expanded `task doctor`, and GitHub Actions workflows for CI and tagged releases.
- Light, dark and system themes, remembered window size, and an optional always-on-top window.
- XDG-compliant, versioned JSON configuration (`settings.json`, `projects.json`, schema version 2) with lazy in-memory migration from schema 1.

### Security

- External applications are started with discrete arguments and never through a shell; project directories are validated before every launch, and child processes do not inherit ProjectHub's GTK/WebKit/Wails, activation-token or AppImage variables.
- Git inspection is read-only and bounded (four concurrent processes, 3-second timeout, output limits). It disables filesystem-monitor hooks, filter drivers defined by the inspected repository, all transports and lazy fetches, optional locks, rename detection and submodule inspection, and strips inherited `GIT_*` variables.
- File paths for import and export are chosen in native Go dialogs; the webview never supplies paths to read or write. Exports refuse to overwrite the active configuration files; imports are limited to 10 MiB and 10,000 projects.
- Configuration writes are atomic (temporary file, `fsync`, rename, directory `fsync`), and corrupted or unsupported configuration files are reported instead of being overwritten.

[Unreleased]: https://github.com/semelyanov86/ProjectHub/compare/v1.0.1...HEAD
[1.0.1]: https://github.com/semelyanov86/ProjectHub/compare/v1.0.0...v1.0.1
[1.0.0]: https://github.com/semelyanov86/ProjectHub/releases/tag/v1.0.0
