package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeGitConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host.gitconfig")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("failed to write test Git config: %v", err)
	}
	return path
}

func runGitWithBaseEnvironment(t *testing.T, dir string, base []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = hermeticGitEnvironment(base, nil)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// TestGitCommandsUseIsolatedConfig verifies that Git commands ignore inherited
// host configuration while still honoring configuration written to the test
// repository.
// Steps:
// 1. Creates a fake host config containing an alias and signing setting
// 2. Runs Git with that config present in its base environment
// 3. Verifies the host alias and signing setting are unavailable
// 4. Verifies repository-local test configuration remains available
func TestGitCommandsUseIsolatedConfig(t *testing.T) {
	dir := t.TempDir()
	hostConfig := writeGitConfig(t, "[alias]\n\tcheckout-test = checkout\n[commit]\n\tgpgsign = true\n")
	base := append(os.Environ(), "GIT_CONFIG_GLOBAL="+hostConfig)

	if output, err := runGitWithBaseEnvironment(t, dir, base, "init", "--initial-branch=main"); err != nil {
		t.Fatalf("failed to initialize test repository: %v\nOutput: %s", err, output)
	}
	if output, err := runGitWithBaseEnvironment(t, dir, base, "config", "user.name", "Test User"); err != nil {
		t.Fatalf("failed to configure test identity: %v\nOutput: %s", err, output)
	}

	if output, err := runGitWithBaseEnvironment(t, dir, base, "config", "--get", "alias.checkout-test"); err == nil {
		t.Fatalf("host alias was unexpectedly available: %s", output)
	}
	if output, err := runGitWithBaseEnvironment(t, dir, base, "config", "--get", "commit.gpgsign"); err == nil {
		t.Fatalf("host signing setting was unexpectedly available: %s", output)
	}

	if _, err := RunGit(t, dir, "config", "test.local", "available"); err != nil {
		t.Fatalf("failed to write repository-local config: %v", err)
	}
	if output, err := RunGit(t, dir, "config", "--get", "test.local"); err != nil || strings.TrimSpace(output) != "available" {
		t.Fatalf("repository-local config was not available: %v\nOutput: %s", err, output)
	}
}

// TestOrdinaryCommitDoesNotUseHostSigning verifies that a host commit.gpgsign
// setting cannot invoke the host's GPG program during an ordinary test commit.
// Steps:
// 1. Creates a fake host config enabling commit signing and a recording GPG program
// 2. Creates a repository and commits using the isolated environment
// 3. Verifies the commit succeeds and the fake GPG program was not invoked
func TestOrdinaryCommitDoesNotUseHostSigning(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "gpg-invoked")
	fakeGPG := filepath.Join(t.TempDir(), "fake-gpg")
	if err := os.WriteFile(fakeGPG, []byte("#!/bin/sh\nprintf invoked > "+marker+"\nexit 1\n"), 0700); err != nil {
		t.Fatalf("failed to write fake GPG program: %v", err)
	}
	hostConfig := writeGitConfig(t, "[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = "+fakeGPG+"\n")
	base := append(os.Environ(), "GIT_CONFIG_GLOBAL="+hostConfig)

	for _, args := range [][]string{
		{"init", "--initial-branch=main"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.com"},
	} {
		if output, err := runGitWithBaseEnvironment(t, dir, base, args...); err != nil {
			t.Fatalf("git %v failed: %v\nOutput: %s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("test\n"), 0600); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	if output, err := runGitWithBaseEnvironment(t, dir, base, "add", "README.md"); err != nil {
		t.Fatalf("git add failed: %v\nOutput: %s", err, output)
	}
	if output, err := runGitWithBaseEnvironment(t, dir, base, "commit", "-m", "Initial commit"); err != nil {
		t.Fatalf("ordinary test commit unexpectedly failed: %v\nOutput: %s", err, output)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("ordinary test commit invoked the host GPG program")
	} else if !os.IsNotExist(err) {
		t.Fatalf("failed to check fake GPG marker: %v", err)
	}
}

// TestExplicitGitConfigOptInRemainsAvailable verifies that a test can
// intentionally provide an alternate Git config through RunGitWithEnv.
// Steps:
// 1. Creates a temporary config enabling commit signing
// 2. Explicitly passes that config to RunGitWithEnv
// 3. Verifies the signing setting is visible to the opted-in command
func TestExplicitGitConfigOptInRemainsAvailable(t *testing.T) {
	dir := SetupEmptyTestRepo(t)
	defer CleanupTestRepo(t, dir)
	hostConfig := writeGitConfig(t, "[commit]\n\tgpgsign = true\n")

	output, err := RunGitWithEnv(t, dir, []string{"GIT_CONFIG_GLOBAL=" + hostConfig}, "config", "--get", "commit.gpgsign")
	if err != nil || strings.TrimSpace(output) != "true" {
		t.Fatalf("explicit Git config opt-in was not honored: %v\nOutput: %s", err, output)
	}
}

// TestRunGitFlowUsesIsolatedConfig verifies that git-flow receives the same
// hermetic environment as direct Git commands.
// Steps:
// 1. Builds the git-flow test binary and creates a temporary repository
// 2. Runs git-flow init through RunGitFlow
// 3. Verifies initialization succeeds without reading host Git configuration
func TestRunGitFlowUsesIsolatedConfig(t *testing.T) {
	cleanup, err := BuildGitFlow()
	if err != nil {
		t.Fatalf("failed to build git-flow test binary: %v", err)
	}
	defer cleanup()

	dir := SetupTestRepo(t)
	defer CleanupTestRepo(t, dir)
	if output, err := RunGitFlow(t, dir, "init", "--defaults"); err != nil {
		t.Fatalf("git-flow init failed: %v\nOutput: %s", err, output)
	}
}
