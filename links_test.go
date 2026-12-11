package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	codeclarity "github.com/CodeClarityCE/utility-types/codeclarity_db"
	"github.com/google/uuid"
)

// linkRepo is a served repository holding one link to a file and one to a directory outside it.
type linkRepo struct {
	download, outside, bare, url, commit string
	org                                  uuid.UUID
	project                              codeclarity.Project
	integration                          codeclarity.Integration
}

func newLinkRepo(t *testing.T) linkRepo {
	t.Helper()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "other.json"), []byte("outside"), 0o600); err != nil {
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
	for name, target := range map[string]string{"file": filepath.Join(outside, "other.json"), "folder": outside} {
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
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
		download: download, outside: outside, commit: commit, org: uuid.New(),
		bare:        bare,
		url:         "https://" + host,
		project:     vcsProject("https://" + host + "/repo.git"),
		integration: gitlabIntegration("https://" + host),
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

// olderCheckout leaves a checkout with real links, as earlier versions made them.
func (r linkRepo) olderCheckout(t *testing.T, analysis codeclarity.Analysis) {
	t.Helper()
	dest := projectSourcePath(r.download, r.org, r.project, analysis)
	run(t, "", "-c", "core.symlinks=true", "clone", "-q", r.bare, dest)
	run(t, dest, "config", "core.symlinks", "true")
	if _, err := os.ReadFile(filepath.Join(dest, "folder", "other.json")); err != nil { //nolint:gosec // G304: the test's own files
		t.Fatalf("the older checkout has no working link: %v", err)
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
	for name, want := range map[string]string{"file": filepath.Join(r.outside, "other.json"), "folder": r.outside} {
		got, err := os.ReadFile(filepath.Join(dest, sub, name)) //nolint:gosec // G304: the test's own files
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want the plain text %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, sub, "folder", "other.json")); err == nil {
		t.Error("a file outside the checkout is readable through it")
	}
	if got, err := os.ReadFile(filepath.Join(r.outside, "other.json")); err != nil || string(got) != "outside" { //nolint:gosec // G304: the test's own files
		t.Errorf("the file outside changed: %q, %v", got, err)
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

func TestOlderCheckoutsAreNotReusedWithTheirLinks(t *testing.T) {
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

func TestABranchBelowAnOlderLinkIsWrittenInTheProject(t *testing.T) {
	// A clone into a parent link would land outside, so the branch folder replaces the link.
	r := newLinkRepo(t)
	r.olderCheckout(t, r.analysis(""))
	analysis := r.analysis("")
	analysis.Branch = "main/folder/x"
	run(t, r.bare, "update-ref", "-d", "refs/heads/main")
	run(t, r.bare, "update-ref", "refs/heads/main/folder/x", r.commit)
	run(t, r.bare, "symbolic-ref", "HEAD", "refs/heads/main/folder/x")
	r.check(t, analysis, "")
	entries, err := os.ReadDir(r.outside)
	if err != nil || len(entries) != 1 {
		t.Errorf("files were written outside the project: %v, %v", entries, err)
	}
}
