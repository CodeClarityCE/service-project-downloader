package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

// sweepNextToAGoodProject sweeps a volume holding a good checkout beside what arrange adds.
func sweepNextToAGoodProject(t *testing.T, arrange func(v volume)) volume {
	t.Helper()
	v := newVolume(t)
	good := []string{
		filepath.Join(v.org, "projects", uuid.NewString(), "main", "package.json"),
		filepath.Join(uuid.NewString(), "projects", uuid.NewString(), "main", "package.json"),
	}
	for _, name := range good {
		v.write(t, name)
	}
	linked := filepath.Join(uuid.NewString(), "projects", uuid.NewString(), "main")
	v.link(t, filepath.Join(linked, "link"), "x")
	arrange(v)
	if err := sweepCheckouts(t.Context(), v.base); err != nil {
		t.Fatalf("the service does not start: %v", err)
	}
	for _, name := range good {
		if !v.has(name) {
			t.Errorf("%s is gone", name)
		}
	}
	if v.has(linked) {
		t.Error("the sweep stopped before a checkout with a link")
	}
	return v
}

func TestABadCheckoutIsRemovedAndTheSweepGoesOn(t *testing.T) {
	cases := map[string]func(v volume, checkout string){
		"too deep":   func(v volume, checkout string) { makeDeep(t, filepath.Join(v.base, checkout), 5_000) },
		"unreadable": func(v volume, checkout string) { v.write(t, filepath.Join(checkout, "bad", "package.json")) },
		"link below a name that is not UTF-8": func(v volume, checkout string) {
			v.link(t, filepath.Join(checkout, "caf\xe9", "link"), "x")
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			hookReads(t, func(folder string) error {
				if folder == "bad" {
					return syscall.EIO
				}
				return nil
			})
			v := sweepNextToAGoodProject(t, func(v volume) { arrange(v, filepath.Join(v.project, "main")) })
			if v.has(filepath.Join(v.project, "main")) || !v.has(sweptMarker) {
				t.Errorf("kept = %v, marked = %v", v.has(filepath.Join(v.project, "main")), v.has(sweptMarker))
			}
		})
	}
}

func TestNamesThatAreNotUTF8AreKept(t *testing.T) {
	name := ""
	v := sweepNextToAGoodProject(t, func(v volume) {
		name = filepath.Join(v.project, "main", "caf\xe9", "a\xff.json")
		v.write(t, name)
	})
	if !v.has(name) || !v.has(sweptMarker) {
		t.Errorf("kept = %v, marked = %v", v.has(name), v.has(sweptMarker))
	}
}

func TestStrayFilesAreSkipped(t *testing.T) {
	var strays []string
	v := sweepNextToAGoodProject(t, func(v volume) {
		strays = []string{uuid.NewString(), v.project, filepath.Join(uuid.NewString(), "projects")}
		for _, name := range strays {
			v.write(t, name)
		}
	})
	for _, name := range append(strays, sweptMarker) {
		if !v.has(name) {
			t.Errorf("%s is missing", name)
		}
	}
}

func TestLinkedProjectFoldersAreLeftForTheNextStart(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "kept.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, level := range []string{"organization", "projects", "project"} {
		v := sweepNextToAGoodProject(t, func(v volume) {
			name := map[string]string{"organization": uuid.NewString(), "projects": filepath.Join(uuid.NewString(), "projects"), "project": v.project}[level]
			v.link(t, name, target)
		})
		if v.has(sweptMarker) {
			t.Errorf("%s: marked as complete", level)
		}
	}
	if _, err := os.Stat(filepath.Join(target, "kept.json")); err != nil {
		t.Error(err)
	}
}

func TestACheckoutThatCannotBeMovedIsLeftForTheNextStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	var project string
	v := sweepNextToAGoodProject(t, func(v volume) {
		v.link(t, filepath.Join(v.project, "main", "link"), "x")
		project = filepath.Join(v.base, v.project)
		if err := os.Chmod(project, 0o500); err != nil { //nolint:gosec // G302: a folder the test cannot write
			t.Fatal(err)
		}
	})
	if v.has(sweptMarker) {
		t.Error("marked as complete")
	}
	if err := clearLinks(project, filepath.Join(project, "main")); err == nil {
		t.Error("a run may use the checkout")
	}
	if err := os.Chmod(project, 0o700); err != nil { //nolint:gosec // G302: the test's own folder
		t.Fatal(err)
	}
	v.sweep(t)
	if v.has(filepath.Join(v.project, "main")) {
		t.Error("the next start kept it")
	}
}

func TestSweepFailsWithoutALockOrMarker(t *testing.T) {
	t.Run("lock", func(t *testing.T) {
		v := newVolume(t)
		v.write(t, sweptMarker+".lock/x")
		if err := sweepCheckouts(t.Context(), v.base); err == nil || v.has(sweptMarker) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("volume", func(t *testing.T) {
		v := newVolume(t)
		hookReads(t, func(string) error { return syscall.EIO })
		if err := sweepCheckouts(t.Context(), v.base); err == nil || v.has(sweptMarker) {
			t.Errorf("err = %v", err)
		}
	})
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
