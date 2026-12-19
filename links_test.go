package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	codeclarity "github.com/CodeClarityCE/utility-types/codeclarity_db"
	"github.com/google/uuid"
)

// linkRepo is a served repository holding one link to a file and one to a folder.
type linkRepo struct {
	download, target, bare, url, commit string
	org                                 uuid.UUID
	project                             codeclarity.Project
	integration                         codeclarity.Integration
}

func newLinkRepo(t *testing.T) linkRepo {
	t.Helper()
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "other.json"), []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	download := t.TempDir()
	t.Setenv("DOWNLOAD_PATH", download)
	srv := newGitServer(t, nil)
	trustServers(t)
	fakeDNS(t, map[string]string{"gitlab.internal": "127.0.0.1"})
	t.Setenv(allowedPrivateHostsEnv, "gitlab.internal")
	host := "gitlab.internal:" + srv.port(t)

	work := t.TempDir()
	run(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "package.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".gitattributes"), []byte("* symlinks text=auto\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"file": filepath.Join(target, "other.json"), "folder": target} {
		if err := os.Symlink(to, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	run(t, work, "add", ".")
	run(t, work, "commit", "-q", "-m", "init")
	bare := filepath.Join(srv.root, "repo.git")
	run(t, "", "clone", "-q", "--bare", work, bare)
	run(t, bare, "config", "uploadpack.allowFilter", "true")
	commit := run(t, work, "rev-parse", "HEAD")
	srv.addRepo(t, "parent", map[string]string{"package.json": "{}"}, "https://"+host+"/repo.git", commit)

	return linkRepo{
		download: download, target: target, commit: commit, org: uuid.New(),
		bare:        bare,
		url:         "https://" + host,
		project:     vcsProject("https://" + host + "/repo.git"),
		integration: gitlabIntegration(t, "https://"+host),
	}
}

// withoutCache sends the next download straight to the clone and fetch tiers.
func (r linkRepo) withoutCache(t *testing.T) {
	t.Helper()
	cache := filepath.Join(r.download, r.org.String(), "cache", r.project.Id.String())
	if err := os.MkdirAll(filepath.Dir(cache), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache+".unavailable", nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r linkRepo) analysis(commit string) codeclarity.Analysis {
	return codeclarity.Analysis{Id: uuid.New(), Branch: "main", Commit: commit}
}

// olderCheckout makes a checkout with real links.
func (r linkRepo) olderCheckout(t *testing.T, analysis codeclarity.Analysis) {
	t.Helper()
	dest := projectSourcePath(r.download, r.org, r.project, analysis)
	run(t, "", "-c", "core.symlinks=true", "clone", "-q", r.bare, dest)
	run(t, dest, "config", "core.symlinks", "true")
	if _, err := os.ReadFile(filepath.Join(dest, "folder", "other.json")); err != nil { //nolint:gosec // G304: the test's own files
		t.Fatalf("the checkout has no working link: %v", err)
	}
}

// check runs the analysis and checks the links under sub are plain files.
func (r linkRepo) check(t *testing.T, analysis codeclarity.Analysis, sub string) {
	t.Helper()
	if err := Git(analysis, r.project, r.integration, r.org); err != nil {
		t.Fatalf("Git: %v", err)
	}
	dest := projectSourcePath(r.download, r.org, r.project, analysis)
	if err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&os.ModeSymlink != 0 {
			t.Errorf("%s is a link", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"file": filepath.Join(r.target, "other.json"), "folder": r.target} {
		got, err := os.ReadFile(filepath.Join(dest, sub, name)) //nolint:gosec // G304: the test's own files
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want the plain text %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, sub, "folder", "other.json")); err == nil {
		t.Error("folder is not a plain file")
	}
	if got, err := os.ReadFile(filepath.Join(r.target, "other.json")); err != nil || string(got) != "target" { //nolint:gosec // G304: the test's own files
		t.Errorf("the target changed: %q, %v", got, err)
	}
}

func TestEveryRouteWritesLinksAsPlainFiles(t *testing.T) {
	failing := func(t *testing.T, words ...string) {
		t.Helper()
		recordGitFailing(t, func(args []string) bool {
			return !slices.ContainsFunc(words, func(w string) bool { return !slices.Contains(args, w) })
		})
	}
	t.Run("cached branch", func(t *testing.T) {
		r := newLinkRepo(t)
		r.check(t, r.analysis(""), "")
	})
	t.Run("cached commit", func(t *testing.T) {
		r := newLinkRepo(t)
		r.check(t, r.analysis(r.commit), "")
	})
	t.Run("plain clone", func(t *testing.T) {
		r := newLinkRepo(t)
		r.withoutCache(t)
		r.check(t, r.analysis(""), "")
	})
	t.Run("shallow commit fetch", func(t *testing.T) {
		r := newLinkRepo(t)
		r.withoutCache(t)
		failing(t, "--filter=blob:none")
		r.check(t, r.analysis(r.commit), "")
	})
	t.Run("blobless clone", func(t *testing.T) {
		r := newLinkRepo(t)
		r.withoutCache(t)
		failing(t, "fetch", "--depth")
		r.check(t, r.analysis(r.commit), "")
	})
	t.Run("submodule", func(t *testing.T) {
		r := newLinkRepo(t)
		r.project.Url = r.url + "/parent.git"
		r.check(t, r.analysis(""), "sub")
	})
}

func TestACheckoutWithLinksIsMadeAgain(t *testing.T) {
	for name, commit := range map[string]bool{"branch": false, "commit": true} {
		for _, cached := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				r := newLinkRepo(t)
				if !cached {
					r.withoutCache(t)
				}
				analysis := r.analysis("")
				if commit {
					analysis.Commit = r.commit
				}
				r.olderCheckout(t, analysis)
				r.check(t, analysis, "")
			})
		}
	}
}

func TestABranchBelowALinkReplacesIt(t *testing.T) {
	r := newLinkRepo(t)
	r.olderCheckout(t, r.analysis(""))
	analysis := r.analysis("")
	analysis.Branch = "main/folder/x"
	run(t, r.bare, "update-ref", "-d", "refs/heads/main")
	run(t, r.bare, "update-ref", "refs/heads/main/folder/x", r.commit)
	run(t, r.bare, "symbolic-ref", "HEAD", "refs/heads/main/folder/x")
	r.check(t, analysis, "")
	entries, err := os.ReadDir(r.target)
	if err != nil || len(entries) != 1 {
		t.Errorf("the target changed: %v, %v", entries, err)
	}
}

// hookReads calls before each time a folder is listed; its error replaces the listing.
func hookReads(t *testing.T, before func(folder string) error) {
	t.Helper()
	saved := readFolder
	readFolder = func(folder *os.Root) ([]fs.DirEntry, error) {
		if err := before(filepath.Base(folder.Name())); err != nil {
			return nil, err
		}
		return saved(folder)
	}
	t.Cleanup(func() { readFolder = saved })
}

// makeDeep makes a folder with the given levels of folders inside, the deepest first.
func makeDeep(t *testing.T, folder string, levels int) {
	t.Helper()
	if err := os.MkdirAll(folder, 0o750); err != nil {
		t.Fatal(err)
	}
	outer := folder + "-outer"
	for range levels {
		if err := os.Mkdir(outer, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(folder, filepath.Join(outer, "d")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(outer, folder); err != nil {
			t.Fatal(err)
		}
	}
}

func TestACheckoutSwappedDuringTheCheckIsCheckedAgain(t *testing.T) {
	v := newVolume(t)
	v.link(t, "main/b/link", "x")
	v.write(t, "new/package.json")
	swapped := false
	hookReads(t, func(folder string) error {
		if folder != "b" || swapped {
			return nil
		}
		swapped = true
		if err := os.Rename(filepath.Join(v.base, "main"), filepath.Join(v.base, "old")); err != nil {
			return err
		}
		return os.Rename(filepath.Join(v.base, "new"), filepath.Join(v.base, "main"))
	})
	if err := clearLinks(v.base, filepath.Join(v.base, "main")); err != nil || !swapped {
		t.Errorf("err = %v, swapped = %v", err, swapped)
	}
	if !v.has("main/package.json") {
		t.Error("the new checkout was removed")
	}
}

func TestACheckoutThatCannotBeCheckedIsRemoved(t *testing.T) {
	v := newVolume(t)
	v.write(t, "main/bad/package.json")
	hookReads(t, func(folder string) error {
		if folder == "bad" {
			return fs.ErrPermission
		}
		return nil
	})
	if err := clearLinks(v.base, filepath.Join(v.base, "main")); err != nil || v.has("main") {
		t.Errorf("err = %v, kept = %v", err, v.has("main"))
	}
}

func TestFolderDepthLimit(t *testing.T) {
	for levels, kept := range map[int]bool{maxFolderDepth: true, maxFolderDepth + 1: false, 20_000: false} {
		v := newVolume(t)
		makeDeep(t, filepath.Join(v.base, "main"), levels)
		if err := clearLinks(v.base, filepath.Join(v.base, "main")); err != nil || v.has("main") != kept {
			t.Errorf("%d levels: err = %v, kept = %v", levels, err, v.has("main"))
		}
		if entries, err := os.ReadDir(v.base); err != nil || len(entries) > 1 || !kept && len(entries) != 0 {
			t.Errorf("%d levels: left behind %v, %v", levels, entries, err)
		}
	}
}

func TestRunsAgainWithANameThatIsNotUTF8(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		r := newLinkRepo(t)
		work := filepath.Join(t.TempDir(), "work")
		run(t, "", "clone", "-q", r.bare, work)
		if err := os.Mkdir(filepath.Join(work, "caf\xe9"), 0o750); err != nil {
			t.Skipf("the file system refuses the name: %v", err)
		}
		if err := os.WriteFile(filepath.Join(work, "caf\xe9", "a\xff.json"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		run(t, work, "add", ".")
		run(t, work, "commit", "-q", "-m", "name")
		run(t, work, "push", "-q", "origin", "HEAD:main")
		analysis := r.analysis("")
		if pinned {
			analysis.Commit = run(t, work, "rev-parse", "HEAD")
		}
		for range 2 {
			r.check(t, analysis, "")
		}
		if _, err := os.Stat(filepath.Join(projectSourcePath(r.download, r.org, r.project, analysis), "caf\xe9", "a\xff.json")); err != nil {
			t.Error(err)
		}
	}
}

func TestClearLinksWhileTheCheckoutIsSwapped(t *testing.T) {
	v := newVolume(t)
	v.write(t, "main/package.json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			for i := range 20 {
				v.write(t, filepath.Join("next", strconv.Itoa(i), "package.json"))
			}
			if !v.has("main") {
				t.Error("the checkout was removed")
				return
			}
			_ = os.RemoveAll(filepath.Join(v.base, "main"))
			if err := os.Rename(filepath.Join(v.base, "next"), filepath.Join(v.base, "main")); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if err := clearLinks(v.base, filepath.Join(v.base, "main")); err != nil {
			t.Error(err)
			<-done
			return
		}
	}
}

func TestParallelRunsOfOneBranchWithLinks(t *testing.T) {
	r := newLinkRepo(t)
	r.olderCheckout(t, r.analysis(""))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := clearLinks(filepath.Join(r.download, r.org.String(), "projects", r.project.Id.String()), projectSourcePath(r.download, r.org, r.project, r.analysis(""))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r.check(t, r.analysis(""), "")
}
