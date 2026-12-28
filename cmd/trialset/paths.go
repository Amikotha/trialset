package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SQLite derives sidecar names from the resolved database path. Check both
// names (including files yet to be created) and existing file identities.
func (o options) checkPaths() error {
	db, err := canonicalPath(o.db)
	if err != nil {
		return err
	}
	for _, arg := range []struct{ flag, path string }{{"-plan", o.plan}, {"-keys", o.keys}, {"-out", o.out}} {
		if arg.path == "" {
			continue
		}
		path, err := canonicalPath(arg.path)
		if err != nil {
			return err
		}
		info, err := os.Stat(arg.path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, suffix := range []string{"", ".lock", "-wal", "-shm", "-journal"} {
			reserved := db + suffix
			other, err := os.Stat(reserved)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if os.SameFile(info, other) || overlaps(path, reserved) {
				return fmt.Errorf("%s conflicts with -db or a database sidecar", arg.flag)
			}
		}
	}
	return nil
}

// Export can create missing parents, so none may occupy a reserved filename.
func overlaps(path, reserved string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		path, reserved = strings.ToLower(path), strings.ToLower(reserved)
	}
	return path == reserved || strings.HasPrefix(path, reserved+string(filepath.Separator))
}

// Resolve the existing prefix even when the database or export is new.
func canonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for {
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(real, tail), nil
		}
		parent := filepath.Dir(path)
		if !os.IsNotExist(err) || parent == path {
			return "", err
		}
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			return "", err // dangling link, not a new filename
		}
		tail = filepath.Join(filepath.Base(path), tail)
		path = parent
	}
}
