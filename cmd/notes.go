package cmd

import (
	"fmt"

	"github.com/gittower/git-flow-next/internal/git"
	"github.com/gittower/git-flow-next/internal/mergestate"
)

func findRebasedNoteDestination(repo *git.Repo, state *mergestate.MergeState) error {
	if state.NoteAnchor == "" || state.MergeStrategy != strategyRebase {
		return nil
	}
	anchor, err := repo.RebasedNoteAnchor(state.FullBranchName, state.ParentBranch, state.NoteAnchor)
	if err != nil {
		return err
	}
	if anchor == "" {
		return fmt.Errorf("rebased branch %s no longer contains its note anchor %s", state.FullBranchName, state.NoteAnchor)
	}
	state.NoteDestination = anchor
	return nil
}
