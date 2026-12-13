package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// sweptMarker on the download volume says its checkouts are tidy.
const sweptMarker = ".checkouts-swept"

// sweepCheckouts tidies the checkouts, once per download volume.
// Replicas take turns, so none works before a sweep. It fails only if the volume, the lock or the
// marker cannot be used. What it cannot check or remove is logged, and the next start tries again.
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
	logrus.Info("Tidying the download folder")
	s := &sweep{}
	if err := s.volume(downloadPath); err != nil {
		return err
	}
	log := logrus.WithFields(logrus.Fields{
		"projects": s.projects, "removed": s.removed, "failed": s.failed, "duration": time.Since(start).Round(time.Millisecond).String(),
	})
	if s.failed > 0 {
		log.Error("Some checkouts could not be checked or removed; the next start tries again")
		return nil
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil { //nolint:gosec // G703: DOWNLOAD_PATH is operator config
		return err
	}
	log.Info("Download folder tidied")
	return nil
}

func sweepDone(marker string) (bool, error) {
	_, err := os.Lstat(marker) //nolint:gosec // G703: DOWNLOAD_PATH is operator config
	if err == nil {
		return true, nil
	}
	return false, ignoreMissing(err)
}

// sweep counts what one pass over the volume did.
type sweep struct{ projects, removed, failed int }

// fail records a folder the sweep had to leave as it is.
func (s *sweep) fail(folder string, err error) {
	s.failed++
	logrus.WithError(err).WithField("folder", folder).Error("Could not check or remove a checkout")
}

// volume checks every {organization}/projects/{project} folder and nothing else.
func (s *sweep) volume(downloadPath string) error {
	root, err := os.OpenRoot(downloadPath)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := readFolder(root)
	if err != nil {
		return err
	}
	for _, organization := range s.idFolders(root, entries) {
		s.organization(root, organization)
	}
	return nil
}

func (s *sweep) organization(root *os.Root, name string) {
	name += "/projects"
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		err = errLinkedFolder
	}
	if err != nil {
		s.fail(filepath.Join(root.Name(), name), err)
		return
	}
	if !info.IsDir() {
		logrus.WithField("folder", filepath.Join(root.Name(), name)).Warn("Skipped: not a folder")
		return
	}
	projects, err := root.OpenRoot(name)
	if err != nil {
		s.fail(filepath.Join(root.Name(), name), err)
		return
	}
	defer func() { _ = projects.Close() }()
	entries, err := readFolder(projects)
	if err != nil {
		s.fail(projects.Name(), err)
		return
	}
	for _, project := range s.idFolders(projects, entries) {
		s.project(projects, project)
	}
}

// errLinkedFolder is for an organization or project folder that is a link, which is never followed.
var errLinkedFolder = errors.New("the folder is a link")

// idFolders names the subfolders of parent that are named by an id.
func (s *sweep) idFolders(parent *os.Root, entries []fs.DirEntry) []string {
	var folders []string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case uuid.Validate(name) != nil:
		case entry.IsDir():
			folders = append(folders, name)
		case entry.Type()&fs.ModeSymlink != 0:
			s.fail(filepath.Join(parent.Name(), name), errLinkedFolder)
		default:
			logrus.WithField("folder", filepath.Join(parent.Name(), name)).Warn("Skipped: not a folder")
		}
	}
	return folders
}

// project checks each top folder of one project, which is a checkout or holds the branches below it.
func (s *sweep) project(projects *os.Root, name string) {
	s.projects++
	project, err := projects.OpenRoot(name)
	if err != nil {
		if ignoreMissing(err) != nil {
			s.fail(filepath.Join(projects.Name(), name), err)
		}
		return
	}
	defer func() { _ = project.Close() }()
	entries, err := readFolder(project)
	if err != nil {
		s.fail(project.Name(), err)
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), removedPrefix) {
			deleteAside(project, entry.Name())
			continue
		}
		removed, err := cleanCheckout(project, entry.Name())
		if err != nil {
			s.fail(filepath.Join(project.Name(), entry.Name()), err)
		} else if removed {
			s.removed++
		}
	}
}
