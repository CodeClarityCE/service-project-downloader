package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// errLinkFound stops the search for links at the first one.
var errLinkFound = errors.New("link found")

// removedPrefix names a checkout moved aside for deletion; no branch or commit starts with a dot.
const removedPrefix = ".removed-"

// clearLinks makes destination safe to write: a link on the way to it from projectDir is removed,
// and an existing checkout that holds a link is deleted so it is made again.
func clearLinks(projectDir, destination string) error {
	rel, err := filepath.Rel(projectDir, destination)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: the checkout folder is outside the project", ErrInvalidRevision)
	}
	root, err := os.OpenRoot(projectDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	checkout := filepath.ToSlash(rel)
	folder := ""
	for part := range strings.SplitSeq(checkout, "/") {
		folder = path.Join(folder, part)
		info, err := root.Lstat(folder)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ignoreMissing(root.Remove(folder))
		}
	}
	found, err := holdsLink(root.FS(), checkout)
	if err != nil || !found {
		return err
	}
	return removeCheckout(root, checkout)
}

// holdsLink reports whether folder has a link below it, without following any.
// Entries that another run replaces during the search count as gone.
func holdsLink(files fs.FS, folder string) (bool, error) {
	err := fs.WalkDir(files, folder, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return ignoreMissing(err)
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return errLinkFound
		}
		return nil
	})
	if errors.Is(err, errLinkFound) {
		return true, nil
	}
	return false, err
}

// removeCheckout moves the checkout aside before deleting it, so it is never seen half deleted.
func removeCheckout(root *os.Root, checkout string) error {
	aside := removedPrefix + uuid.NewString()
	if err := root.Rename(checkout, aside); err != nil {
		return ignoreMissing(err)
	}
	return root.RemoveAll(aside)
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
