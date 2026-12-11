package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// sweptMarker on the download volume says every checkout there has been checked.
const sweptMarker = ".checkouts-swept"

// sweepCheckouts removes the checkouts that hold a link, once per download volume.
// Replicas take turns, so none works before a complete sweep.
func sweepCheckouts(ctx context.Context, downloadPath string) error {
	marker := filepath.Join(downloadPath, sweptMarker)
	if done, err := sweepDone(marker); err != nil || done {
		return err
	}
	if _, err := os.Stat(downloadPath); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: DOWNLOAD_PATH is operator config
		return nil
	}
	unlock, err := acquireCacheLock(ctx, marker+".lock")
	if err != nil {
		return fmt.Errorf("lock the download folder: %w", err)
	}
	defer unlock()
	if done, err := sweepDone(marker); err != nil || done {
		return err
	}

	start := time.Now()
	logrus.Info("Checking older checkouts")
	removed, projects, err := sweepVolume(downloadPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil { //nolint:gosec // G703: DOWNLOAD_PATH is operator config
		return err
	}
	logrus.WithFields(logrus.Fields{
		"projects": projects, "removed": removed, "duration": time.Since(start).Round(time.Millisecond).String(),
	}).Info("Older checkouts checked")
	return nil
}

func sweepDone(marker string) (bool, error) {
	_, err := os.Lstat(marker) //nolint:gosec // G703: DOWNLOAD_PATH is operator config
	if err == nil {
		return true, nil
	}
	return false, ignoreMissing(err)
}

// sweepVolume checks every {organization}/projects/{project} folder and nothing else.
func sweepVolume(downloadPath string) (removed, projects int, err error) {
	root, err := os.OpenRoot(downloadPath)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = root.Close() }()

	organizations, err := idFolders(root, ".")
	if err != nil {
		return 0, 0, err
	}
	for _, organization := range organizations {
		folders, err := idFolders(root, path.Join(organization, "projects"))
		if err != nil {
			return removed, projects, err
		}
		for _, folder := range folders {
			n, err := sweepProject(root, folder)
			removed += n
			if err != nil {
				return removed, projects, fmt.Errorf("check %s: %w", folder, err)
			}
			projects++
		}
	}
	return removed, projects, nil
}

// idFolders lists the subfolders of parent named by an id; a missing parent has none.
func idFolders(root *os.Root, parent string) ([]string, error) {
	info, err := root.Lstat(parent)
	if err != nil {
		return nil, ignoreMissing(err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", parent)
	}
	entries, err := fs.ReadDir(root.FS(), parent)
	if err != nil {
		return nil, ignoreMissing(err)
	}
	var folders []string
	for _, entry := range entries {
		if uuid.Validate(entry.Name()) != nil {
			continue
		}
		name := path.Join(parent, entry.Name())
		if !entry.IsDir() {
			return nil, fmt.Errorf("%s is not a folder", name)
		}
		folders = append(folders, name)
	}
	return folders, nil
}

// sweepProject removes each checkout of one project that holds a link, with its whole top folder.
func sweepProject(root *os.Root, folder string) (removed int, err error) {
	project, err := root.OpenRoot(folder)
	if err != nil {
		return 0, ignoreMissing(err)
	}
	defer func() { _ = project.Close() }()

	entries, err := fs.ReadDir(project.FS(), ".")
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, removedPrefix) {
			if err := project.RemoveAll(name); err != nil {
				return removed, err
			}
			continue
		}
		found := entry.Type()&fs.ModeSymlink != 0
		if !found {
			if found, err = holdsLink(project.FS(), name); err != nil {
				return removed, err
			}
		}
		if !found {
			continue
		}
		if err := removeCheckout(project, name); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
