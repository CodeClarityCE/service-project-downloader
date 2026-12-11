package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// errLinkFound stops the search for links at the first one.
var errLinkFound = errors.New("link found")

// clearLinks makes destination safe to write: a link on the way to it from projectDir is removed,
// and an existing checkout that holds a link is deleted so it is made again.
func clearLinks(projectDir, destination string) error {
	rel, err := filepath.Rel(projectDir, destination)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: the checkout folder is outside the project", ErrInvalidRevision)
	}
	path := projectDir
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path) //nolint:gosec // G703: DOWNLOAD_PATH is operator config; the rest is UUIDs and a validated revision
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return os.Remove(path) //nolint:gosec // G703: DOWNLOAD_PATH is operator config; the rest is UUIDs and a validated revision
		}
	}

	err = filepath.WalkDir(destination, func(_ string, entry fs.DirEntry, err error) error { //nolint:gosec // G703: DOWNLOAD_PATH is operator config; the rest is UUIDs and a validated revision
		if err == nil && entry.Type()&os.ModeSymlink != 0 {
			return errLinkFound
		}
		return err
	})
	if err == nil {
		return nil
	}
	return os.RemoveAll(destination) //nolint:gosec // G703: DOWNLOAD_PATH is operator config; the rest is UUIDs and a validated revision
}
