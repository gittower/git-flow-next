package cmd_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gittower/git-flow-next/test/testutil"
)

// Tests must not inherit signing settings: a developer's configuration should
// not make an ordinary git-flow workflow require a key or invoke GPG. Running
// a fresh test process makes the hostile environment present before TestMain.
func TestGitFlowIgnoresInheritedSigning(t *testing.T) {
	const childEnv = "GIT_FLOW_TEST_SIGNING_CHILD"
	if os.Getenv(childEnv) == "1" {
		dir := testutil.SetupTestRepo(t)
		defer testutil.CleanupTestRepo(t, dir)

		for _, args := range [][]string{
			{"init", "--defaults"},
			{"feature", "start", "isolated"},
		} {
			if out, err := testutil.RunGitFlow(t, dir, args...); err != nil {
				t.Fatalf("git flow %v failed: %v\nOutput: %s", args, err, out)
			}
		}
		if err := testutil.WriteFile(t, dir, "change.txt", "change"); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "change.txt"}, {"commit", "-m", "Test change"}} {
			if out, err := testutil.RunGit(t, dir, args...); err != nil {
				t.Fatalf("git %v failed: %v\nOutput: %s", args, err, out)
			}
		}
		if out, err := testutil.RunGitFlow(t, dir, "feature", "finish", "isolated"); err != nil {
			t.Fatalf("feature finish failed: %v\nOutput: %s", err, out)
		}
		out, err := testutil.RunGit(t, dir, "show", "develop:change.txt")
		if err != nil || out != "change" {
			t.Fatalf("Feature change was not integrated into develop: %v\nOutput: %s", err, out)
		}
		out, err = testutil.RunGit(t, dir, "log", "-1", "--format=%G?")
		if err != nil || strings.TrimSpace(out) != "N" {
			t.Fatalf("Expected an unsigned merge commit: %v\nOutput: %s", err, out)
		}
		return
	}

	config := filepath.Join(t.TempDir(), "host-gitconfig")
	// A nonexistent signing program makes accidental use fail deterministically.
	if err := os.WriteFile(config, []byte("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = git-flow-nonexistent-gpg\n"), 0600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestGitFlowIgnoresInheritedSigning$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		childEnv+"=1",
		"GIT_CONFIG_GLOBAL="+config,
		"GIT_CONFIG_SYSTEM="+config,
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=commit.gpgsign",
		"GIT_CONFIG_VALUE_0=true",
		"GIT_CONFIG_KEY_1=gpg.program",
		"GIT_CONFIG_VALUE_1=git-flow-nonexistent-gpg",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Workflow inherited signing configuration: %v\nOutput: %s", err, out)
	}
}
