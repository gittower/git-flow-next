package cmd_test

import (
	"testing"

	"github.com/gittower/git-flow-next/test/testutil"
)

// setupQualifiedNameRepo initializes git-flow with defaults and starts the
// feature branch feature/f3, returning to develop afterwards.
func setupQualifiedNameRepo(t *testing.T) string {
	t.Helper()
	dir := testutil.SetupTestRepo(t)
	if output, err := testutil.RunGitFlow(t, dir, "init", "--defaults"); err != nil {
		t.Fatalf("Failed to initialize git-flow: %v\nOutput: %s", err, output)
	}
	if output, err := testutil.RunGitFlow(t, dir, "feature", "start", "f3"); err != nil {
		t.Fatalf("Failed to start feature: %v\nOutput: %s", err, output)
	}
	if output, err := testutil.RunGit(t, dir, "checkout", "develop"); err != nil {
		t.Fatalf("Failed to checkout develop: %v\nOutput: %s", err, output)
	}
	return dir
}

// TestDeleteAcceptsQualifiedName tests that delete accepts a branch name that
// already carries the type prefix.
// Steps:
// 1. Starts feature/f3
// 2. Runs 'git flow feature delete feature/f3'
// 3. Verifies feature/f3 is deleted
func TestDeleteAcceptsQualifiedName(t *testing.T) {
	t.Parallel()
	dir := setupQualifiedNameRepo(t)
	defer testutil.CleanupTestRepo(t, dir)

	output, err := testutil.RunGitFlow(t, dir, "feature", "delete", "feature/f3")
	if err != nil {
		t.Fatalf("Expected delete of qualified name to succeed: %v\nOutput: %s", err, output)
	}
	if testutil.BranchExists(t, dir, "feature/f3") {
		t.Error("Expected feature/f3 to be deleted")
	}
}

// TestDeleteQualifiedNameIgnoresBareBranch tests that an unprefixed branch of
// the same short name is not resolved in place of the typed branch.
// Steps:
// 1. Starts feature/f3 and creates a bare branch f3
// 2. Runs 'git flow feature delete f3'
// 3. Verifies feature/f3 is deleted and f3 is kept
func TestDeleteQualifiedNameIgnoresBareBranch(t *testing.T) {
	t.Parallel()
	dir := setupQualifiedNameRepo(t)
	defer testutil.CleanupTestRepo(t, dir)

	if output, err := testutil.RunGit(t, dir, "branch", "f3"); err != nil {
		t.Fatalf("Failed to create bare branch: %v\nOutput: %s", err, output)
	}
	output, err := testutil.RunGitFlow(t, dir, "feature", "delete", "f3")
	if err != nil {
		t.Fatalf("Expected delete to succeed: %v\nOutput: %s", err, output)
	}
	if testutil.BranchExists(t, dir, "feature/f3") {
		t.Error("Expected feature/f3 to be deleted")
	}
	if !testutil.BranchExists(t, dir, "f3") {
		t.Error("Expected bare branch f3 to be kept")
	}
}

// TestCheckoutAcceptsQualifiedName tests that checkout accepts a branch name
// that already carries the type prefix, both exactly and as a unique prefix.
// Steps:
// 1. Starts feature/f3
// 2. Runs 'git flow feature checkout feature/f3' and verifies the current branch
// 3. Returns to develop, runs 'git flow feature checkout feature/f' and verifies the current branch
func TestCheckoutAcceptsQualifiedName(t *testing.T) {
	t.Parallel()
	dir := setupQualifiedNameRepo(t)
	defer testutil.CleanupTestRepo(t, dir)

	for _, arg := range []string{"feature/f3", "feature/f"} {
		if output, err := testutil.RunGit(t, dir, "checkout", "develop"); err != nil {
			t.Fatalf("Failed to checkout develop: %v\nOutput: %s", err, output)
		}
		output, err := testutil.RunGitFlow(t, dir, "feature", "checkout", arg)
		if err != nil {
			t.Fatalf("Expected checkout of %q to succeed: %v\nOutput: %s", arg, err, output)
		}
		if current := testutil.GetCurrentBranch(t, dir); current != "feature/f3" {
			t.Errorf("checkout %q: expected current branch feature/f3, got %s", arg, current)
		}
	}
}

// TestRenameAcceptsQualifiedNames tests that rename accepts qualified old and
// new names.
// Steps:
// 1. Starts feature/f3
// 2. Runs 'git flow feature rename feature/f3 feature/f4'
// 3. Verifies feature/f4 exists and feature/f3 and feature/feature/f4 do not
func TestRenameAcceptsQualifiedNames(t *testing.T) {
	t.Parallel()
	dir := setupQualifiedNameRepo(t)
	defer testutil.CleanupTestRepo(t, dir)

	output, err := testutil.RunGitFlow(t, dir, "feature", "rename", "feature/f3", "feature/f4")
	if err != nil {
		t.Fatalf("Expected rename of qualified names to succeed: %v\nOutput: %s", err, output)
	}
	if !testutil.BranchExists(t, dir, "feature/f4") {
		t.Error("Expected feature/f4 to exist")
	}
	if testutil.BranchExists(t, dir, "feature/f3") {
		t.Error("Expected feature/f3 to be gone")
	}
	if testutil.BranchExists(t, dir, "feature/feature/f4") {
		t.Error("Expected no doubled-prefix branch feature/feature/f4")
	}
}

// TestUpdateAcceptsQualifiedName tests that update accepts a branch name that
// already carries the type prefix.
// Steps:
// 1. Starts feature/f3 and adds a commit to develop
// 2. Runs 'git flow feature update feature/f3'
// 3. Verifies feature/f3 contains the develop commit
func TestUpdateAcceptsQualifiedName(t *testing.T) {
	t.Parallel()
	dir := setupQualifiedNameRepo(t)
	defer testutil.CleanupTestRepo(t, dir)

	testutil.WriteFile(t, dir, "develop.txt", "develop content")
	if output, err := testutil.RunGit(t, dir, "add", "develop.txt"); err != nil {
		t.Fatalf("Failed to add file: %v\nOutput: %s", err, output)
	}
	if output, err := testutil.RunGit(t, dir, "commit", "-m", "Develop change"); err != nil {
		t.Fatalf("Failed to commit: %v\nOutput: %s", err, output)
	}

	output, err := testutil.RunGitFlow(t, dir, "feature", "update", "feature/f3")
	if err != nil {
		t.Fatalf("Expected update of qualified name to succeed: %v\nOutput: %s", err, output)
	}
	if _, err := testutil.RunGit(t, dir, "merge-base", "--is-ancestor", "develop", "feature/f3"); err != nil {
		t.Error("Expected feature/f3 to contain develop after update")
	}
}
