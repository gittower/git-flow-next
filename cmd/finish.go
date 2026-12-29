// Package cmd implements the finish command for completing topic branches.
//
// FINISH COMMAND STATE MACHINE
// =============================
//
// The finish command follows a strict state machine to ensure safe and consistent
// branch completion, even in the presence of merge conflicts. The state is persisted
// to disk to allow continuation after conflict resolution.
//
// State Flow:
// 1. MERGE STATE
//    - Creates merge state file with current step "merge"
//    - Executes merge into parent branch using topic branch's merge strategy
//    - On conflict: Saves state and exits for user to resolve
//    - On success: Advances to CREATE_TAG state
//
// 2. CREATE_TAG STATE
//    - Creates tag if configured (should not fail)
//    - Advances to UPDATE_CHILDREN state
//
// 3. UPDATE_CHILDREN STATE
//    - Identifies child branches with AutoUpdate=true
//    - For each child branch:
//      * Checks out child branch
//      * Merges parent branch using child's downstream strategy
//      * On conflict: Saves state (including which child) and exits
//      * On success: Marks child as updated, continues with next
//    - When all children updated: Advances to DELETE_BRANCH state
//
// 4. DELETE_BRANCH STATE
//    - Deletes topic branch (local/remote based on settings)
//    - Clears merge state file
//    - Operation complete
//
// Conflict Resolution:
// - User resolves conflicts manually
// - Runs 'git flow <type> finish --continue <name>' to resume
// - State machine continues from saved position
// - Can abort with 'git flow <type> finish --abort <name>'
//
// Critical Requirements:
// - State must ALWAYS be saved before exiting on conflicts
// - State must accurately reflect current branch and step
// - Child branch updates must track which child is being processed
// - All operations must be idempotent for safe continuation

package cmd

import (
	goerrors "errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/gittower/git-flow-next/internal/config"
	"github.com/gittower/git-flow-next/internal/errors"
	"github.com/gittower/git-flow-next/internal/git"
	"github.com/gittower/git-flow-next/internal/hooks"
	"github.com/gittower/git-flow-next/internal/mergestate"
	"github.com/gittower/git-flow-next/internal/update"
	"github.com/gittower/git-flow-next/internal/util"
)

// Step constants
const (
	stepMerge          = "merge"
	stepPreserveNote   = "preserve_note"
	stepCreateTag      = "create_tag"
	stepUpdateChildren = "update_children"
	stepDeleteBranch   = "delete_branch"
	// stepIntegrateDone is the terminal step for the integrate operation. Unlike
	// finish, integrate never deletes the integrated branch, so the state
	// machine terminates here after checking out the parent and clearing state.
	stepIntegrateDone = "integrate_done"
)

// Strategy constants
const (
	strategyRebase = "rebase"
	strategySquash = "squash"
	strategyMerge  = "merge"
)

// =============================================================================
// PUBLIC ENTRY POINTS
// =============================================================================

// FinishCommand is the implementation of the finish command for topic branches
func FinishCommand(branchType string, name string, continueOp bool, abortOp bool, force bool, tagOptions *config.TagOptions, retentionOptions *config.BranchRetentionOptions, mergeOptions *config.MergeStrategyOptions, fetch *bool, noVerify *bool, push *bool, pushTag *bool, worktreeOpts WorktreeCleanupOptions) {
	repo := mustOpenRepo()
	if err := executeFinish(repo, branchType, name, continueOp, abortOp, force, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag, worktreeOpts); err != nil {
		var exitCode errors.ExitCode
		if flowErr, ok := err.(errors.Error); ok {
			exitCode = flowErr.ExitCode()
		} else {
			exitCode = errors.ExitCodeGitError
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(int(exitCode))
	}
}

// =============================================================================
// MAIN EXECUTION FLOW
// =============================================================================

// executeFinish performs the actual branch finishing logic and returns any errors
func executeFinish(repo *git.Repo, branchType string, name string, continueOp bool, abortOp bool, force bool, tagOptions *config.TagOptions, retentionOptions *config.BranchRetentionOptions, mergeOptions *config.MergeStrategyOptions, fetch *bool, noVerify *bool, push *bool, pushTag *bool, worktreeOpts WorktreeCleanupOptions) error {
	// Validate that git-flow is initialized before loading config or resolving
	// branches. This is the shared gate for every finish entry point: both the
	// topic-branch handler (cmd/topicbranch.go) and the shorthand command
	// (cmd/shorthand.go) reach finish through here. LoadConfig falls back to
	// DefaultConfig when uninitialized, so this must run first. The topic-branch
	// handler additionally gates before its own current-branch name detection,
	// which runs ahead of this function.
	initialized, err := config.IsInitialized(repo)
	if err != nil {
		return &errors.GitError{Operation: "check if git-flow is initialized", Err: err}
	}
	if !initialized {
		return &errors.NotInitializedError{}
	}

	// Get configuration early
	cfg, err := config.Load(repo)
	if err != nil {
		return &errors.GitError{Operation: "load configuration", Err: err}
	}

	// Get branch configuration
	branchConfig, ok := cfg.Branches[branchType]
	if !ok {
		return &errors.InvalidBranchTypeError{BranchType: branchType}
	}

	// Foreign-operation guard (#143): refuse a foreign in-progress update/integrate
	// (or an unknown-Action state) before any dispatch, so finish never resumes or
	// aborts an operation it does not own.
	if err := refuseIfForeignOperation(repo, cfg, "finish"); err != nil {
		return err
	}

	// Locate the operation's actual worktree before dispatching --continue or
	// --abort (#175). Merge state is deliberately keyed per-worktree — see
	// TestMergeStateNotSharedBetweenWorktrees, which pins that as intentional,
	// so this must NOT switch to shared storage. But a finish invoked from
	// inside the topic branch's own worktree redirects its OPERATION
	// elsewhere (the parent's own worktree, or main) while leaving that
	// invocation's own binding as the one this fresh --continue/--abort
	// process reopens from the same location — so the state this process
	// needs to find may not be in ITS OWN git-dir even though the user is
	// standing exactly where the initial run started. When nothing is found
	// locally, search every worktree for it. A failure to resolve the branch
	// name here is not fatal — it just falls through to the existing "no
	// merge in progress" handling below, unchanged.
	if !mergestate.IsMergeInProgress(repo) && (continueOp || abortOp) {
		if resolvedName, resolveErr := resolveBranchName(repo, name, branchConfig); resolveErr == nil {
			if found := findFinishStateAcrossWorktrees(repo, resolvedName); found != nil {
				repo = found
			}
		}
	}

	// Check if there's a merge in progress
	if mergestate.IsMergeInProgress(repo) {
		state, err := mergestate.LoadMergeState(repo)
		if err != nil {
			return &errors.GitError{Operation: "load merge state", Err: err}
		}

		// Belt-and-suspenders: the guard above already refused any foreign state,
		// so a state reaching here is a finish state.
		if state.Action != "finish" {
			return &errors.MergeInProgressError{Action: state.Action, BranchName: state.FullBranchName, BranchType: topicTypeOrEmpty(cfg, state.BranchType)}
		}

		// Get the branch config for the state's branch type
		stateBranchConfig, ok := cfg.Branches[state.BranchType]
		if !ok {
			return &errors.InvalidBranchTypeError{BranchType: state.BranchType}
		}

		if abortOp {
			return handleAbort(repo, state)
		}

		if continueOp {
			// Resolve options for continue operation
			resolvedOptions := config.ResolveFinishOptions(cfg, state.BranchType, state.BranchName, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag)
			return handleContinue(repo, cfg, state, stateBranchConfig, resolvedOptions, mergeOptions, worktreeOpts)
		}

		return &errors.MergeInProgressError{Action: "finish", BranchName: state.FullBranchName, BranchType: state.BranchType}
	}

	// Abort is forgiving: if there is no merge in progress (e.g. stale state
	// was just auto-cleared, or there was never a merge), --abort has nothing
	// to do and exits quietly. The repository is already in the clean state
	// that --abort promises. Continue still errors, since continuing implies
	// there is an operation to resume.
	if abortOp {
		return nil
	}
	if continueOp {
		return &errors.NoMergeInProgressError{}
	}

	// Resolve branch name (try with and without prefix)
	resolvedName, err := resolveBranchName(repo, name, branchConfig)
	if err != nil {
		return err
	}
	name = resolvedName

	// If the branch exists but doesn't have the expected prefix
	if !strings.HasPrefix(name, branchConfig.Prefix) {
		if !force {
			// Get the short name for tag creation
			shortName := name
			if strings.Contains(name, "/") {
				parts := strings.Split(name, "/")
				shortName = parts[len(parts)-1]
			}

			// Prompt user for confirmation
			fmt.Printf("Warning: Branch '%s' is not a standard %s branch (missing prefix '%s').\n", name, branchType, branchConfig.Prefix)
			fmt.Printf("Finishing this branch will:\n")
			fmt.Printf("1. Merge it into '%s' using the %s strategy\n", branchConfig.Parent, branchConfig.UpstreamStrategy)

			// Resolve options early for confirmation dialog
			resolvedOptions := config.ResolveFinishOptions(cfg, branchType, shortName, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag)

			if resolvedOptions.ShouldTag {
				fmt.Printf("2. Create a tag '%s'\n", resolvedOptions.TagName)
			}

			fmt.Printf("3. Delete the branch after successful merge\n\n")
			fmt.Printf("Do you want to continue? [y/N]: ")

			var response string
			fmt.Scanln(&response)
			if strings.ToLower(response) != "y" {
				return fmt.Errorf("operation cancelled by user")
			}
		}
	}

	// Get the short name for option resolution
	shortName := name
	if strings.HasPrefix(name, branchConfig.Prefix) {
		shortName = strings.TrimPrefix(name, branchConfig.Prefix)
	} else if strings.Contains(name, "/") {
		parts := strings.Split(name, "/")
		shortName = parts[len(parts)-1]
	}

	// Resolve all options once before starting operations
	resolvedOptions := config.ResolveFinishOptions(cfg, branchType, shortName, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag)

	// --ff-only and a squash strategy are mutually exclusive: squashing always
	// creates a new commit, so the parent can never fast-forward onto the topic
	// tip. The check reads the *resolved* strategy, so a squash coming from the
	// branch type, from config, or from --squash is caught alike. It runs before
	// the preflight so a pure usage error never causes a network round-trip.
	if resolvedOptions.RequireFastForward && resolvedOptions.UseSquash {
		return &errors.InvalidInputError{Message: "cannot combine --ff-only with the squash strategy: a squash always creates a new commit, so a fast-forward is impossible"}
	}

	// Rebase cannot run against a topic branch that has its own separate
	// linked worktree: the branch stays checked out there throughout a
	// redirected finish (#175), so checking it out again to rebase it would
	// fail outright, and a conflict there could not currently be continued or
	// aborted correctly. This never worked before #175 either (the same
	// checkout would have failed, just with an undocumented git error) —
	// refusing clearly here is a strict improvement, not a new restriction.
	// --ff-only is exempt: the rebase call is always skipped under it (see
	// handleMergeStep), so the conflict never arises. Runs alongside the
	// squash/--ff-only check above, before any network or mutation.
	if resolvedOptions.MergeStrategy == strategyRebase && !resolvedOptions.RequireFastForward {
		if entry, err := repo.WorktreeForBranch(name); err != nil {
			return &errors.GitError{Operation: "look up worktree for branch", Err: err}
		} else if entry != nil && !entry.Main {
			return &errors.RebaseWorktreeError{Branch: name, Path: entry.Path}
		}
	}

	// Fetch the topic (and parent, best-effort) and verify the topic is in sync with its remote.
	// This runs only on the initial finish, never on --continue/--abort (handled above). A fatal
	// fetch failure or a behind/diverged topic aborts here, before any merge. Being *ahead* is
	// tolerated (downgraded to a note): finish merges the unpushed commits into the parent and then
	// deletes the topic branch, so requiring a push first would preserve nothing.
	if err := runFetchSyncPreflight(repo, cfg, branchType, cfg.Remote, name, shortName, branchConfig.Parent, resolvedOptions.ShouldFetch, force, preflightOptions{tolerateAhead: true, parentSyncCheck: true}); err != nil {
		return err
	}
	if resolvedOptions.ShouldFetch && repo.RemoteExists(cfg.Remote) {
		hasCandidate, err := repo.HasNoteAnchorCandidate(name, branchConfig.Parent)
		if err != nil {
			return err
		}
		if hasCandidate {
			if err := repo.FetchNotes(cfg.Remote); err != nil {
				return err
			}
		}
	}

	// Enforce the --ff-only precondition. It runs here, after the fetch/sync
	// preflight, so it judges the parent state that would actually be merged, and
	// before finishBranch, which runs the pre-finish hook and writes the merge
	// state file. --continue and --abort return well above this point, so a
	// resumed operation never re-evaluates the gate.
	if resolvedOptions.RequireFastForward {
		if err := requireFastForwardable(repo, name, branchConfig.Parent); err != nil {
			return err
		}
	}

	// Worktree pre-flight (#175): refuse before the merge starts, not after, so
	// a refused cleanup never follows a completed merge. Skipped entirely when
	// the branch itself is being kept (--keep/--keeplocal) — freeing a worktree
	// is only ever done because the branch is about to disappear.
	if !finishKeepsLocalBranch(resolvedOptions) {
		if err := preflightWorktreeCleanup(repo, name, worktreeOpts); err != nil {
			return err
		}
	}

	// Regular finish command flow. repo is passed UNREDIRECTED: finishBranch
	// runs the pre-finish hook before redirecting (see its own comment) — a
	// version-bump hook is documented and tested (TestFinishFFOnlyAcceptsTopic
	// MovedByPreFinishHook) to run with the topic branch checked out, which is
	// only still true here, before any redirect has moved repo elsewhere.
	return finishBranch(repo, cfg, branchType, name, branchConfig, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag, worktreeOpts)
}

// finishKeepsLocalBranch reports whether the resolved options will keep the
// local topic branch after finishing. Worktree cleanup is coupled to branch
// deletion (a branch checked out in a linked worktree cannot be deleted while
// checked out there), so when the branch survives, its worktree is left alone
// entirely — the new flags become moot rather than forcing a remove/detach the
// user never asked for.
func finishKeepsLocalBranch(opts *config.ResolvedFinishOptions) bool {
	return opts.Keep || opts.KeepLocal
}

// requireFastForwardable enforces the --ff-only precondition: the parent must be
// an ancestor of the topic branch, so what lands on the parent is exactly the
// tested topic tip. Equal branches satisfy it. It mutates nothing.
//
// It runs twice per finish: once in executeFinish as the precondition gate, and
// again in handleMergeStep right before the merge, to catch a parent moved in
// between (see the comment there).
//
// The parent's existence is verified here because the gate runs ahead of
// finishBranch's own check, so a misconfigured parent keeps the error and exit
// code it produces today instead of surfacing as a raw merge-base failure.
func requireFastForwardable(repo *git.Repo, topic string, parent string) error {
	if err := repo.BranchExists(parent); err != nil {
		return &errors.BranchNotFoundError{BranchName: parent}
	}

	// Compare fully qualified refs. Git's revision parser resolves refs/tags/<name>
	// before refs/heads/<name>, so a tag sharing a branch's name would otherwise make
	// the gate judge an object other than the branch BranchExists just verified — and
	// other than the one the merge will move. IsAncestor stays a general-purpose
	// ancestry helper that takes any revision, so the qualification belongs here. The
	// error keeps the plain branch names the user typed.
	fastForwardable, err := repo.IsAncestor("refs/heads/"+parent, "refs/heads/"+topic)
	if err != nil {
		return &errors.GitError{Operation: "check fast-forward precondition", Err: err}
	}
	if !fastForwardable {
		return &errors.NotFastForwardableError{Parent: parent, Topic: topic}
	}
	return nil
}

func finishBranch(repo *git.Repo, cfg *config.Config, branchType string, name string, branchConfig config.BranchConfig, tagOptions *config.TagOptions, retentionOptions *config.BranchRetentionOptions, mergeOptions *config.MergeStrategyOptions, fetch *bool, noVerify *bool, push *bool, pushTag *bool, worktreeOpts WorktreeCleanupOptions) error {
	// Note: the git-flow initialization gate runs earlier in executeFinish (the
	// only path to finishBranch) and in the topic-branch command handler.

	// Validate inputs
	if name == "" {
		return &errors.InvalidBranchNameError{BranchName: name}
	}

	// Get the short name by removing the prefix if it exists
	shortName := name
	if strings.HasPrefix(name, branchConfig.Prefix) {
		shortName = strings.TrimPrefix(name, branchConfig.Prefix)
	} else if strings.Contains(name, "/") {
		// For non-standard branches, use the last part after the slash
		parts := strings.Split(name, "/")
		shortName = parts[len(parts)-1]
	}

	// Check if branch exists
	if err := repo.BranchExists(name); err != nil {
		return &errors.BranchNotFoundError{BranchName: name}
	}

	// Get target branch (always the parent branch for finishing)
	targetBranch := branchConfig.Parent

	// Check if target branch exists
	if err := repo.BranchExists(targetBranch); err != nil {
		return &errors.BranchNotFoundError{BranchName: targetBranch}
	}

	// Find child base branches that need to be updated and collect their strategies
	childBranches := []string{}
	childStrategies := make(map[string]string)
	for branchName, branch := range cfg.Branches {
		if branch.Type == string(config.BranchTypeBase) && branch.Parent == targetBranch && branch.AutoUpdate {
			childBranches = append(childBranches, branchName)
			// Store the downstream strategy for this child branch
			childStrategies[branchName] = branch.DownstreamStrategy
		}
	}
	// Ranging a map yields nondeterministic order; sort so children are updated
	// in a stable, reproducible order (and so tests can assert per-child
	// outcomes). Reporting happens after the sort so the output, the
	// integration order and the persisted ChildBranches all agree.
	sort.Strings(childBranches)
	for _, branchName := range childBranches {
		fmt.Printf("Found child base branch '%s' with auto-update enabled\n", branchName)
	}

	// Resolve all options once at the beginning
	resolvedOptions := config.ResolveFinishOptions(cfg, branchType, shortName, tagOptions, retentionOptions, mergeOptions, fetch, noVerify, push, pushTag)

	// Run pre-hook before starting finish operation
	hookCtx := hooks.HookContext{
		BranchType: branchType,
		BranchName: shortName,
		FullBranch: name,
		BaseBranch: targetBranch,
		Origin:     cfg.Remote,
	}
	// Set version for branches configured with tagging
	if branchConfig.Tag {
		hookCtx.Version = shortName
	}

	if err := hooks.RunPreHook(repo, branchType, hooks.HookActionFinish, hookCtx); err != nil {
		return err
	}

	// Worktree pre-flight, repeated (#175 follow-up): executeFinish's own
	// check ran before this hook, but the hook itself just ran ON the topic's
	// worktree and could have dirtied it or started an operation there (a
	// hook that shells out to git for its own reasons). Checking again here,
	// before anything below moves toward the merge, keeps the promise that a
	// refused cleanup can never follow a completed merge — the hook's own
	// side effects included, not just the ones finish makes itself.
	if !finishKeepsLocalBranch(resolvedOptions) {
		if err := preflightWorktreeCleanup(repo, name, worktreeOpts); err != nil {
			return err
		}
	}

	// Redirect away from the branch's own worktree (#175), now that the
	// pre-finish hook has run — a version-bump hook is expected and tested
	// (TestFinishFFOnlyAcceptsTopicMovedByPreFinishHook) to commit on the
	// topic branch, which requires repo to still be bound there when
	// RunPreHook above ran. Everything from here on is the merge/state-
	// machine work the redirect exists for: it must not repurpose the
	// topic's worktree (or fail outright against a parent checked out
	// elsewhere) before the free-worktree step at the end gets a chance to
	// remove or detach it properly.
	redirectedRepo, _, err := redirectPreferringParentWorktree(repo, name, branchConfig.Parent)
	if err != nil {
		return &errors.GitError{Operation: "resolve worktree for branch", Err: err}
	}
	repo = redirectedRepo

	// Refuse before the merge starts (#175 follow-up) if a child base branch
	// due for auto-update has its own separate worktree: handleUpdateChildren
	// Step will check it out on repo further into the state machine, after
	// the merge (and any tag) are already done, and that checkout would fail
	// outright exactly like the topic-worktree checks above — just too late
	// to refuse cleanly by then. redirectPreferringParentWorktree already
	// guarantees the PARENT is safe (it is the redirect target's own
	// preference), but nothing steers the redirect toward a child's worktree,
	// since a topic can have several children and the redirect is decided
	// before any of them are even known to be in play.
	if err := refuseIfChildWorktreeConflicts(repo, childBranches); err != nil {
		return err
	}

	// Refuse to overwrite an operation already in progress at the redirected
	// destination (#175 follow-up): merge state is per-worktree by design
	// (see redirectPreferringParentWorktree's own doc comment on why), so
	// redirecting into a worktree that already has ITS OWN in-progress
	// finish/update/integrate would silently clobber that operation's
	// recovery state with this one's. This is deliberately unconditional —
	// not just a foreign-owner check — since even two unrelated finishes
	// landing in the same parent worktree one after another (its own
	// worktree, or main) must never overwrite each other's state.
	if mergestate.IsMergeInProgress(repo) {
		existing, loadErr := mergestate.LoadMergeState(repo)
		if loadErr != nil {
			return &errors.GitError{Operation: "load merge state at the redirected worktree", Err: loadErr}
		}
		return &errors.MergeInProgressError{Action: existing.Action, BranchName: existing.FullBranchName, BranchType: existing.BranchType}
	}

	// Save merge state before starting
	state := &mergestate.MergeState{
		Action:          "finish",
		BranchType:      branchType,
		BranchName:      shortName,
		CurrentStep:     stepMerge,
		ParentBranch:    targetBranch,
		MergeStrategy:   branchConfig.UpstreamStrategy,
		FullBranchName:  name,
		ChildBranches:   childBranches,
		UpdatedBranches: []string{},
		ChildStrategies: childStrategies,
		SquashMessage:   resolvedOptions.SquashMessage,
		MergeMessage:    resolvedOptions.MergeMessage,
		UpdateMessage:   resolvedOptions.UpdateMessage,
		NoVerify:        resolvedOptions.NoVerify,
		KeepWorktree:    worktreeOpts.Keep,
		ForceWorktree:   worktreeOpts.Force,
	}
	state.NoteAnchor, err = repo.NoteAnchor(name, targetBranch)
	if err != nil {
		return err
	}
	if err := mergestate.SaveMergeState(repo, state); err != nil {
		return &errors.GitError{Operation: "save merge state", Err: err}
	}

	return executeSteps(repo, cfg, state, branchConfig, resolvedOptions)
}

// =============================================================================
// STATE MACHINE AND CONTROL FLOW
// =============================================================================

// executeSteps runs the state machine for the finish operation
func executeSteps(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, branchConfig config.BranchConfig, resolvedOptions *config.ResolvedFinishOptions) error {
	for {
		var err error
		switch state.CurrentStep {
		case stepMerge:
			err = handleMergeStep(repo, cfg, state, branchConfig, resolvedOptions)
		case stepPreserveNote:
			if state.MergeStrategy == strategyRebase {
				err = repo.CopyNoteAnchor(state.NoteAnchor, state.NoteDestination)
			} else {
				err = repo.CopyNote(state.NoteAnchor, state.NoteDestination)
			}
			if err == nil {
				state.CurrentStep = stepCreateTag
				err = mergestate.SaveMergeState(repo, state)
			}
		case stepCreateTag:
			err = handleCreateTagStep(repo, cfg, state, resolvedOptions)
		case stepUpdateChildren:
			err = handleUpdateChildrenStep(repo, cfg, state, branchConfig, resolvedOptions)
		case stepDeleteBranch:
			return handleDeleteBranchStep(repo, cfg, state, resolvedOptions) // Final step
		case stepIntegrateDone:
			return handleIntegrateDoneStep(repo, state) // Final step (integrate)
		default:
			return &errors.GitError{Operation: fmt.Sprintf("unknown step '%s'", state.CurrentStep), Err: nil}
		}

		if err != nil {
			return err
		}
	}
}

func handleContinue(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, branchConfig config.BranchConfig, resolvedOptions *config.ResolvedFinishOptions, mergeOptions *config.MergeStrategyOptions, worktreeOpts WorktreeCleanupOptions) error {
	// Worktree handling (#175) applies only to finish, which is the only
	// action that reaches handleDeleteBranchStep — integrate shares this state
	// machine but never deletes the integrated branch (it terminates at
	// stepIntegrateDone instead), so it has no worktree to free and no
	// business being redirected to another one either.
	if state.Action != "integrate" {
		// The persisted choice from the initial invocation is the default, but
		// a flag passed directly on THIS --continue invocation can still
		// enable what the initial run did not: both flags only ever make
		// cleanup MORE permissive (detach instead of remove, or remove despite
		// dirt), so OR-ing them in has no unsafe direction to guard against.
		// Without this, a user refused here for a worktree that got dirtied
		// during conflict resolution (the refusal names --force-worktree)
		// would find that re-running '--continue --force-worktree' has no
		// effect — the flag would be parsed and then silently discarded. The
		// merged choice is written back onto the state so it also governs
		// handleDeleteBranchStep later in this same run, and survives being
		// persisted again if a further conflict stops here.
		state.KeepWorktree = state.KeepWorktree || worktreeOpts.Keep
		state.ForceWorktree = state.ForceWorktree || worktreeOpts.Force

		// Worktree pre-flight (#175), repeated here: --continue bypasses
		// executeFinish's own check entirely, so a finish that reaches branch
		// deletion via --continue must not arrive there with an unfreeable
		// worktree either. Skipped on the same terms as the initial check: a
		// kept branch keeps its worktree untouched.
		//
		// No redirect step is needed here: executeFinish already located the
		// worktree this operation actually lives in (which may differ from
		// where THIS --continue process was invoked from) before ever
		// reaching handleContinue, so repo is already correctly positioned by
		// the time this function runs.
		if !finishKeepsLocalBranch(resolvedOptions) {
			if err := preflightWorktreeCleanup(repo, state.FullBranchName, WorktreeCleanupOptions{Keep: state.KeepWorktree, Force: state.ForceWorktree}); err != nil {
				return err
			}
		}
	}

	// Handle continuation based on current step
	switch state.CurrentStep {
	case stepMerge:
		// For merge step continuation, check if conflicts are resolved
		if repo.HasConflicts() {
			return &errors.UnresolvedConflictsError{}
		}

		// Complete the merge/rebase operation based on strategy
		var err error
		switch state.MergeStrategy {
		case strategyRebase:
			// Continue the rebase operation
			err = repo.RebaseContinue()
			if err != nil {
				// Check if rebase is complete or if there are more commits to rebase
				if strings.Contains(err.Error(), "No rebase in progress") {
					// Rebase is already complete, proceed
				} else if strings.Contains(err.Error(), "conflict") {
					// More conflicts in subsequent commits
					return &errors.UnresolvedConflictsError{}
				} else {
					return &errors.GitError{Operation: "continue rebase", Err: err}
				}
			}

			if err := findRebasedNoteDestination(repo, state); err != nil {
				return err
			}
			// After successful rebase, checkout target and merge
			err = repo.Checkout(state.ParentBranch)
			if err != nil {
				return &errors.GitError{Operation: "checkout target branch after rebase", Err: err}
			}
			// Use custom merge message if provided (from CLI or saved state), otherwise use default
			mergeMsg := state.MergeMessage
			if mergeOptions != nil && mergeOptions.MergeMessage != nil && *mergeOptions.MergeMessage != "" {
				mergeMsg = *mergeOptions.MergeMessage
			}
			// The fast-forward requirement is deliberately not applied on --continue:
			// a resumed operation never re-evaluates the gate, and an ff-only finish
			// cannot reach this path anyway (the gate makes its rebase a no-op, so
			// there is no conflict to resolve and resume from).
			if mergeMsg != "" {
				expandedMsg := util.ExpandMessagePlaceholders(mergeMsg, state.FullBranchName, state.ParentBranch)
				err = repo.MergeWithMessage(state.FullBranchName, expandedMsg, resolvedOptions.NoFastForward, false, state.NoVerify)
			} else {
				err = repo.MergeWithOptions(state.FullBranchName, resolvedOptions.NoFastForward, false, state.NoVerify)
			}
			if err != nil {
				return &errors.GitError{Operation: "merge rebased branch", Err: err}
			}

		case strategySquash:
			// For squash merge, commit the staged changes
			// Use CLI-provided message if given, otherwise use saved state message
			squashMsg := state.SquashMessage
			if mergeOptions != nil && mergeOptions.SquashMessage != nil && *mergeOptions.SquashMessage != "" {
				squashMsg = *mergeOptions.SquashMessage
			}
			if state.NoteAnchor != "" {
				err = repo.CommitAllowEmpty(squashMsg, state.NoVerify)
			} else {
				err = repo.Commit(squashMsg, state.NoVerify)
			}
			if err != nil {
				return &errors.GitError{Operation: "commit squashed changes", Err: err}
			}
			if state.NoteAnchor != "" {
				state.NoteDestination, err = repo.CommitID("HEAD")
				if err != nil {
					return err
				}
			}

		case strategyMerge:
			// Complete the merge by committing
			// Use custom merge message if provided (from CLI or saved state), otherwise use default
			mergeMsg := state.MergeMessage
			if mergeOptions != nil && mergeOptions.MergeMessage != nil && *mergeOptions.MergeMessage != "" {
				mergeMsg = *mergeOptions.MergeMessage
			}
			if mergeMsg == "" {
				mergeMsg = fmt.Sprintf("Merge branch '%s' into %s", state.FullBranchName, state.ParentBranch)
			} else {
				mergeMsg = util.ExpandMessagePlaceholders(mergeMsg, state.FullBranchName, state.ParentBranch)
			}
			err = repo.Commit(mergeMsg, state.NoVerify)
			if err != nil {
				return &errors.GitError{Operation: "commit merge", Err: err}
			}

		default:
			return &errors.GitError{Operation: fmt.Sprintf("unknown merge strategy: %s", state.MergeStrategy), Err: nil}
		}

		// Move to next step since merge conflicts are resolved and committed
		state.CurrentStep = stepCreateTag
		if state.NoteDestination != "" {
			state.CurrentStep = stepPreserveNote
		}
		if err := mergestate.SaveMergeState(repo, state); err != nil {
			return &errors.GitError{Operation: "save merge state", Err: err}
		}

	case stepUpdateChildren:
		// For child branch update continuation, check if conflicts are resolved
		if repo.HasConflicts() {
			return &errors.UnresolvedConflictsError{}
		}

		// Determine which child branch we're updating
		currentChild := state.CurrentChildBranch
		if currentChild == "" {
			// Try to determine from current branch
			currentBranch, err := repo.GetCurrentBranch()
			if err != nil {
				return &errors.GitError{Operation: "get current branch", Err: err}
			}
			currentChild = currentBranch
		}

		// Get the strategy for this child branch
		strategy := ""
		if state.ChildStrategies != nil {
			strategy = state.ChildStrategies[currentChild]
		}
		if strategy == "" {
			// Fallback: try to get from config
			if childConfig, ok := cfg.Branches[currentChild]; ok {
				strategy = childConfig.DownstreamStrategy
			} else {
				// Default to merge if we can't determine
				strategy = "merge"
			}
		}

		// Complete the operation based on strategy
		var err error
		switch strategy {
		case "rebase":
			// Continue the rebase operation
			err = repo.RebaseContinue()
			if err != nil {
				if strings.Contains(err.Error(), "No rebase in progress") {
					// Rebase might be complete, try to proceed
					err = nil
				} else if strings.Contains(err.Error(), "conflict") {
					// More conflicts in subsequent commits
					return &errors.UnresolvedConflictsError{}
				} else {
					return &errors.GitError{Operation: "continue rebase for child update", Err: err}
				}
			}

		case "squash":
			// Commit the squashed changes
			// Use custom update message if provided (from CLI or saved state), otherwise use default
			updateMsg := state.UpdateMessage
			if mergeOptions != nil && mergeOptions.UpdateMessage != nil && *mergeOptions.UpdateMessage != "" {
				updateMsg = *mergeOptions.UpdateMessage
			}
			if updateMsg == "" {
				updateMsg = fmt.Sprintf("Update %s: squashed changes from %s",
					currentChild, state.ParentBranch)
			} else {
				// For child updates, the "branch" is the child and "parent" is the source
				updateMsg = util.ExpandMessagePlaceholders(updateMsg, currentChild, state.ParentBranch)
			}
			err = repo.Commit(updateMsg, state.NoVerify)
			if err != nil {
				return &errors.GitError{Operation: "commit squashed child update", Err: err}
			}

		default: // "merge" or unknown
			// Complete the merge
			// Use custom update message if provided (from CLI or saved state), otherwise use default
			updateMsg := state.UpdateMessage
			if mergeOptions != nil && mergeOptions.UpdateMessage != nil && *mergeOptions.UpdateMessage != "" {
				updateMsg = *mergeOptions.UpdateMessage
			}
			if updateMsg == "" {
				updateMsg = fmt.Sprintf("Merge branch '%s' into %s",
					state.ParentBranch, currentChild)
			} else {
				// For child updates, the "branch" is the child and "parent" is the source
				updateMsg = util.ExpandMessagePlaceholders(updateMsg, currentChild, state.ParentBranch)
			}
			err = repo.Commit(updateMsg, state.NoVerify)
			if err != nil {
				return &errors.GitError{Operation: "commit child branch update", Err: err}
			}
		}

		// Mark this child as updated if not already done
		if !isChildUpdated(state, currentChild) {
			state.UpdatedBranches = append(state.UpdatedBranches, currentChild)
		}
		state.CurrentChildBranch = "" // Clear current child

		// Save state and continue
		if err := mergestate.SaveMergeState(repo, state); err != nil {
			return &errors.GitError{Operation: "save merge state", Err: err}
		}
	}

	return executeSteps(repo, cfg, state, branchConfig, resolvedOptions)
}

func handleAbort(repo *git.Repo, state *mergestate.MergeState) error {
	if state.CurrentStep == stepPreserveNote {
		return &errors.InvalidInputError{Message: "the rewrite has completed; resolve the note conflict and use --continue"}
	}
	// Choose which git operation to abort. During the child-update step the
	// in-progress operation uses the current child's downstream strategy, which
	// can differ from the parent merge strategy in state.MergeStrategy. Aborting
	// with the wrong strategy (e.g. a merge-abort while a rebase is in progress)
	// leaves a stray operation behind, so resolve the child's strategy here.
	strategy := state.MergeStrategy
	if state.CurrentStep == stepUpdateChildren {
		currentChild := state.CurrentChildBranch
		if currentChild == "" {
			if cur, curErr := repo.GetCurrentBranch(); curErr == nil {
				currentChild = cur
			}
		}
		if state.ChildStrategies != nil && currentChild != "" {
			if s, ok := state.ChildStrategies[currentChild]; ok && s != "" {
				strategy = s
			}
		}
	}

	// Abort the in-progress operation based on the resolved strategy
	var err error
	switch strategy {
	case strategyMerge:
		err = repo.MergeAbort()
	case strategyRebase:
		err = repo.RebaseAbort()
	default:
		err = repo.MergeAbort() // Default to merge abort
	}

	if err != nil {
		return &errors.GitError{Operation: "abort merge", Err: err}
	}

	// Checkout the original branch — skipped when it has its own worktree
	// separate from repo (left untouched by a #175 redirect): there is
	// nothing to return to, since the branch is already checked out exactly
	// where it needs to be, and checking it out again here would fail
	// outright.
	if separate, err := topicHasSeparateWorktree(repo, state.FullBranchName); err != nil {
		return &errors.GitError{Operation: "look up worktree for branch", Err: err}
	} else if !separate {
		if err := repo.Checkout(state.FullBranchName); err != nil {
			return &errors.GitError{Operation: fmt.Sprintf("checkout original branch '%s'", state.FullBranchName), Err: err}
		}
	}

	// Clear the merge state
	if err := mergestate.ClearMergeState(repo); err != nil {
		return &errors.GitError{Operation: "clear merge state", Err: err}
	}

	return nil
}

// =============================================================================
// STEP HANDLERS (Called by state machine)
// =============================================================================

// handleMergeStep handles the merge step of the finish operation
func handleMergeStep(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, branchConfig config.BranchConfig, resolvedOptions *config.ResolvedFinishOptions) error {
	// Re-check the --ff-only precondition immediately before the merge. The gate in
	// executeFinish is a time-of-check: the pre-finish hook runs between the two, and a
	// hook (or a concurrent process) that advances the *parent* would make this merge a
	// merge commit — exactly what --ff-only exists to prevent. A hook that advances the
	// *topic*, the common version-bump case, keeps the parent an ancestor and still
	// fast-forwards, so it passes here as before.
	//
	// Unlike the precondition gate this is not a "nothing was mutated" failure: the
	// pre-finish hook has already run and whatever it did stands. Nothing has been
	// merged, though, so there is no operation to resume — the merge state written by
	// finishBranch is cleared rather than left for --continue.
	//
	// Only the initial finish reaches this code. --continue completes the merge in
	// handleContinue and advances the step before re-entering the state machine, and
	// integrate can never resolve to the ff-only mode.
	//
	// The merge below additionally passes --ff-only to git, which enforces the same
	// invariant atomically and overrides a repository-level merge.ff=false. This check
	// remains because it produces the actionable error, and because it fails before the
	// parent branch is even checked out.
	if resolvedOptions.RequireFastForward {
		if ffErr := requireFastForwardable(repo, state.FullBranchName, state.ParentBranch); ffErr != nil {
			if clearErr := mergestate.ClearMergeState(repo); clearErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: Failed to clear merge state: %v\n", clearErr)
			}
			return ffErr
		}
	}

	// Checkout target branch
	err := repo.Checkout(state.ParentBranch)
	if err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("checkout target branch '%s'", state.ParentBranch), Err: err}
	}
	fmt.Printf("Switched to branch '%s'\n", state.ParentBranch)

	// Update state with the resolved strategy (might be different from branch default)
	state.MergeStrategy = resolvedOptions.MergeStrategy

	// Under --ff-only the merge has to move the parent onto the very object the gate
	// judged, so it names the topic by its fully qualified ref: a tag sharing the branch
	// name wins git's revision lookup, and one pointing at the parent would make the
	// merge a no-op ("Already up to date") while finish went on to tag and delete a
	// branch whose tip never landed. The qualification is confined to this mode because
	// git echoes the given name in the default merge message ("Merge branch
	// 'refs/heads/feature/x'"), and an --ff-only merge is the one that never writes one.
	mergeRef := state.FullBranchName
	if resolvedOptions.RequireFastForward {
		mergeRef = "refs/heads/" + state.FullBranchName
	}

	// Perform merge based on resolved strategy
	fmt.Printf("Merging using strategy: %v\n", resolvedOptions.MergeStrategy)
	var mergeErr error
	switch resolvedOptions.MergeStrategy {
	case strategyRebase:
		fmt.Printf("Rebase strategy selected\n")
		// For rebase, we need to:
		// 1. Stay on feature branch — skipped under --ff-only, along with the
		//    rebase call itself in step 2: with nothing to rebase, execution
		//    goes straight to checking the parent out and performing the
		//    direct ff-only merge in step 3. Skipping this checkout too, not
		//    only the rebase call, is what actually makes executeFinish's
		//    --ff-only exemption from the rebase-worktree refusal hold —
		//    unconditional, it would still fail against a topic branch that
		//    has its own separate worktree, exactly the case the guard
		//    refuses everywhere else and the exemption assumes never reaches
		//    here.
		if !resolvedOptions.RequireFastForward {
			err = repo.Checkout(state.FullBranchName)
			if err != nil {
				return &errors.GitError{Operation: "checkout feature branch for rebase", Err: err}
			}
		}
		// 2. Rebase onto target branch with options — never under --ff-only, which
		//    promises the tested topic tip lands unchanged. The checks above prove the
		//    parent is an ancestor of the topic, which makes the rebase a no-op; if the
		//    parent moves between them and here, the rebase would rewrite the topic onto
		//    that new parent and hand the merge below a fast-forward it must not have.
		//    Skipping closes that window rather than narrowing it: git's own --ff-only
		//    then rejects the merge and the topic keeps its commits.
		if !resolvedOptions.RequireFastForward {
			mergeErr = repo.RebaseWithOptions(state.ParentBranch, resolvedOptions.PreserveMerges)
		}
		if mergeErr == nil {
			if err := findRebasedNoteDestination(repo, state); err != nil {
				return err
			}
			// 3. If rebase succeeds, checkout target and merge
			err = repo.Checkout(state.ParentBranch)
			if err != nil {
				return &errors.GitError{Operation: "checkout target branch after rebase", Err: err}
			}
			// Use custom merge message if provided, otherwise use default
			if resolvedOptions.MergeMessage != "" {
				expandedMsg := util.ExpandMessagePlaceholders(resolvedOptions.MergeMessage, state.FullBranchName, state.ParentBranch)
				mergeErr = repo.MergeWithMessage(mergeRef, expandedMsg, resolvedOptions.NoFastForward, resolvedOptions.RequireFastForward, resolvedOptions.NoVerify)
			} else {
				mergeErr = repo.MergeWithOptions(mergeRef, resolvedOptions.NoFastForward, resolvedOptions.RequireFastForward, resolvedOptions.NoVerify)
			}
		}
	case strategySquash:
		// Unreachable under --ff-only: a squash always writes a new commit, so the two
		// are rejected as a conflicting combination before finish runs.
		if state.NoteAnchor != "" {
			mergeErr = repo.MergeSquashAllowEmpty(state.FullBranchName, resolvedOptions.SquashMessage, resolvedOptions.NoVerify)
		} else {
			mergeErr = repo.MergeSquashWithMessage(state.FullBranchName, resolvedOptions.SquashMessage, resolvedOptions.NoVerify)
		}
		if mergeErr == nil && state.NoteAnchor != "" {
			state.NoteDestination, err = repo.CommitID("HEAD")
			if err != nil {
				return err
			}
		}
	case strategyMerge:
		if resolvedOptions.MergeMessage != "" {
			expandedMsg := util.ExpandMessagePlaceholders(resolvedOptions.MergeMessage, state.FullBranchName, state.ParentBranch)
			mergeErr = repo.MergeWithMessage(mergeRef, expandedMsg, resolvedOptions.NoFastForward, resolvedOptions.RequireFastForward, resolvedOptions.NoVerify)
		} else {
			mergeErr = repo.MergeWithOptions(mergeRef, resolvedOptions.NoFastForward, resolvedOptions.RequireFastForward, resolvedOptions.NoVerify)
		}
	default:
		return &errors.GitError{Operation: fmt.Sprintf("unknown merge strategy: %s", resolvedOptions.MergeStrategy), Err: nil}
	}

	if mergeErr != nil {
		// Git refused the --ff-only merge: the parent moved after the re-check above, so
		// what the gate would have reported is what happened. Report it as the gate error
		// rather than a generic merge failure, and leave the repository as the earlier
		// abort does — no merge state to resume, back on the topic branch. The merge
		// itself changed nothing, and the parent's own move stands either way.
		if goerrors.Is(mergeErr, git.ErrNotFastForward) {
			if clearErr := mergestate.ClearMergeState(repo); clearErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: Failed to clear merge state: %v\n", clearErr)
			}
			// Skipped, like the same check elsewhere, when the branch has its
			// own worktree separate from repo: nothing to return to there,
			// and the checkout would just fail.
			if separate, wtErr := topicHasSeparateWorktree(repo, state.FullBranchName); wtErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: %v\n", wtErr)
			} else if !separate {
				if checkoutErr := repo.Checkout(state.FullBranchName); checkoutErr != nil {
					fmt.Fprintf(os.Stderr, "Warning: Failed to return to branch '%s': %v\n", state.FullBranchName, checkoutErr)
				}
			}
			return &errors.NotFastForwardableError{Parent: state.ParentBranch, Topic: state.FullBranchName}
		}
		if strings.Contains(mergeErr.Error(), "conflict") {
			// Save state before returning conflict error
			state.CurrentStep = stepMerge
			if err := mergestate.SaveMergeState(repo, state); err != nil {
				return &errors.GitError{Operation: "save merge state", Err: err}
			}

			// Generate and print detailed conflict message
			msg := generateConflictMessage(state, cfg, resolvedOptions)
			fmt.Println(msg)
			return &errors.UnresolvedConflictsError{}
		}
		return &errors.GitError{Operation: "merge branch", Err: mergeErr}
	}

	// Move to next step (tag creation)
	state.CurrentStep = stepCreateTag
	if state.NoteDestination != "" {
		state.CurrentStep = stepPreserveNote
	}
	if err := mergestate.SaveMergeState(repo, state); err != nil {
		return &errors.GitError{Operation: "save merge state", Err: err}
	}

	return nil
}

// handleCreateTagStep handles the tag creation step
func handleCreateTagStep(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, resolvedOptions *config.ResolvedFinishOptions) error {
	if resolvedOptions.ShouldTag {
		// Apply tag message filter for any branch type configured with tagging
		// The filter script (filter-flow-{branchType}-finish-tag-message) decides what to do
		remote := cfg.Remote

		ctx := hooks.FilterContext{
			BranchType: state.BranchType,
			BranchName: state.BranchName,
			Version:    resolvedOptions.TagName,
			TagMessage: resolvedOptions.TagMessage,
			BaseBranch: state.ParentBranch,
			FullBranch: state.FullBranchName,
			Origin:     remote,
		}

		filteredMessage, err := hooks.RunTagMessageFilter(repo, state.BranchType, ctx)
		if err != nil {
			return &errors.GitError{Operation: "run tag message filter", Err: err}
		}
		if filteredMessage != resolvedOptions.TagMessage {
			fmt.Printf("Tag message filter modified the message\n")
			resolvedOptions.TagMessage = filteredMessage
		}

		if err := createTagForBranchResolved(repo, state, resolvedOptions); err != nil {
			return err
		}
	}

	// Move to next step
	state.CurrentStep = stepUpdateChildren
	if err := mergestate.SaveMergeState(repo, state); err != nil {
		return &errors.GitError{Operation: "save merge state", Err: err}
	}
	return nil
}

// handleUpdateChildrenStep handles updating child base branches
func handleUpdateChildrenStep(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, branchConfig config.BranchConfig, resolvedOptions *config.ResolvedFinishOptions) error {
	// Find next child branch to update
	nextBranch := findNextBranchToUpdate(state)

	// If no more branches to update, move to the appropriate terminal step.
	// Integrate never deletes the integrated branch, so it terminates via
	// stepIntegrateDone instead of stepDeleteBranch.
	if nextBranch == "" {
		if state.Action == "integrate" {
			state.CurrentStep = stepIntegrateDone
		} else {
			state.CurrentStep = stepDeleteBranch
		}
		if err := mergestate.SaveMergeState(repo, state); err != nil {
			return &errors.GitError{Operation: "save merge state", Err: err}
		}
		return nil
	}

	// Update the next child branch
	if err := updateChildBranch(repo, cfg, nextBranch, state); err != nil {
		return err
	}

	// Mark this branch as updated and clear current child
	state.UpdatedBranches = append(state.UpdatedBranches, nextBranch)
	state.CurrentChildBranch = "" // Clear after successful update
	if err := mergestate.SaveMergeState(repo, state); err != nil {
		return &errors.GitError{Operation: "save merge state", Err: err}
	}

	// Continue with next branch
	return nil
}

// landingBranch returns the branch a completed finish leaves the user on: the
// last auto-update child of the parent that the integration sequence processed,
// or the parent itself when the parent has no auto-update children. Children are
// collected from configuration in sorted order and persisted in the merge state,
// so the result is stable across runs and identical on --continue even if the
// configuration changed while conflicts were being resolved.
func landingBranch(state *mergestate.MergeState) string {
	if n := len(state.ChildBranches); n > 0 {
		return state.ChildBranches[n-1]
	}
	return state.ParentBranch
}

// handleDeleteBranchStep handles branch deletion
func handleDeleteBranchStep(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, resolvedOptions *config.ResolvedFinishOptions) error {
	// Apply keep logic: if keep is set, it overrides individual settings
	keepRemote := resolvedOptions.KeepRemote
	keepLocal := resolvedOptions.KeepLocal
	if resolvedOptions.Keep {
		keepRemote = true
		keepLocal = true
	}

	// Clear the merge state first, before anything below. By this point all
	// merges, tags, and child updates are complete — the state is only needed
	// for conflict recovery, which is no longer possible — so it is cleared
	// unconditionally rather than contingent on what follows succeeding.
	// state itself (the in-memory struct) stays valid for the rest of this
	// function; only its on-disk copy goes away.
	if err := mergestate.ClearMergeState(repo); err != nil {
		return &errors.GitError{Operation: "clear merge state", Err: err}
	}

	// Delete the remote branch (if any) BEFORE freeing the worktree (#175):
	// freeing is a one-way trip (a git-flow-created worktree is removed
	// outright; a hand-made one, detached, does not un-detach itself), and a
	// remote that rejects the deletion — a protected branch, a permission
	// error — must leave the worktree, and the local branch below it, exactly
	// as they were rather than losing the worktree for a finish that then
	// doesn't complete.
	if err := deleteRemoteBranchIfNeeded(repo, state, cfg.Remote, keepRemote); err != nil {
		return err
	}

	// Free the topic branch's worktree (#175) before the branch is checked away
	// from and deleted below — a branch checked out in a linked worktree cannot
	// be deleted while it is checked out there. Re-derives provenance fresh
	// rather than trusting an earlier lookup (cheap, and immune to staleness
	// across a --continue). Skipped when the branch is being kept: nothing is
	// forcing the worktree to go anywhere in that case.
	if !keepLocal {
		// The navigation destination is repo's OWN current worktree — not a
		// fresh WorktreeForBranch(state.ParentBranch) lookup. repo has been
		// bound to the redirect target since finishBranch and never moves
		// again, so it already IS wherever landing is about to be checked
		// out; re-deriving the parent's worktree instead used to go stale
		// once an auto-update child was checked out there ahead of the
		// parent, at which point WorktreeForBranch(parent) finds nothing and
		// a stranded user was sent to main instead of where finish actually
		// landed.
		mainWorkTree, err := repo.MainWorkTree()
		if err != nil {
			return &errors.GitError{Operation: "resolve the main worktree", Err: err}
		}
		parentWorktree := ""
		if !git.SamePath(repo.WorkTree(), mainWorkTree) {
			parentWorktree = repo.WorkTree()
		}
		freedRepo, err := freeWorktreeForBranch(repo, state.FullBranchName, WorktreeCleanupOptions{Keep: state.KeepWorktree, Force: state.ForceWorktree}, parentWorktree)
		if err != nil {
			return err
		}
		repo = freedRepo
	}

	// Land on the integration branch: the last auto-update child of the parent,
	// or the parent when there is none. The checkout also guarantees HEAD is not
	// on the branch about to be deleted. It is a no-op in every normal path (HEAD
	// is already there by construction) and only does real work when --continue
	// resumes directly at this step.
	landing := landingBranch(state)
	if err := repo.Checkout(landing); err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("checkout branch '%s'", landing), Err: err}
	}

	// Delete the local branch now that its worktree, if any, is free.
	// Use force delete since we've already merged the branch
	forceDelete := true
	if err := deleteLocalBranchIfNeeded(repo, state, keepLocal, forceDelete); err != nil {
		return err
	}

	// Clean up base branch configuration if branch was deleted
	if !keepLocal {
		configKey := git.BaseBranchKey(state.FullBranchName)
		if err := repo.UnsetConfigIfPresent(configKey); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: Failed to clean up base config: %v\n", err)
		}
	}

	// Push stage: runs after all local work is complete and the merge state is
	// cleared. A missing remote is a skip (exit 0); a rejected push is a real
	// error, leaving the completed local finish as-is.
	if err := pushFinishedBranches(repo, cfg, state, resolvedOptions); err != nil {
		return err
	}

	fmt.Printf("Successfully finished branch '%s' and updated %d child base branches\n", state.FullBranchName, len(state.UpdatedBranches))
	fmt.Printf("You are now on branch '%s'\n", landing)

	// Run post-hook after successful completion
	hookCtx := hooks.HookContext{
		BranchType: state.BranchType,
		BranchName: state.BranchName,
		FullBranch: state.FullBranchName,
		BaseBranch: state.ParentBranch,
		Origin:     cfg.Remote,
		ExitCode:   0, // Success
	}
	// Set version for branches configured with tagging
	if resolvedOptions.ShouldTag {
		hookCtx.Version = state.BranchName
	}

	result := hooks.RunPostHook(repo, state.BranchType, hooks.HookActionFinish, hookCtx)
	if result.Executed && result.Output != "" {
		fmt.Print(result.Output)
	}

	return nil
}

// pushFinishedBranches pushes the branches modified by the finish (the target
// branch plus each auto-updated child base branch) and the created tag to the
// configured remote, according to the resolved push options. It runs as the final
// stage of a completed finish.
//
// Behavior:
//   - Nothing to push (neither branches nor tag enabled): no-op, no output.
//   - Remote not configured: prints a skip note and returns nil (exit 0).
//   - A push failure (e.g. non-fast-forward rejection): returns the error
//     verbatim, which propagates to a non-zero exit. The completed local finish
//     is left as-is (nothing is rolled back).
func pushFinishedBranches(repo *git.Repo, cfg *config.Config, state *mergestate.MergeState, resolvedOptions *config.ResolvedFinishOptions) error {
	// Only push the tag if one was actually created.
	tagToPush := resolvedOptions.PushTag && resolvedOptions.ShouldTag

	// Nothing to do.
	if !resolvedOptions.PushBranches && !tagToPush {
		return nil
	}

	remote := cfg.Remote

	// A missing remote is a skip-with-note, not an error.
	if !repo.RemoteExists(remote) {
		fmt.Printf("Note: Remote '%s' not configured, skipping push\n", remote)
		return nil
	}

	fmt.Printf("Pushing to remote '%s'...\n", remote)

	if resolvedOptions.PushBranches {
		// Ordered, de-duplicated branch list: parent first, then updated children,
		// skipping any child equal to the parent.
		branches := []string{state.ParentBranch}
		for _, child := range state.UpdatedBranches {
			if child != state.ParentBranch {
				branches = append(branches, child)
			}
		}

		for _, branch := range branches {
			if err := repo.PushRef(remote, branch); err != nil {
				return &errors.GitError{Operation: fmt.Sprintf("push branch '%s'", branch), Err: err}
			}
			fmt.Printf("  %s -> %s/%s\n", branch, remote, branch)
		}
	}

	if tagToPush {
		if err := repo.PushTag(remote, resolvedOptions.TagName); err != nil {
			return &errors.GitError{Operation: fmt.Sprintf("push tag '%s'", resolvedOptions.TagName), Err: err}
		}
		fmt.Printf("  %s (tag) -> %s\n", resolvedOptions.TagName, remote)
	}
	if state.NoteAnchor != "" {
		if err := repo.PushNotes(remote); err != nil {
			return fmt.Errorf("finish completed and refs pushed, but notes synchronization failed: %w", err)
		}
	}

	return nil
}

// handleIntegrateDoneStep terminates an integrate operation. Unlike finish, it
// never deletes the integrated branch (base branches are permanent): it checks
// out the parent branch and clears the merge state.
func handleIntegrateDoneStep(repo *git.Repo, state *mergestate.MergeState) error {
	// Ensure we end up on the parent branch.
	if err := repo.Checkout(state.ParentBranch); err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("checkout parent branch '%s'", state.ParentBranch), Err: err}
	}

	// Clear the merge state: all merges, tags, and child updates are complete.
	if err := mergestate.ClearMergeState(repo); err != nil {
		return &errors.GitError{Operation: "clear merge state", Err: err}
	}

	fmt.Printf("Successfully integrated '%s' into '%s' and updated %d child base branch(es)\n", state.FullBranchName, state.ParentBranch, len(state.UpdatedBranches))
	return nil
}

// =============================================================================
// HELPER FUNCTIONS (Called by step handlers and main flow)
// =============================================================================

// findFinishStateAcrossWorktrees searches every worktree of the repository
// for an in-progress finish operation on fullBranchName, returning a repo
// handle bound to whichever one has it, or nil if none do.
//
// Replaces an earlier approach that RECOMPUTED where the initial run's
// redirect would have landed (the parent's own worktree, or main) and
// checked only there. That works for a merge-step conflict, where the parent
// is still checked out at the redirect target — but not once
// handleUpdateChildrenStep has moved on to a child, which checks the CHILD
// out at that same location instead, making WorktreeForBranch(parent) return
// nil and the recompute miss the state entirely (a real gap: found by an
// audit after the fifth review round, since no round or test ever combined
// worktrees with auto-update children). A direct search has no such
// assumption — it finds the state wherever it actually is, regardless of
// which step conflicted or what is currently checked out where.
//
// A worktree whose directory is gone, or that fails to open for any other
// reason, is skipped rather than treated as an error: the caller's own
// fallback (report "no merge in progress") is exactly right for a repo this
// function cannot make sense of.
func findFinishStateAcrossWorktrees(repo *git.Repo, fullBranchName string) *git.Repo {
	entries, err := repo.ListWorktrees()
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		candidate, openErr := git.Open(entry.Path)
		if openErr != nil {
			continue
		}
		if !mergestate.IsMergeInProgress(candidate) {
			continue
		}
		state, loadErr := mergestate.LoadMergeState(candidate)
		if loadErr != nil || state == nil {
			continue
		}
		if state.Action == "finish" && state.FullBranchName == fullBranchName {
			return candidate
		}
	}
	return nil
}

// refuseIfChildWorktreeConflicts returns a ChildBranchWorktreeError for the
// first child branch (of childBranches) whose own separate worktree does not
// match the one repo is bound to. repo is expected to already be the
// redirect target — the point of this check is exactly that finish is about
// to check each of these branches out ON repo, later, in
// handleUpdateChildrenStep.
func refuseIfChildWorktreeConflicts(repo *git.Repo, childBranches []string) error {
	for _, child := range childBranches {
		entry, err := repo.WorktreeForBranch(child)
		if err != nil {
			return &errors.GitError{Operation: "look up worktree for branch", Err: err}
		}
		if entry != nil && !entry.Main && !git.SamePath(repo.WorkTree(), entry.Path) {
			return &errors.ChildBranchWorktreeError{Branch: child, Path: entry.Path}
		}
	}
	return nil
}

// resolveBranchName tries to find the branch name with and without prefix
func resolveBranchName(repo *git.Repo, name string, branchConfig config.BranchConfig) (string, error) {
	// Try name as-is first
	if err := repo.BranchExists(name); err == nil {
		return name, nil
	}

	// If not found as-is, try with prefix
	if !strings.HasPrefix(name, branchConfig.Prefix) {
		fullName := branchConfig.Prefix + name
		if err := repo.BranchExists(fullName); err == nil {
			return fullName, nil
		}
	}

	return "", &errors.BranchNotFoundError{BranchName: name}
}

// createTagForBranchResolved creates a tag using resolved options
func createTagForBranchResolved(repo *git.Repo, state *mergestate.MergeState, options *config.ResolvedFinishOptions) error {
	// Determine if we should use message file
	useMessageFile := options.MessageFile != ""

	// Normalize a relative message-file path against the invocation directory.
	// The tag is created via `git tag -F` running in the work tree, so without
	// this a relative path (from --messagefile or gitflow.<type>.finish.messagefile)
	// would resolve against the work-tree root instead of the directory git-flow
	// was invoked from — the invocation-directory-relative meaning the user expects.
	messageFile := normalizeInvocationPath(options.MessageFile)

	// Create the tag using the git module
	gitTagOptions := &git.TagOptions{
		Message:     options.TagMessage,
		MessageFile: messageFile,
		Sign:        options.ShouldSign,
		SigningKey:  options.SigningKey,
	}

	// Use MessageFile if specified, otherwise use Message
	if useMessageFile {
		gitTagOptions.Message = "" // Clear message since we're using file
	} else {
		gitTagOptions.MessageFile = "" // Clear file since we're using message
	}

	if err := repo.CreateTag(options.TagName, gitTagOptions); err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("create tag '%s'", options.TagName), Err: err}
	}
	fmt.Printf("Created tag '%s'\n", options.TagName)
	return nil
}

// findNextBranchToUpdate finds the next child branch that needs updating
func findNextBranchToUpdate(state *mergestate.MergeState) string {
	for _, branch := range state.ChildBranches {
		alreadyUpdated := false
		for _, updated := range state.UpdatedBranches {
			if branch == updated {
				alreadyUpdated = true
				break
			}
		}
		if !alreadyUpdated {
			return branch
		}
	}
	return ""
}

// updateChildBranch updates a single child branch
func updateChildBranch(repo *git.Repo, cfg *config.Config, branchName string, state *mergestate.MergeState) error {
	fmt.Printf("Updating child base branch '%s' from '%s'...\n", branchName, state.ParentBranch)

	// Track which child branch we're updating
	state.CurrentChildBranch = branchName
	if err := mergestate.SaveMergeState(repo, state); err != nil {
		return &errors.GitError{Operation: "save merge state", Err: err}
	}

	// Get strategy from saved state if available, fallback to config
	strategy := ""
	if state.ChildStrategies != nil {
		strategy = state.ChildStrategies[branchName]
	}

	if strategy == "" {
		// Fallback to current config if not in state
		childBranchConfig, ok := cfg.Branches[branchName]
		if !ok {
			return &errors.GitError{Operation: fmt.Sprintf("get config for branch '%s'", branchName), Err: fmt.Errorf("branch config not found")}
		}
		strategy = childBranchConfig.DownstreamStrategy
	}

	// Expand placeholders in update message if provided
	// For child updates, the "branch" is the child and "parent" is the source
	updateMsg := state.UpdateMessage
	if updateMsg != "" {
		updateMsg = util.ExpandMessagePlaceholders(updateMsg, branchName, state.ParentBranch)
	}

	// Use the shared update logic with the determined strategy and custom message if provided
	err := update.UpdateBranchFromParentWithMessage(repo, branchName, state.ParentBranch, strategy, updateMsg, true, state)
	if err != nil {
		if _, ok := err.(*errors.UnresolvedConflictsError); ok {
			// Get resolved options for the message (might be nil, but generateConflictMessage handles that)
			var resolvedOptions *config.ResolvedFinishOptions
			if cfg != nil {
				// Try to resolve options for better tag information in message
				resolvedOptions = config.ResolveFinishOptions(cfg, state.BranchType, state.BranchName, nil, nil, nil, nil, nil, nil, nil)
			}

			// Generate and print detailed conflict message
			msg := generateConflictMessage(state, cfg, resolvedOptions)
			fmt.Println(msg)
			return err
		}
		return err
	}

	return nil
}

// deleteRemoteBranchIfNeeded deletes state's remote tracking branch unless
// keepRemote is set or no such branch exists.
//
// Split from local deletion (#175 follow-up) so handleDeleteBranchStep can
// run this BEFORE freeing the topic's worktree: freeing is a one-way trip (a
// git-flow-created worktree is removed outright; a hand-made one, detached,
// does not un-detach itself), and a remote that rejects the deletion — a
// protected branch, a permission error — must leave the worktree exactly as
// it was, not just the local branch. See deleteLocalBranchIfNeeded, which the
// worktree free step sits between this and.
func deleteRemoteBranchIfNeeded(repo *git.Repo, state *mergestate.MergeState, remote string, keepRemote bool) error {
	if keepRemote || !repo.RemoteBranchExists(remote, state.FullBranchName) {
		return nil
	}
	remoteBranch := fmt.Sprintf("%s/%s", remote, state.FullBranchName)
	if err := repo.DeleteRemoteBranch(remote, state.FullBranchName); err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("delete remote branch '%s'", remoteBranch), Err: err}
	}
	return nil
}

// deleteLocalBranchIfNeeded deletes state's local branch unless keepLocal is
// set. Runs after the worktree holding it (if any) has already been freed —
// see deleteRemoteBranchIfNeeded's comment for why the two are split and
// ordered around that step rather than run back to back.
func deleteLocalBranchIfNeeded(repo *git.Repo, state *mergestate.MergeState, keepLocal, forceDelete bool) error {
	if keepLocal {
		return nil
	}
	if err := repo.DeleteBranch(state.FullBranchName, forceDelete); err != nil {
		return &errors.GitError{Operation: fmt.Sprintf("delete branch '%s'", state.FullBranchName), Err: err}
	}
	return nil
}

// isChildUpdated checks if a child branch has already been marked as updated
func isChildUpdated(state *mergestate.MergeState, childName string) bool {
	for _, updated := range state.UpdatedBranches {
		if updated == childName {
			return true
		}
	}
	return false
}

// generateConflictMessage generates a human-readable conflict message with progress information
func generateConflictMessage(state *mergestate.MergeState, cfg *config.Config, resolvedOptions *config.ResolvedFinishOptions) string {
	var msg strings.Builder

	isIntegrate := state.Action == "integrate"

	// Header
	if isIntegrate {
		msg.WriteString(fmt.Sprintf("Merge conflict detected while integrating '%s' into '%s'\n\n", state.FullBranchName, state.ParentBranch))
	} else {
		msg.WriteString(fmt.Sprintf("Merge conflict detected while finishing %s/%s\n\n", state.BranchType, state.BranchName))
	}

	// What happened section
	msg.WriteString("What happened:\n")
	if state.CurrentStep == stepMerge {
		msg.WriteString(fmt.Sprintf("  Trying to merge '%s' into '%s' using %s strategy\n", state.FullBranchName, state.ParentBranch, state.MergeStrategy))
	} else if state.CurrentStep == stepUpdateChildren && state.CurrentChildBranch != "" {
		msg.WriteString(fmt.Sprintf("  Successfully merged '%s' into '%s'\n", state.FullBranchName, state.ParentBranch))
		strategy := "merge"
		if state.ChildStrategies != nil && state.ChildStrategies[state.CurrentChildBranch] != "" {
			strategy = state.ChildStrategies[state.CurrentChildBranch]
		}
		msg.WriteString(fmt.Sprintf("  Now updating '%s' from '%s' using %s strategy\n", state.CurrentChildBranch, state.ParentBranch, strategy))
	}

	// Where we are section - show all steps as natural progression
	msg.WriteString("\nWhere we are:\n")
	if isIntegrate {
		msg.WriteString("  ✓ Started integrate operation\n")
	} else {
		msg.WriteString("  ✓ Started finish operation\n")
	}

	// Merge step
	if state.CurrentStep == stepMerge {
		msg.WriteString(fmt.Sprintf("  ✗ Merge into %s (conflict here)\n", state.ParentBranch))
	} else {
		msg.WriteString(fmt.Sprintf("  ✓ Merged into %s\n", state.ParentBranch))
	}

	// Tag step (only show if tags will be created)
	if state.CurrentStep == stepCreateTag || state.CurrentStep == stepUpdateChildren || state.CurrentStep == stepDeleteBranch {
		if resolvedOptions != nil && resolvedOptions.ShouldTag {
			msg.WriteString(fmt.Sprintf("  ✓ Created tag '%s'\n", resolvedOptions.TagName))
		}
	} else if resolvedOptions != nil && resolvedOptions.ShouldTag {
		msg.WriteString(fmt.Sprintf("  ⧖ Create tag '%s'\n", resolvedOptions.TagName))
	}

	// Child branch updates - show each as individual step
	if len(state.ChildBranches) > 0 {
		for _, child := range state.ChildBranches {
			isUpdated := isChildUpdated(state, child)
			isCurrentConflict := state.CurrentStep == stepUpdateChildren && state.CurrentChildBranch == child

			if isUpdated {
				msg.WriteString(fmt.Sprintf("  ✓ Update %s from %s\n", child, state.ParentBranch))
			} else if isCurrentConflict {
				msg.WriteString(fmt.Sprintf("  ✗ Update %s from %s (conflict here)\n", child, state.ParentBranch))
			} else {
				msg.WriteString(fmt.Sprintf("  ⧖ Update %s from %s\n", child, state.ParentBranch))
			}
		}
	}

	// Delete branch step (finish only — integrate never deletes the branch)
	if !isIntegrate {
		if state.CurrentStep == stepDeleteBranch {
			msg.WriteString(fmt.Sprintf("  ✓ Delete %s branch\n", state.BranchType))
		} else {
			msg.WriteString(fmt.Sprintf("  ⧖ Delete %s branch\n", state.BranchType))
		}
	}

	// Resolution instructions
	msg.WriteString("\nTo continue:\n")
	msg.WriteString("  1. Resolve the conflicts in your files\n")
	msg.WriteString("  2. Stage resolved files: git add <files>\n")
	if isIntegrate {
		msg.WriteString("  3. Continue: git flow integrate --continue\n")
		msg.WriteString("\nTo abort: git flow integrate --abort")
	} else {
		msg.WriteString(fmt.Sprintf("  3. Continue: git flow %s finish --continue %s\n", state.BranchType, state.BranchName))
		msg.WriteString(fmt.Sprintf("\nTo abort: git flow %s finish --abort %s", state.BranchType, state.BranchName))
	}

	return msg.String()
}
