package cmd_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gittower/git-flow-next/test/testutil"
)

// Conflicting edits to the same note must stop synchronization and leave the
// remote note intact. Silently forcing either contributor's text would lose work.
func TestNotePublishRefusesConflictingEdits(t *testing.T) {
	dir, remote := testutil.SetupTestRepoWithRemote(t)
	defer testutil.CleanupTestRepo(t, dir)
	defer testutil.CleanupTestRepo(t, remote)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "first", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "original", "HEAD"); err != nil {
		t.Fatalf("add note: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "publish", "first"); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	other := filepath.Join(t.TempDir(), "clone")
	if out, err := testutil.RunGit(t, dir, "clone", remote, other); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"config", "user.name", "Test User"}, {"config", "user.email", "test@example.com"}} {
		if out, err := testutil.RunGit(t, other, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if out, err := testutil.RunGitFlow(t, other, "init", "--defaults"); err != nil {
		t.Fatalf("init clone: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, other, "feature", "track", "first"); err != nil {
		t.Fatalf("track: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-f", "-m", "remote version", "feature/first"); err != nil {
		t.Fatalf("edit remote version: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "push", "origin", "refs/notes/commits"); err != nil {
		t.Fatalf("push remote version: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, other, "notes", "add", "-f", "-m", "local version", "feature/first"); err != nil {
		t.Fatalf("edit local version: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, other, "feature", "start", "second", "--note", "--no-fetch"); err != nil {
		t.Fatalf("start second: %v\n%s", err, out)
	}
	out, err := testutil.RunGitFlow(t, other, "feature", "publish", "second")
	if err == nil || !strings.Contains(strings.ToLower(out), "notes") {
		t.Fatalf("expected a notes synchronization failure: %v\n%s", err, out)
	}
	remoteNote, err := testutil.RunGit(t, remote, "notes", "show", "feature/first")
	if err != nil || strings.TrimSpace(remoteNote) != "remote version" {
		t.Fatalf("remote note was lost: %v\n%s", err, remoteNote)
	}
}

// A branch used only for notes still needs a destination when finished with
// squash; otherwise a valid note would be stranded on the deleted topic branch.
func TestSquashFinishNoteOnlyBranch(t *testing.T) {
	dir := initWorktreeRepo(t)
	defer testutil.CleanupTestRepo(t, dir)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "note-only", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "context", "HEAD"); err != nil {
		t.Fatalf("add note: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "finish", "note-only", "--squash"); err != nil {
		t.Fatalf("finish: %v\n%s", err, out)
	}
	note, err := testutil.RunGit(t, dir, "notes", "show", "develop")
	if err != nil || strings.TrimSpace(note) != "context" {
		t.Fatalf("note missing on squash commit: %v\n%s", err, note)
	}
}
