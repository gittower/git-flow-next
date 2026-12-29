package cmd_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gittower/git-flow-next/test/testutil"
)

// An opted-in branch must carry a separate empty commit and the supplied note:
// this gives branch metadata an attachment without changing project files.
func TestStartWithNoteTemplate(t *testing.T) {
	dir := initWorktreeRepo(t)
	defer testutil.CleanupTestRepo(t, dir)
	template := filepath.Join(dir, "note-template")
	if err := os.WriteFile(template, []byte("Purpose: test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.RunGit(t, dir, "config", "gitflow.notes.template", template); err != nil {
		t.Fatalf("configure template: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
		t.Fatalf("start with note: %v\n%s", err, out)
	}
	parents, err := testutil.RunGit(t, dir, "rev-list", "--count", "develop..feature/example")
	if err != nil || strings.TrimSpace(parents) != "1" {
		t.Fatalf("expected one anchor commit: %v\n%s", err, parents)
	}
	subject, err := testutil.RunGit(t, dir, "log", "-1", "--format=%s", "feature/example")
	if err != nil || strings.TrimSpace(subject) != "docs(git): note anchor for branch feature/example" {
		t.Fatalf("unexpected anchor commit subject: %v\n%s", err, subject)
	}
	diff, err := testutil.RunGit(t, dir, "diff", "--stat", "develop", "feature/example")
	if err != nil || strings.TrimSpace(diff) != "" {
		t.Fatalf("anchor must not change files: %v\n%s", err, diff)
	}
	note, err := testutil.RunGit(t, dir, "notes", "show", "feature/example")
	if err != nil || strings.TrimSpace(note) != "Purpose: test" {
		t.Fatalf("expected template on anchor: %v\n%s", err, note)
	}
}

// Defaults must be opt-in and overridable per branch, including when the new
// branch lives in another worktree; otherwise enabling notes changes unrelated
// histories or anchors the wrong checkout.
func TestStartNoteSelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config []string
		flags  []string
		anchor bool
	}{
		{name: "default off"},
		{name: "explicit", flags: []string{"--note"}, anchor: true},
		{name: "global", config: []string{"gitflow.notes.enabled", "true"}, anchor: true},
		{name: "type", config: []string{"gitflow.branch.feature.note", "true"}, anchor: true},
		{name: "override", config: []string{"gitflow.notes.enabled", "true"}, flags: []string{"--no-note"}},
		{name: "explicit false", config: []string{"gitflow.notes.enabled", "true"}, flags: []string{"--note=false"}},
		{name: "worktree", flags: []string{"--note", "--worktree"}, anchor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := initWorktreeRepo(t)
			defer testutil.CleanupTestRepo(t, dir)
			defer os.RemoveAll(worktreeRootFor(dir))
			if len(tc.config) > 0 {
				if out, err := testutil.RunGit(t, dir, "config", tc.config[0], tc.config[1]); err != nil {
					t.Fatalf("configure: %v\n%s", err, out)
				}
			}
			args := append([]string{"feature", "start", "example"}, tc.flags...)
			if out, err := testutil.RunGitFlow(t, dir, args...); err != nil {
				t.Fatalf("start: %v\n%s", err, out)
			}
			count, err := testutil.RunGit(t, dir, "rev-list", "--count", "develop..feature/example")
			want := "0"
			if tc.anchor {
				want = "1"
			}
			if err != nil || strings.TrimSpace(count) != want {
				t.Fatalf("expected %s commits: %v\n%s", want, err, count)
			}
		})
	}
}

// The anchor must not consume a user's staged work; it is metadata only and
// should leave the index available for the user's own commit.
func TestNoteAnchorLeavesStagedChangesAlone(t *testing.T) {
	dir := initWorktreeRepo(t)
	defer testutil.CleanupTestRepo(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("in progress\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.RunGit(t, dir, "add", "staged.txt"); err != nil {
		t.Fatalf("stage: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	diff, err := testutil.RunGit(t, dir, "diff", "--cached", "--name-only")
	if err != nil || strings.TrimSpace(diff) != "staged.txt" {
		t.Fatalf("staged change not preserved: %v\n%s", err, diff)
	}
	diff, err = testutil.RunGit(t, dir, "diff", "--name-only", "develop", "feature/example")
	if err != nil || strings.TrimSpace(diff) != "" {
		t.Fatalf("anchor included staged change: %v\n%s", err, diff)
	}
}

// Updating a feature must retain its note even when rebasing replaces commit
// IDs; the note is branch metadata, not disposable metadata on the old commit.
func TestNoteSurvivesRebaseUpdate(t *testing.T) {
	dir := initWorktreeRepo(t)
	defer testutil.CleanupTestRepo(t, dir)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "branch context", "HEAD"); err != nil {
		t.Fatalf("add note: %v\n%s", err, out)
	}
	for _, args := range [][]string{
		{"checkout", "develop"},
		{"commit", "--allow-empty", "-m", "advance develop"},
		{"checkout", "feature/example"},
	} {
		if out, err := testutil.RunGit(t, dir, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "update", "example", "--rebase"); err != nil {
		t.Fatalf("update: %v\n%s", err, out)
	}
	note, err := testutil.RunGit(t, dir, "notes", "show", "feature/example")
	if err != nil || strings.TrimSpace(note) != "branch context" {
		t.Fatalf("note missing from rebased anchor: %v\n%s", err, note)
	}
}

// Finish must retain branch context both when commits are rewritten and when
// squash replaces the whole branch with one commit on the parent.
func TestNoteSurvivesFinishStrategies(t *testing.T) {
	for _, strategy := range []string{"rebase", "squash"} {
		t.Run(strategy, func(t *testing.T) {
			dir := initWorktreeRepo(t)
			defer testutil.CleanupTestRepo(t, dir)
			if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
				t.Fatalf("start: %v\n%s", err, out)
			}
			if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "branch context", "HEAD"); err != nil {
				t.Fatalf("add note: %v\n%s", err, out)
			}
			if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("change\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"add", "feature.txt"},
				{"commit", "-m", "feature change"},
				{"checkout", "develop"},
				{"commit", "--allow-empty", "-m", "advance develop"},
				{"checkout", "feature/example"},
			} {
				if out, err := testutil.RunGit(t, dir, args...); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			if out, err := testutil.RunGitFlow(t, dir, "feature", "finish", "example", "--"+strategy); err != nil {
				t.Fatalf("finish: %v\n%s", err, out)
			}
			target := "develop"
			if strategy == "rebase" {
				out, err := testutil.RunGit(t, dir, "log", "--format=%H", "--fixed-strings", "--grep=docs(git): note anchor for branch feature/example", "develop")
				if err != nil || strings.TrimSpace(out) == "" {
					t.Fatalf("find rewritten anchor: %v\n%s", err, out)
				}
				target = strings.TrimSpace(out)
			}
			note, err := testutil.RunGit(t, dir, "notes", "show", target)
			if err != nil || strings.TrimSpace(note) != "branch context" {
				t.Fatalf("note missing after %s finish: %v\n%s", strategy, err, note)
			}
		})
	}
}

// Publishing and tracking must carry branch notes between independent clones;
// a note in only the author's local repository is not shared branch context.
func TestNotePublishAndTrack(t *testing.T) {
	dir, remote := testutil.SetupTestRepoWithRemote(t)
	defer testutil.CleanupTestRepo(t, dir)
	defer testutil.CleanupTestRepo(t, remote)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "shared context", "HEAD"); err != nil {
		t.Fatalf("add note: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "publish", "example"); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	other := filepath.Join(t.TempDir(), "clone")
	if out, err := testutil.RunGit(t, dir, "clone", remote, other); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, other, "init", "--defaults"); err != nil {
		t.Fatalf("init clone: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, other, "feature", "track", "example"); err != nil {
		t.Fatalf("track: %v\n%s", err, out)
	}
	note, err := testutil.RunGit(t, other, "notes", "show", "feature/example")
	if err != nil || strings.TrimSpace(note) != "shared context" {
		t.Fatalf("tracked branch note missing: %v\n%s", err, note)
	}
}

// A conflict must not discard the anchor's note when the user resolves the
// rebase or squash through git-flow's persisted continuation workflow.
func TestNoteSurvivesConflictContinuation(t *testing.T) {
	for _, operation := range []string{"update", "finish"} {
		t.Run(operation, func(t *testing.T) {
			dir := initWorktreeRepo(t)
			defer testutil.CleanupTestRepo(t, dir)
			write := func(content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "conflict.txt"), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(args ...string) {
				t.Helper()
				if out, err := testutil.RunGit(t, dir, args...); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			run("checkout", "develop")
			write("base\n")
			run("add", "conflict.txt")
			run("commit", "-m", "base")
			if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "example", "--note"); err != nil {
				t.Fatalf("start: %v\n%s", err, out)
			}
			run("notes", "add", "-m", "branch context", "HEAD")
			write("feature\n")
			run("add", "conflict.txt")
			run("commit", "-m", "feature")
			run("checkout", "develop")
			write("parent\n")
			run("add", "conflict.txt")
			run("commit", "-m", "parent")
			run("checkout", "feature/example")
			flag := "--rebase"
			if operation == "finish" {
				flag = "--squash"
			}
			out, err := testutil.RunGitFlow(t, dir, "feature", operation, "example", flag)
			if err == nil || !strings.Contains(strings.ToLower(out), "conflict") {
				t.Fatalf("expected conflict: %v\n%s", err, out)
			}
			write("resolved\n")
			run("add", "conflict.txt")
			if out, err := testutil.RunGitFlow(t, dir, "feature", operation, "example", "--continue"); err != nil {
				t.Fatalf("continue: %v\n%s", err, out)
			}
			target := "develop"
			if operation == "update" {
				out, err := testutil.RunGit(t, dir, "log", "--format=%H", "--fixed-strings", "--grep=docs(git): note anchor for branch feature/example", "feature/example")
				if err != nil || strings.TrimSpace(out) == "" {
					t.Fatalf("find anchor: %v\n%s", err, out)
				}
				target = strings.TrimSpace(out)
			}
			note, err := testutil.RunGit(t, dir, "notes", "show", target)
			if err != nil || strings.TrimSpace(note) != "branch context" {
				t.Fatalf("note missing after continuation: %v\n%s", err, note)
			}
		})
	}
}

// Renaming must preserve the note's identity across clones and a subsequent
// rewrite, without altering the user's note text or rewriting history at rename.
func TestRenamedBranchNoteSurvivesTrackAndRebase(t *testing.T) {
	dir, remote := testutil.SetupTestRepoWithRemote(t)
	defer testutil.CleanupTestRepo(t, dir)
	defer testutil.CleanupTestRepo(t, remote)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "old", "--note"); err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "renamed context", "HEAD"); err != nil {
		t.Fatalf("add note: %v\n%s", err, out)
	}
	before, err := testutil.RunGit(t, dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "rename", "old", "new"); err != nil {
		t.Fatalf("rename: %v\n%s", err, out)
	}
	after, err := testutil.RunGit(t, dir, "rev-parse", "feature/new")
	if err != nil || before != after {
		t.Fatalf("rename rewrote branch: %v\nbefore %s\nafter %s", err, before, after)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "publish", "new"); err != nil {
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
	if out, err := testutil.RunGitFlow(t, other, "feature", "track", "new"); err != nil {
		t.Fatalf("track: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"checkout", "develop"}, {"commit", "--allow-empty", "-m", "advance"}, {"checkout", "feature/new"}} {
		if out, err := testutil.RunGit(t, other, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if out, err := testutil.RunGitFlow(t, other, "feature", "update", "new", "--rebase"); err != nil {
		t.Fatalf("rebase: %v\n%s", err, out)
	}
	note, err := testutil.RunGit(t, other, "notes", "show", "feature/new")
	if err != nil || strings.TrimSpace(note) != "renamed context" {
		t.Fatalf("note missing after rename, track and rebase: %v\n%s", err, note)
	}
}

// Two contributors may add notes to different commits concurrently. Publishing
// must merge both updates rather than forcing either notes ref over the other.
func TestNotePublishMergesConcurrentChanges(t *testing.T) {
	dir, remote := testutil.SetupTestRepoWithRemote(t)
	defer testutil.CleanupTestRepo(t, dir)
	defer testutil.CleanupTestRepo(t, remote)
	if out, err := testutil.RunGitFlow(t, dir, "feature", "start", "first", "--note"); err != nil {
		t.Fatalf("start first: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "first", "HEAD"); err != nil {
		t.Fatalf("note first: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, dir, "feature", "publish", "first"); err != nil {
		t.Fatalf("publish first: %v\n%s", err, out)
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
		t.Fatalf("track first: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "notes", "add", "-m", "remote update", "main"); err != nil {
		t.Fatalf("add remote update: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, dir, "push", "origin", "refs/notes/commits"); err != nil {
		t.Fatalf("push remote update: %v\n%s", err, out)
	}
	// Avoid the start fetch so the clone retains the deliberately stale notes
	// ref until publish merges the independently created updates.
	if out, err := testutil.RunGitFlow(t, other, "feature", "start", "second", "--note", "--no-fetch"); err != nil {
		t.Fatalf("start second: %v\n%s", err, out)
	}
	if out, err := testutil.RunGit(t, other, "notes", "add", "-m", "local update", "HEAD"); err != nil {
		t.Fatalf("add local update: %v\n%s", err, out)
	}
	if out, err := testutil.RunGitFlow(t, other, "feature", "publish", "second"); err != nil {
		t.Fatalf("publish concurrent notes: %v\n%s", err, out)
	}
	for ref, want := range map[string]string{"main": "remote update", "feature/second": "local update"} {
		out, err := testutil.RunGit(t, remote, "notes", "show", ref)
		if err != nil || strings.TrimSpace(out) != want {
			t.Fatalf("remote note on %s: %v\n%s", ref, err, out)
		}
	}
}
