package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// maxFolderDepth is how deep a checkout's folders may nest.
const maxFolderDepth = 256

var (
	errLinkFound = errors.New("it holds a link")
	errTooDeep   = fmt.Errorf("its folders nest more than %d levels deep", maxFolderDepth)
)

// removedPrefix names a folder holding what is being deleted; no branch or commit starts with a dot.
const removedPrefix = ".removed-"

// clearLinks makes destination safe to write: a link on the way to it from projectDir is removed,
// and an existing checkout that holds a link or cannot be checked is deleted so it is made again.
func clearLinks(projectDir, destination string) error {
	rel, err := filepath.Rel(projectDir, destination)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("%w: the checkout folder is outside the project", ErrInvalidRevision)
	}
	project, err := os.OpenRoot(projectDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = project.Close() }()

	checkout := filepath.ToSlash(rel)
	folder := ""
	for part := range strings.SplitSeq(checkout, "/") {
		folder = path.Join(folder, part)
		info, err := project.Lstat(folder)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ignoreMissing(project.Remove(folder))
		}
	}
	_, err = cleanCheckout(project, checkout)
	return err
}

// cleanCheckout removes a checkout that is or holds a link, or that cannot be checked.
// It fails only if such a checkout cannot be moved aside.
func cleanCheckout(project *os.Root, name string) (removed bool, err error) {
	for {
		info, err := project.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		reason := err
		if err == nil {
			reason = checkCheckout(project, name, info)
		}
		if reason == nil {
			return false, nil
		}
		// Another run may have replaced the checkout during the check.
		if now, err := project.Lstat(name); err == nil && info != nil && !os.SameFile(info, now) {
			continue
		}
		logrus.WithError(reason).WithFields(logrus.Fields{"project": project.Name(), "checkout": name}).Warn("Removing a checkout")
		return true, removeCheckout(project, name)
	}
}

// checkCheckout returns why a checkout cannot be kept, or nil.
func checkCheckout(project *os.Root, name string, info fs.FileInfo) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		return errLinkFound
	}
	if !info.IsDir() {
		return nil
	}
	folder, err := project.OpenRoot(name)
	if err != nil {
		return ignoreMissing(err)
	}
	defer func() { _ = folder.Close() }()
	return checkFolder(folder, 0)
}

// checkFolder looks for a link below folder, opening each subfolder from its parent.
// Entries that another run removes during the check count as gone.
func checkFolder(folder *os.Root, depth int) error {
	entries, err := readFolder(folder)
	if err != nil {
		return ignoreMissing(err)
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return errLinkFound
		}
		if !entry.IsDir() {
			continue
		}
		if depth == maxFolderDepth {
			return errTooDeep
		}
		child, err := folder.OpenRoot(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = checkFolder(child, depth+1)
		_ = child.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// readFolder lists an open folder, whatever bytes its names hold.
var readFolder = func(folder *os.Root) ([]fs.DirEntry, error) {
	file, err := folder.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.ReadDir(-1)
}

// removeCheckout moves the checkout aside before deleting it, so it is never seen half deleted.
// What cannot be deleted stays aside and is logged.
func removeCheckout(project *os.Root, name string) error {
	aside := removedPrefix + uuid.NewString()
	if err := project.Mkdir(aside, 0o700); err != nil {
		return err
	}
	err := project.Rename(name, aside+"/0")
	if errors.Is(err, fs.ErrPermission) {
		_ = project.Chmod(name, 0o700)
		err = project.Rename(name, aside+"/0")
	}
	if err != nil {
		_ = project.Remove(aside)
		return ignoreMissing(err)
	}
	deleteAside(project, aside)
	return nil
}

// deleteAside deletes a folder made by removeCheckout, as far as possible.
func deleteAside(project *os.Root, aside string) {
	err := emptyFolder(project, aside)
	if err == nil {
		err = project.Remove(aside)
	}
	if ignoreMissing(err) != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"project": project.Name(), "folder": aside}).Warn("A removed checkout could not be deleted completely")
	}
}

// emptyFolder deletes everything in a folder. Each subfolder first moves up to the folder itself,
// so the depth of the tree does not matter. It goes on after an error and returns the first one.
func emptyFolder(parent *os.Root, name string) error {
	top, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer func() { _ = top.Close() }()
	entries, err := readFolder(top)
	if err != nil {
		return err
	}
	var first error
	note := func(err error) {
		if first == nil {
			first = ignoreMissing(err)
		}
	}
	prefix, moved := uuid.NewString()+"-", 0
	var folders []string
	for _, entry := range entries {
		if entry.IsDir() {
			folders = append(folders, entry.Name())
		} else {
			note(top.Remove(entry.Name()))
		}
	}
	for len(folders) > 0 {
		folder := folders[len(folders)-1]
		folders = folders[:len(folders)-1]
		up, err := emptyOneFolder(top, folder, func() string {
			moved++
			return prefix + strconv.Itoa(moved)
		})
		folders = append(folders, up...)
		note(err)
		note(top.Remove(folder))
	}
	return first
}

// emptyOneFolder deletes the files in a folder of top and moves its subfolders into top.
func emptyOneFolder(top *os.Root, name string, newName func() string) (moved []string, first error) {
	_ = top.Chmod(name, 0o700)
	folder, err := top.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = folder.Close() }()
	entries, err := readFolder(folder)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			if err := folder.Remove(entry.Name()); err != nil && first == nil {
				first = err
			}
			continue
		}
		_ = folder.Chmod(entry.Name(), 0o700)
		to := newName()
		if err := top.Rename(name+"/"+entry.Name(), to); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		moved = append(moved, to)
	}
	return moved, first
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
