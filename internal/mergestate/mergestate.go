package mergestate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gittower/git-flow-next/internal/git"
)

const (
	stateDirName = "gitflow/state"
	stateFile    = "merge.json"
)

// getStateDir returns the path to the state directory under the repository's
// absolute git directory (worktree-aware).
func getStateDir(repo *git.Repo) string {
	return filepath.Join(repo.GitDir(), stateDirName)
}

// getStatePath returns the full path to the state file.
func getStatePath(repo *git.Repo) string {
	return filepath.Join(getStateDir(repo), stateFile)
}

// MergeState represents the state of a merge operation
type MergeState struct {
	Action          string   `json:"action"`               // "finish"
	BranchType      string   `json:"branchType"`           // feature, release, hotfix, etc.
	BranchName      string   `json:"branchName"`           // name of the branch being merged
	CurrentStep     string   `json:"currentStep"`          // current step in the process (merge, update_children, delete_branch)
	ParentBranch    string   `json:"parentBranch"`         // target branch for the merge
	MergeStrategy   string   `json:"mergeStrategy"`        // merge strategy being used
	FullBranchName  string   `json:"fullBranchName"`       // full name of the branch (with prefix)
	NoteAnchor      string   `json:"noteAnchor,omitempty"` // pre-rewrite note attachment
	NoteDestination string   `json:"noteDestination,omitempty"`
	ChildBranches   []string `json:"childBranches"`   // child branches that need to be updated
	UpdatedBranches []string `json:"updatedBranches"` // child branches that have been updated

	// Enhanced child branch tracking
	CurrentChildBranch string            `json:"currentChildBranch,omitempty"` // The child branch currently being updated
	ChildStrategies    map[string]string `json:"childStrategies,omitempty"`    // Merge strategies for each child branch

	// Squash merge options
	SquashMessage string `json:"squashMessage,omitempty"` // Custom commit message for squash merge

	// Custom merge commit messages
	MergeMessage  string `json:"mergeMessage,omitempty"`  // Custom commit message for upstream merge
	UpdateMessage string `json:"updateMessage,omitempty"` // Custom commit message for child updates

	// Persisted tag decision. The integrate command resolves tagging from CLI
	// flags and config that are not repeated on --continue, so the decision is
	// saved here to recreate the same tag when resuming.
	ShouldTag      bool   `json:"shouldTag,omitempty"`
	TagName        string `json:"tagName,omitempty"`
	TagMessage     string `json:"tagMessage,omitempty"`
	TagMessageFile string `json:"tagMessageFile,omitempty"`
	ShouldSign     bool   `json:"shouldSign,omitempty"`
	SigningKey     string `json:"signingKey,omitempty"`

	// Hook options
	NoVerify bool `json:"noVerify,omitempty"` // Skip pre-commit and commit-msg hooks

	// Persisted worktree cleanup choice (#175). --continue re-derives the
	// worktree's dirty/in-progress state itself, but the flags that decide
	// remove-vs-detach and whether dirt is tolerated are CLI-only with no
	// config fallback, so they have to be saved here to survive a conflict.
	KeepWorktree  bool `json:"keepWorktree,omitempty"`
	ForceWorktree bool `json:"forceWorktree,omitempty"`
}

// SaveMergeState saves the current merge state to a file
func SaveMergeState(repo *git.Repo, state *MergeState) error {
	// Get the state directory path (handles worktrees correctly)
	stateDir := getStateDir(repo)

	// Create state directory if it doesn't exist
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}

	// Marshal state to JSON
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	// Write state to file
	statePath := filepath.Join(stateDir, stateFile)
	if err := os.WriteFile(statePath, data, 0644); err != nil {
		return fmt.Errorf("failed to write state file: %w", err)
	}

	return nil
}

// LoadMergeState loads the current merge state from file
func LoadMergeState(repo *git.Repo) (*MergeState, error) {
	statePath := getStatePath(repo)

	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	var state MergeState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to unmarshal state: %w", err)
	}

	return &state, nil
}

// ClearMergeState removes the merge state file
func ClearMergeState(repo *git.Repo) error {
	statePath := getStatePath(repo)

	err := os.Remove(statePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove state file: %w", err)
	}
	return nil
}

// isStateValid checks whether a loaded merge state is still meaningful by
// validating it against the actual git repository state. This detects stale
// state files left by manual intervention, crashes, or interrupted operations.
//
// Update states are first-class here (#143): the update command now persists a
// resolvable BranchType (topic type or base branch key) alongside a "merge" step,
// so a genuine update conflict passes this check rather than being auto-cleared.
// The empty-BranchType auto-clear below is intentionally retained — the foreign
// guard (refuseIfForeignOperation) reads the raw state directly and refuses an
// unknown/empty Action before IsMergeInProgress ever runs, so that case never
// reaches the auto-clear path.
func isStateValid(repo *git.Repo, state *MergeState) bool {
	// Critical fields must be non-empty
	if state.BranchType == "" || state.FullBranchName == "" || state.CurrentStep == "" {
		return false
	}

	switch state.CurrentStep {
	case "merge", "update_children":
		// Git must actually be in a merge, rebase, or squash merge state
		return repo.IsGitMergeInProgress() || repo.IsGitRebaseInProgress() || repo.IsGitSquashMergeInProgress()
	case "preserve_note", "create_tag", "delete_branch":
		// The topic branch must still exist
		return repo.BranchExists(state.FullBranchName) == nil
	default:
		return false
	}
}

// IsMergeInProgress checks if there's a valid merge in progress. If a state
// file exists but is stale (e.g., manual resolution, crash, or missing branch),
// it is automatically cleared and false is returned.
func IsMergeInProgress(repo *git.Repo) bool {
	state, err := LoadMergeState(repo)
	if err != nil {
		// Corrupted or unreadable state file — clear it
		if clearErr := ClearMergeState(repo); clearErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: Failed to clear stale merge state: %v\n", clearErr)
		} else {
			fmt.Fprintf(os.Stderr, "Note: Cleared stale merge state from a previous operation\n")
		}
		return false
	}
	if state == nil {
		return false
	}
	if !isStateValid(repo, state) {
		if err := ClearMergeState(repo); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: Failed to clear stale merge state: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "Note: Cleared stale merge state from a previous operation\n")
		}
		return false
	}
	return true
}
