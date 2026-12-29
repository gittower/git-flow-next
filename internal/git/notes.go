package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const branchNoteRef = "refs/notes/gitflow-branches"

func noteAnchorSubject(branch string) string {
	return "docs(note): branch " + branch + " initial commit"
}

// CreateNoteAnchor creates a discoverable empty commit without committing staged
// changes, then attaches the optional template to that commit.
func (r *Repo) CreateNoteAnchor(branch, template string) error {
	cmd := r.gitCmd("commit", "--allow-empty", "--only", "-m", noteAnchorSubject(branch))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create note anchor: %w: %s", err, out)
	}
	if template != "" {
		cmd = r.gitCmd("notes", "--ref=refs/notes/commits", "add", "-F", template, "HEAD")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("attach note template: %w: %s", err, out)
		}
	}
	return nil
}

// NoteAnchor finds the anchor among commits unique to the topic branch. Its
// subject travels with the commit, including to other clones and through rebase.
func (r *Repo) noteAnchorCandidates(branch, parent string) ([][2]string, error) {
	args := []string{"log", "--format=%H%x00%s", "refs/heads/" + branch}
	if parent != "" && r.BranchExists(parent) == nil {
		args = append(args, "^refs/heads/"+parent)
	}
	args = append(args, "--")
	cmd := r.gitCmd(args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("find note anchor: %w: %s", err, out)
	}
	var candidates [][2]string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.SplitN(line, "\x00", 2)
		if len(fields) == 2 && strings.HasPrefix(fields[1], "docs(note): branch ") && strings.HasSuffix(fields[1], " initial commit") {
			candidates = append(candidates, [2]string{fields[0], fields[1]})
		}
	}
	return candidates, nil
}

// HasNoteAnchorCandidate identifies branches which may need notes fetched
// before their anchor's current name can be resolved.
func (r *Repo) HasNoteAnchorCandidate(branch, parent string) (bool, error) {
	candidates, err := r.noteAnchorCandidates(branch, parent)
	return len(candidates) > 0, err
}

// NoteAnchor recognizes the original branch name in the commit subject and a
// renamed branch's current name in git-flow's separate notes ref.
func (r *Repo) NoteAnchor(branch, parent string) (string, error) {
	candidates, err := r.noteAnchorCandidates(branch, parent)
	if err != nil || len(candidates) == 0 {
		return "", err
	}
	metadata, err := r.noteObjects(branchNoteRef)
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		name := strings.TrimSuffix(strings.TrimPrefix(candidate[1], "docs(note): branch "), " initial commit")
		if blob := metadata[candidate[0]]; blob != "" {
			cmd := r.gitCmd("cat-file", "blob", blob)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("read branch note identity: %w: %s", err, out)
			}
			name = strings.TrimSpace(string(out))
		}
		if name == branch {
			return candidate[0], nil
		}
	}
	return "", nil
}

// RebasedNoteAnchor finds the rewritten counterpart using the old commit's
// subject, which remains stable even when the branch was renamed.
func (r *Repo) RebasedNoteAnchor(branch, parent, oldAnchor string) (string, error) {
	cmd := r.gitCmd("show", "-s", "--format=%s", oldAnchor)
	subject, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("read note anchor: %w: %s", err, subject)
	}
	candidates, err := r.noteAnchorCandidates(branch, parent)
	if err != nil {
		return "", err
	}
	for _, candidate := range candidates {
		if candidate[1] == strings.TrimSpace(string(subject)) {
			return candidate[0], nil
		}
	}
	// If Git dropped the original empty commit, recreate an anchor at the new
	// tip. Never commit on a different checkout to repair the branch.
	current, err := r.GetCurrentBranch()
	if err != nil {
		return "", err
	}
	if current != branch {
		return "", fmt.Errorf("cannot recreate note anchor: %s is not checked out", branch)
	}
	if err := r.CreateNoteAnchor(branch, ""); err != nil {
		return "", fmt.Errorf("recreate dropped note anchor: %w", err)
	}
	return r.CommitID("HEAD")
}

// RenameNoteAnchor records a new branch name without rewriting the commit or
// modifying the user's note.
func (r *Repo) RenameNoteAnchor(anchor, newBranch string) error {
	if anchor == "" {
		return nil
	}
	cmd := r.gitCmd("notes", "--ref="+branchNoteRef, "add", "-f", "-m", newBranch, anchor)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("record renamed note anchor: %w: %s", err, out)
	}
	return nil
}

// CommitID resolves a commit before recording it in resumable operation state.
func (r *Repo) CommitID(ref string) (string, error) {
	cmd := r.gitCmd("rev-parse", "--verify", ref+"^{commit}")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("resolve commit %s: %w: %s", ref, err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// CopyNote copies only an existing note, refusing to overwrite another note.
func (r *Repo) CopyNote(source, destination string) error {
	return r.copyNoteRef("refs/notes/commits", source, destination)
}

// CopyNoteAnchor also preserves git-flow's optional rename identity.
func (r *Repo) CopyNoteAnchor(source, destination string) error {
	if err := r.CopyNote(source, destination); err != nil {
		return err
	}
	return r.copyNoteRef(branchNoteRef, source, destination)
}

func (r *Repo) noteObjects(ref string) (map[string]string, error) {
	cmd := r.gitCmd("notes", "--ref="+ref, "list")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("list notes in %s: %w: %s", ref, err, out)
	}
	notes := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			notes[fields[1]] = fields[0]
		}
	}
	return notes, nil
}

func (r *Repo) copyNoteRef(ref, source, destination string) error {
	if source == "" || source == destination {
		return nil
	}
	notes, err := r.noteObjects(ref)
	if err != nil {
		return err
	}
	if notes[source] == "" {
		return nil
	}
	cmd := r.gitCmd("rev-parse", "--verify", destination+"^{commit}")
	resolved, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("resolve note destination %s: %w: %s", destination, err, resolved)
	}
	target := strings.TrimSpace(string(resolved))
	if existing := notes[target]; existing != "" {
		if existing == notes[source] {
			return nil
		}
		return fmt.Errorf("cannot copy note from %s to %s: destination has a different note", source, target)
	}
	cmd = r.gitCmd("notes", "--ref="+ref, "copy", source, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy note from %s to %s: %w: %s", source, destination, err, out)
	}
	return nil
}

// FetchNotes merges the remote notes into the local notes ref without replacing
// either side. A temporary ref isolates concurrent fetches and is always removed.
func (r *Repo) FetchNotes(remote string) error {
	for _, ref := range []string{"refs/notes/commits", branchNoteRef} {
		if err := r.fetchNotesRef(remote, ref); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repo) fetchNotesRef(remote, notesRef string) error {
	cmd := r.gitCmd("ls-remote", "--exit-code", "--", remote, notesRef)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 2 {
			return nil // A remote without notes is normal.
		}
		return fmt.Errorf("inspect remote notes: %w: %s", err, out)
	}
	f, err := os.CreateTemp(r.CommonGitDir(), "gitflow-notes-")
	if err != nil {
		return fmt.Errorf("allocate notes fetch ref: %w", err)
	}
	name := filepath.Base(f.Name())
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return err
	}
	os.Remove(f.Name())
	ref := "refs/notes/gitflow-sync/" + name
	defer r.gitCmd("update-ref", "-d", ref).Run()

	cmd = r.gitCmd("fetch", "--no-tags", "--", remote, "+"+notesRef+":"+ref)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fetch notes: %w: %s", err, out)
	}
	cmd = r.gitCmd("notes", "--ref="+notesRef, "merge", "-s", "manual", ref)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("merge remote notes (resolve with git notes --ref=%s merge --commit or --abort): %w: %s", notesRef, err, out)
	}
	return nil
}

// PushNotes first incorporates remote changes, then uses a normal non-forced
// push. A concurrent remote update is rejected by Git rather than overwritten.
func (r *Repo) PushNotes(remote string) error {
	if err := r.FetchNotes(remote); err != nil {
		return err
	}
	var refs []string
	for _, ref := range []string{"refs/notes/commits", branchNoteRef} {
		if err := r.gitCmd("show-ref", "--verify", "--quiet", ref).Run(); err != nil {
			if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
				continue
			}
			return fmt.Errorf("inspect local notes: %w", err)
		}
		refs = append(refs, ref+":"+ref)
	}
	if len(refs) == 0 {
		return nil
	}
	cmd := r.gitCmd(append([]string{"push", "--", remote}, refs...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("push notes: %w: %s", err, out)
	}
	return nil
}
