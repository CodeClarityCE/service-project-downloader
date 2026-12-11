package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A stand-in git that prints its environment shows what every git command is given.
func TestGitCommandsGetNoServiceSecrets(t *testing.T) {
	bin := t.TempDir()
	out := filepath.Join(bin, "env.txt")
	script := "#!/bin/sh\nenv >\"$GIT_ENV_OUT\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the stand-in must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_ENV_OUT", out)
	for _, name := range []string{"SECRETS_ENCRYPTION_KEY", "PG_DB_PASSWORD", "AMQP_PASSWORD", "NVD_API_KEY", "VULNERABILITY_LOOKUP_API_KEY"} {
		t.Setenv(name, "v-service-secret")
	}
	kept := []string{
		"HOME=/home/someone",
		"HTTPS_PROXY=http://proxy.example.com:3128",
		"NO_PROXY=localhost",
		"SSL_CERT_FILE=/certs/ca.pem",
		"GIT_SSL_CAINFO=/certs/git-ca.pem",
	}
	for _, pair := range kept {
		name, value, _ := strings.Cut(pair, "=")
		t.Setenv(name, value)
	}

	ctx := context.Background()
	prompts := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "GCM_INTERACTIVE=never"}
	for name, tc := range map[string]struct {
		run  func()
		want []string
	}{
		"runGit":       {func() { _ = runGit(ctx, "", "status") }, prompts},
		"runGitEnv":    {func() { _ = runGitEnv(ctx, "", []string{"GIT_ALLOW_PROTOCOL=https"}, "fetch") }, append(slices.Clone(prompts), "GIT_ALLOW_PROTOCOL=https")},
		"gitOutput":    {func() { _, _ = gitOutput(ctx, "", "rev-parse") }, prompts},
		"checkedOutAt": {func() { checkedOutAt(ctx, bin, "abc") }, nil},
	} {
		_ = os.Remove(out)
		tc.run()
		printed, err := os.ReadFile(out) //nolint:gosec // G304: a file in the test's own directory
		if err != nil {
			t.Fatalf("%s: the stand-in git did not run: %v", name, err)
		}
		if strings.Contains(string(printed), "v-service-secret") {
			t.Errorf("%s: git inherits a service secret", name)
		}
		lines := strings.Split(string(printed), "\n")
		for _, want := range append(slices.Clone(kept), tc.want...) {
			if !slices.Contains(lines, want) {
				t.Errorf("%s: git does not get %s", name, want)
			}
		}
	}
}
