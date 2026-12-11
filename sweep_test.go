package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// volume is a download folder with one project.
type volume struct{ base, org, project string }

func newVolume(t *testing.T) volume {
	t.Helper()
	v := volume{base: t.TempDir(), org: uuid.NewString()}
	v.project = filepath.Join(v.org, "projects", uuid.NewString())
	return v
}

func (v volume) write(t *testing.T, name string) {
	t.Helper()
	file := filepath.Join(v.base, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (v volume) link(t *testing.T, name, to string) {
	t.Helper()
	path := filepath.Join(v.base, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(to, path); err != nil {
		t.Fatal(err)
	}
}

func (v volume) has(name string) bool {
	_, err := os.Lstat(filepath.Join(v.base, name))
	return err == nil
}

func (v volume) sweep(t *testing.T) {
	t.Helper()
	if err := sweepCheckouts(t.Context(), v.base); err != nil {
		t.Fatal(err)
	}
	if !v.has(sweptMarker) {
		t.Error("the sweep left no marker")
	}
}

func TestSweepRemovesOnlyCheckoutsWithALink(t *testing.T) {
	v := newVolume(t)
	shared := t.TempDir()
	if err := os.WriteFile(filepath.Join(shared, "kept.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	const commit = "0123456789abcdef0123456789abcdef01234567"
	for _, checkout := range []string{"main", commit, "feature/login"} {
		v.write(t, filepath.Join(v.project, checkout, "package.json"))
		v.link(t, filepath.Join(v.project, checkout, "deep/er/yarn.lock"), filepath.Join(shared, "kept.json"))
	}
	v.link(t, filepath.Join(v.project, "linked"), shared)
	v.write(t, filepath.Join(v.project, removedPrefix+"x", "package.json"))

	user, upload := uuid.NewString(), uuid.NewString()
	kept := []string{
		filepath.Join(v.project, "dev", "package.json"),
		filepath.Join(v.org, "projects", uuid.NewString(), "main", "package.json"),
		filepath.Join(user, upload, "archive.zip"),
		"notes/projects/readme.txt",
	}
	for _, name := range kept {
		v.write(t, name)
	}
	links := []string{
		filepath.Join(v.org, "cache", filepath.Base(v.project)+".git", "link"),
		filepath.Join(user, upload, "link"),
		"lost+found/link",
	}
	for _, name := range links {
		v.link(t, name, shared)
	}

	v.sweep(t)

	for _, name := range append(kept, links...) {
		if !v.has(name) {
			t.Errorf("%s is gone", name)
		}
	}
	entries, err := os.ReadDir(filepath.Join(v.base, v.project))
	if err != nil || len(entries) != 1 || entries[0].Name() != "dev" {
		t.Errorf("left in the project: %v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(shared, "kept.json")); err != nil {
		t.Errorf("the target changed: %v", err)
	}
}

func TestSweepRunsOnce(t *testing.T) {
	v := newVolume(t)
	v.sweep(t)
	later := filepath.Join(v.project, "main", "link")
	v.link(t, later, "x")
	v.sweep(t)
	if !v.has(later) {
		t.Error("the second start swept again")
	}
}

func TestSweepWithoutADownloadFolder(t *testing.T) {
	if err := sweepCheckouts(t.Context(), filepath.Join(t.TempDir(), "none")); err != nil {
		t.Fatal(err)
	}
}

func TestReplicasSweepTogether(t *testing.T) {
	v := newVolume(t)
	for range 50 {
		v.link(t, filepath.Join(v.org, "projects", uuid.NewString(), "main", "link"), "x")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := sweepCheckouts(t.Context(), v.base); err != nil {
				t.Error(err)
			}
			// No replica goes on while a link is left.
			_ = filepath.WalkDir(v.base, func(path string, d fs.DirEntry, _ error) error {
				if d != nil && d.Type()&fs.ModeSymlink != 0 {
					t.Errorf("%s is left", path)
				}
				return nil
			})
		})
	}
	wg.Wait()
}

func TestAnIncompleteSweepFailsWithoutAMarker(t *testing.T) {
	cases := map[string]func(t *testing.T, v volume){
		"projects is a file":      func(t *testing.T, v volume) { v.write(t, filepath.Join(v.org, "projects")) },
		"projects is a link":      func(t *testing.T, v volume) { v.link(t, filepath.Join(v.org, "projects"), t.TempDir()) },
		"organization is a link":  func(t *testing.T, v volume) { v.link(t, v.org, t.TempDir()) },
		"project is a link":       func(t *testing.T, v volume) { v.link(t, v.project, t.TempDir()) },
		"marker cannot be locked": func(t *testing.T, v volume) { v.write(t, sweptMarker+".lock/x") },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			v := newVolume(t)
			arrange(t, v)
			if err := sweepCheckouts(t.Context(), v.base); err == nil {
				t.Error("no error")
			}
			if v.has(sweptMarker) {
				t.Error("marked as complete")
			}
		})
	}
	t.Run("stopped while waiting", func(t *testing.T) {
		v := newVolume(t)
		unlock, err := acquireCacheLock(t.Context(), filepath.Join(v.base, sweptMarker+".lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := sweepCheckouts(ctx, v.base); err == nil || v.has(sweptMarker) {
			t.Errorf("err = %v", err)
		}
	})
}
