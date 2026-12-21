package commands

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
	"github.com/spf13/cobra"
)

// `ronja wf push` syncs the folder into YOUR draft — never into the live
// workflow, which the server refuses to accept file writes on anyway.
//
// The order of operations is the design. Local guards first (they need no
// network and their diagnosis is entirely local), then a whole-folder validate
// (so a binding error is reported against the file that actually contains it),
// then the drift guard (so a web-builder edit to the same per-user draft is not
// silently overwritten), and only then the writes. Everything that can refuse
// does so before the first byte is persisted.
func newWorkflowPushCmd() *cobra.Command {
	var (
		noValidate   bool
		force        bool
		allowUnbound bool
	)
	cmd := &cobra.Command{
		Use:   "push",
		Short: "Sync this folder into your draft of the workflow",
		Long: `Sync this folder into your draft of the workflow.

Pushes to a DRAFT, always. If the workflow is live and you have no draft, one
is checked out for you; if the folder has never been pushed to this instance,
the workflow is created and the binding recorded in ronja.json.

Before writing anything, push validates the whole folder server-side and
refuses on any error — the file-save path reports binding problems against
whichever file you happened to be writing, so one extra round trip buys an
error that names the right file. --no-validate skips it.

It also refuses when the draft changed on the server since your last sync (the
web builder edits the same draft), listing what moved. --force overwrites.

A push that lands with a DROPPED binding — a {{ secret }} marker naming a secret
you cannot reach — writes the files and then exits non-zero: the workflow is
saved, and every run that touches the marker fails. Use
--allow-dropped-bindings if you mean to bind it later.

Publishing is a separate step:

  ronja wf publish                 commit the draft, or submit it for review`,
		Args: folderNoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveDeployInstance(false)
			if err != nil {
				return err
			}
			f, err := openFolderForDeploy(cmd.Context(), resolved, wfdir.WorkflowKind)
			if err != nil {
				return err
			}
			result, err := runPush(cmd.Context(), f, pushOptions{
				Validate: !noValidate, Force: force, AllowDroppedBindings: allowUnbound,
			})
			// The report is emitted even on failure: a push that stopped
			// halfway has already written files, and "which ones" is the first
			// thing anyone needs to know.
			printManagedNotices(f.notices)
			if result != nil {
				result.ManagedInGit = f.notices
				if flagJSON {
					if emitErr := emitJSON(result); emitErr != nil {
						return emitErr
					}
				} else {
					printStackLine(f)
					printPushReport(result)
				}
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&noValidate, "no-validate", false,
		"skip the server-side validation pass before pushing")
	cmd.Flags().BoolVar(&force, "force", false,
		"push even though the draft changed on the server since your last sync")
	cmd.Flags().BoolVar(&allowUnbound, "allow-dropped-bindings", false,
		"exit zero even though the save dropped a binding it could not reach")
	return cmd
}

type pushOptions struct {
	Validate bool
	Force    bool
	// AllowDroppedBindings accepts a push that lands with a binding the save
	// filtered out. See droppedBindings for why the default is to refuse, and
	// why this is a FLAG rather than a TTY or --json test: the exit code has to
	// mean the same thing wherever it is read, and a flag nobody types by
	// accident is how this CLI already spells "I know, and I mean it"
	// (--force, --write-live, --no-validate).
	AllowDroppedBindings bool
	// LiveFirst compares the folder against the LIVE row before anything is
	// checked out, and when the live row already holds it — files and every
	// piece of metadata the push writes — returns UpToDate having written
	// nothing at all: no checkout, no validate, no file write, no patch. See
	// pushNothingLiveHolds and workflowRowHoldsFolder.
	//
	// `sync apply` sets it and nothing else does. A single-folder `wf push`
	// opening a draft is the classic check-out gesture, and `wf test` runs that
	// draft and refuses without one, so "nothing to write, no draft" is the
	// deploy verb's rule and never a change to push.
	//
	// The comparison is made whether or not a draft is already open, and that
	// is load-bearing for the publish gate in applyFolder: a draft that
	// pre-exists an up-to-date apply can then only be one holding something
	// live does not, so pre-existence alone decides the publish.
	LiveFirst bool
	// Apply is the push run by `sync apply`: a drift refusal names what works
	// from there (it has no --force), and a folder whose live row changed
	// since its baseline is refused BEFORE a checkout that would only copy it
	// — no draft is opened and withdrawn for nothing.
	Apply bool
	// Pull is the push a pull runs to anchor what it wrote, which writes no
	// tags.
	Pull bool
}

// pushResult is the --json shape and the human renderer's input, so the two
// cannot describe different things.
type pushResult struct {
	// Created reports that this push brought the workflow into existence.
	Created bool `json:"created"`
	// RuntimeVersion is the runtime this push WROTE — at create, or on the one-way
	// upgrade a later push can carry. Absent when the push did not write it,
	// rather than restated from the row: reporting a value it did not send would
	// read as a claim it re-asserted one.
	RuntimeVersion int `json:"runtimeVersion,omitempty"`
	// RuntimeUpgradedFrom is the runtime the row held BEFORE this push raised it.
	// Set only on an upgrade, so RuntimeVersion alone cannot tell a create from a
	// conversion and this is what says which happened.
	RuntimeUpgradedFrom int `json:"runtimeUpgradedFrom,omitempty"`
	// RuntimePinned reports that the folder named no runtime and this push, which
	// created its workflow, pinned RuntimeVersion — the instance's default — into
	// ronja.json. The folder now says something its author never wrote, so the
	// report says so.
	RuntimePinned bool `json:"runtimePinned,omitempty"`
	// WorkflowID is the STABLE identity (what ronja.json records); DraftID is
	// the row the files were actually written to. For a parentless draft they
	// are the same id.
	WorkflowID string   `json:"workflowID"`
	DraftID    string   `json:"draftID"`
	Pushed     []string `json:"pushed"`
	Deleted    []string `json:"deleted"`
	Unchanged  int      `json:"unchanged"`
	// UpToDate reports a push that had nothing to do: the folder, the draft and
	// the baseline already agree, so not one byte was written.
	UpToDate bool `json:"upToDate"`
	// DraftPreexisted reports that DraftID names a row that was ALREADY open
	// before this push ran, rather than one this push checked out (or created).
	//
	// It exists for `sync apply`, which has to tell an up-to-date push over a
	// FRESH checkout — a copy of live, holding nothing anybody needs published —
	// from an up-to-date push over a draft an earlier run left behind, whose
	// publish may never have landed. "Is a draft open" cannot tell them apart:
	// resolvePushTarget checks one out on the way past, so after ANY push the
	// answer is yes. See applyFolder.
	//
	// Under LiveFirst a folder the live row already holds never gets this far
	// — it returns with no DraftID — so an up-to-date LiveFirst push carrying
	// it names a draft holding what live does not.
	//
	// Deliberately NOT in the --json payload: it is a fact about the CLI's own
	// state machine rather than about the row, and the shape is a contract. Same
	// rule as URL above.
	DraftPreexisted bool `json:"-"`
	// DraftUnderReview reports that the draft written to has already been
	// submitted for admin review — the push changed what someone is reviewing.
	DraftUnderReview bool `json:"draftUnderReview"`
	// Metadata names the metadata this push actually CHANGED on the row (the
	// title, the entrypoint, the parameters, the declared calendar), rendered by
	// describePatch. Empty when the manifest and the row already agreed — and
	// empty for a field the server turned out not to have applied, so it never
	// claims a change that did not happen.
	Metadata string `json:"metadata,omitempty"`
	// ReportingTimezoneIgnored reports that the row did not end up holding the
	// calendar this push sent. Two ways to get there, and confirmDeclaredZone
	// tells them apart in the human warning: the server IGNORED the key (an
	// instance older than the workflow declared-zone column), or another writer
	// changed the zone between our PUT and the confirming read.
	//
	// It is machine-readable for the same reason the human warning exists at
	// all: the server accepts and silently DROPS an unknown key (gin binds
	// without DisallowUnknownFields), so nothing else about the response
	// distinguishes "applied" from "ignored".
	ReportingTimezoneIgnored bool `json:"reportingTimezoneIgnored,omitempty"`
	// DroppedBindings names the bindings this candidate's save FILTERS OUT — a
	// {{ secret }} marker naming a secret the author cannot reach. The push
	// LANDS: the workflow is written, the binding is not, and runs that touch
	// the marker fail. It is why the command exits non-zero, and it is a field
	// of its own rather than a substring of Warnings because that exit code is
	// the only thing CI reads.
	//
	// Empty under --no-validate, which is the pass that reports them: skipping
	// the check skips the verdict, exactly as it skips every other one.
	DroppedBindings []string `json:"droppedBindings,omitempty"`
	// DroppedBindingsAllowed reports that --allow-dropped-bindings was given, so
	// the drops above were accepted rather than refused. Without it the report
	// would tell a push that deliberately accepted them to go and fix them.
	DroppedBindingsAllowed bool `json:"droppedBindingsAllowed,omitempty"`
	// Tags is what this push did about the manifest's `tags`, nil with no key.
	// Written on the live workflow, never drafted.
	Tags *tagResult `json:"tags,omitempty"`
	// live is the live row the push found, empty when it created one.
	live boundRow
	// Warnings are the server's soft save-time notices, verbatim.
	Warnings []string              `json:"warnings"`
	Findings []api.ValidateFinding `json:"findings,omitempty"`
	Bindings *api.ValidateBindings `json:"bindings,omitempty"`
	// Error describes a push that stopped part-way. The result above then
	// describes what DID happen before it stopped, which is the state the
	// draft is now in.
	Error string `json:"error,omitempty"`
	// Conflict reports that what stopped this push was a file precondition
	// refusing — somebody wrote to the draft between the listing this push
	// compared against and its own write.
	//
	// It exists because Error is PROSE. A caller that has to tell "somebody
	// got there first, re-read and re-apply" from "this file was rejected" has
	// otherwise only substring-matching to do it with, and that breaks the day
	// the server rewords a message. Same reason publish reports
	// outcome:"conflict".
	Conflict bool `json:"conflict"`
	// Target names the instance and organization this push landed in, so a
	// mistake is visible where it happens rather than only from a later status.
	Target string `json:"target,omitempty"`
	// URL is the frontend page for the draft this push wrote to, as the SERVER
	// reported it, and is rendered by the human report only.
	//
	// Deliberately NOT in the --json payload: this shape is a contract for
	// anything scripting the CLI, and a caller that wants the link machine-
	// readably reads it straight off the API response (`ronja api
	// /api/v2/workflow/<id> --jq .url`), which is where it comes from anyway.
	URL string `json:"-"`
	// ManagedInGit is the workflow's `managedBy`, when a repository folder
	// other than this one deploys it (managed_notice.go): the classic-loop
	// notice, never a refusal.
	ManagedInGit []managedNotice `json:"managedInGit,omitempty"`
}

// newClient builds the client a push — and `wf run` — talks to. A package var,
// not a call to api.New, for one reason: the same one that makes stdin.go's
// isTerminal a var.
//
// The branches a mistake would turn into silent damage are the ones behind a
// TIMED-OUT write: the file reconcile below, and the run reconcile in
// workflow_runcmd.go, whose failure mode is a live workflow fired twice. A
// timeout is a deadline, so the only ways to reach either are to wait a real
// one out or to hand the client a transport that reports one. Tests do the
// second. Nothing in the CLI ever reassigns this.
var newClient = api.New

// refuseMissingEntrypoint is runPush's whole-folder local guard: the manifest
// names a file the folder does not hold, which is what a rename that left
// "entrypoint" behind looks like.
//
// A function rather than four lines inline because `sync apply`'s dry-run has to
// make the SAME refusal in the same words — see decideApplyPushPreflight. A
// folder holding it has a bound WorkflowID, so every decision about it is
// `update` and a preview that only asked those reported it deployable.
func refuseMissingEntrypoint(f *folder, local map[string]string) error {
	entrypoint := f.Manifest.Entrypoint
	if _, ok := local[entrypoint]; ok {
		return nil
	}
	return fmt.Errorf("the entrypoint %q is not in this folder — create it, or point \"entrypoint\" in %s at one of the files that is",
		entrypoint, wfdir.ManifestPath(f.Root))
}

// runPush is the whole state machine, kept out of the cobra closure so it is
// testable as a function and so the reporting path has exactly one shape.
//
// It returns (result, err): a non-nil result with a non-nil error is the
// partial-push case, and both halves matter.
func runPush(ctx context.Context, f *folder, opts pushOptions) (*pushResult, error) {
	result, err := runPushOnce(ctx, f, opts)
	if adoptedOnCreate(err) {
		// The create lost a race to this folder's own address and adopted the
		// winner by id; the push now runs as the UPDATE it is, drift guards and
		// all. Once: the binding is set, so the second run cannot create.
		result, err = runPushOnce(ctx, f, opts)
	}
	// The tags once the push has landed (a refused one writes none), on the
	// live row whether or not the code changed: they are not drafted.
	if err == nil && result != nil {
		if opts.Pull {
			if !tagsWait(result.live.id, result.live.lifecycle) {
				recordHeldTags(ctx, f.client(), manifestTaggedFile(f, result.live.id), f.tagRecordOf(wfdir.ManifestName, result.live.id))
			}
			return result, nil
		}
		result.Tags = reconcileLiveTags(ctx, f.client(), f, "ronja workflow publish",
			result.live.id, result.live.lifecycle)
		err = tagsNotAppliedIn([]fileTags{{wfdir.ManifestName, result.Tags}})
	}
	return result, err
}

// boundRow is the live workflow or data app a push found.
type boundRow struct{ id, lifecycle string }

// reconcileLiveTags writes a workflow or data app folder's `tags` on the live
// row. A row that is not live waits (tagsWaitReason).
// id and lifecycle are the bound row's, empty for a folder with none.
func reconcileLiveTags(ctx context.Context, client *api.Client, f *folder, publish, id, lifecycle string) *tagResult {
	file := manifestTaggedFile(f, id)
	if reason := tagsWaitReason(file.Noun, id, lifecycle, publish); reason != "" {
		if file.Tags == nil {
			return nil
		}
		return &tagResult{Outcome: tagOutcomeWaiting, Reason: reason, noun: file.Noun}
	}
	return reconcileTags(ctx, client, file, f.tagRecordOf(file.Path, file.ID))
}

func runPushOnce(ctx context.Context, f *folder, opts pushOptions) (*pushResult, error) {
	client := f.client()
	result := &pushResult{
		WorkflowID: f.Binding.WorkflowID,
		Target:     describeTarget(f.Resolved),
		Pushed:     []string{},
		Deleted:    []string{},
		Warnings:   []string{},
	}

	// 1. Local guards. Nothing here needs the network, and each refusal names a
	// file the author can act on immediately.
	local, enumeration, err := readLocalFiles(f.Root, f.Kind)
	if err != nil {
		return nil, err
	}
	for _, s := range enumeration.Skipped {
		fmt.Fprintf(os.Stderr, "  Note: skipping %s — %s\n", s.Path, s.Reason)
	}
	if err := checkPushable(local, f.Kind, maxFileBytes); err != nil {
		return nil, err
	}
	entrypoint := f.Manifest.Entrypoint
	if err := refuseMissingEntrypoint(f, local); err != nil {
		return nil, err
	}
	// The alias pre-flight, still with no network in sight: an unbound
	// declaration, a bind that answers nothing, or a source writing an id some
	// alias already owns. Each one is a folder this push would deploy wrong, and
	// each is answerable from the manifest and the files on disk. A workflow
	// folder's files claim no local names, so there are no stems to collide with.
	aliases := checkAliases(f.Manifest, f.selection(), f.Codec, local, nil, nil)
	if err := aliases.err(); err != nil {
		return nil, err
	}
	noteAliasWarnings(aliases)

	// 2. Read what is already on the server for this binding. Pure reads, and
	// deliberately BEFORE the validate gate: the target's persisted parameters
	// are part of what a save is checked against (a stale
	// parameters[N].optionsQuery is refused by the first file write), so a
	// validate that omitted them would pass and the push would then fail with
	// no file to blame it on.
	existing, err := inspectTarget(ctx, client, f)
	if err != nil {
		return nil, err
	}
	if row := existing.Workflow; row != nil {
		f.noteManagedBy(wfdir.ManagedWorkflow, row.IdentityID(), row.ManagedBy)
		result.live = boundRow{row.ID, row.Lifecycle}
	}
	featureID, err := featureIDFor(ctx, client, f, existing.Workflow)
	if err != nil {
		return nil, err
	}

	// 2b. The runtime, which moves ONE WAY and never onto retired 1 or 2. A
	// folder declaring a lower runtime than the row, a CREATE on retired runtime
	// 1 or 2, or a raise of a runtime-1 row to 2 is refused HERE — still in the
	// pure-read phase, before a workflow is created, a draft is checked out or a
	// file is written. An upgrade needs no decision: it is its own request, step
	// 8b.
	if err := checkRuntimeDrift(f, existing.Workflow); err != nil {
		return nil, err
	}
	if err := checkLanguageDrift(f, existing.Workflow); err != nil {
		return nil, err
	}
	// 2c. A CREATE names its runtime, always. A folder that names none (written
	// by hand, or by a `wf init` older than the pin) is pinned to the runtime the
	// instance creates on — asked, never assumed — BEFORE validate, so the
	// candidate is checked against the runtime it is then created on, and the
	// create sends it.
	//
	// IN MEMORY ONLY until the create lands: the manifest is saved by
	// resolvePushTarget once the workflow exists, so a push refused before then
	// (validation, a failed create) leaves ronja.json byte-identical.
	if f.Binding.WorkflowID == "" {
		if err := requireLanguageSupport(ctx, client, f); err != nil {
			return nil, err
		}
	}
	pinned := false
	if f.Binding.WorkflowID == "" && f.Manifest.Runtime == 0 {
		runtime, err := createRuntimeFor(ctx, client, f)
		if err != nil {
			return nil, err
		}
		f.Manifest.Runtime, pinned = runtime, true
	}

	// 2d. THE WRITE GATE, in an ADOPTED folder or on a stack with a Space,
	// before anything asks whether there is something to deploy: a folder whose
	// code writes or runs outside its stack's feature (or Space) is refused
	// whether or not it changed — a web edit pulled into the folder that writes
	// outside would otherwise deploy green for ever behind the live-first
	// shortcut below. Such a folder validates whatever --no-validate says: the
	// same answer carries the server's writeTargets, and a gate a flag could
	// skip would not be one.
	gate := f.gateApplies()
	var validated *api.ValidateResult
	if gate {
		var posted []api.ValidateFile
		if posted, validated, err = validateWorkflowCandidate(ctx, client, f, existing, featureID, local, opts.Validate); err != nil {
			return nil, err
		}
		// FIRST, before any finding: a write outside this stack's feature is
		// the refusal that matters most, and it must not hide behind a finding
		// about the same line.
		if err := gateWorkflowCandidate(ctx, client, f, posted, validated); err != nil {
			return nil, err
		}
	}

	// The committed anchor, read at most once: both drift guards below ask it
	// about the same live row.
	readHead := sync.OnceValue(func() headAgreement {
		return readHeadAgreement(ctx, workflowHeadReader(client), f, existing.Workflow.ID, existing.AnchoredDraft(), existing.Row() == nil)
	})

	// 2e. `sync apply` only: does the LIVE row already hold this folder? Then
	// there is nothing to deploy, and the push ends here having written nothing
	// — before the validate (a candidate save that is not going to happen) and
	// before the checkout that would leave a draft identical to live behind.
	var liveFiles map[string]string
	if opts.LiveFirst {
		done, read, raw, err := pushNothingLiveHolds(ctx, client, f, existing, local, result)
		if done {
			return result, err
		}
		if err != nil {
			return nil, err
		}
		liveFiles = read
		// The drift guard, BEFORE the checkout, when the checkout would only
		// copy the live row just read: the same answer the guard gives the
		// copy, without opening a draft only to withdraw it.
		if opts.Apply && existing.Row() == nil && raw != nil && f.State.For(f.Baseline()) != nil && !opts.Force {
			if _, err := checkDrift(f, existing.Workflow, read, hashFiles(f.baselineCodec(), raw), local, false, readHead(),
				driftAsk{apply: true}); err != nil {
				return nil, err
			}
		}
	}

	// 3. Validate, so a binding error names the file that contains it rather
	// than whichever file the sync happened to be writing. An adopted folder
	// already did, for the gate.
	if opts.Validate {
		if validated == nil {
			if _, validated, err = validateWorkflowCandidate(ctx, client, f, existing, featureID, local, true); err != nil {
				return nil, err
			}
		}
		verdict := judgeValidation(validated, false, nil)
		result.Findings = validated.Findings
		result.DroppedBindings = verdict.dropped
		result.DroppedBindingsAllowed = opts.AllowDroppedBindings
		if verdict.refusal != "" {
			result.Error = verdict.refusal
			return result, fmt.Errorf("%s", result.Error)
		}
		printPushFindingLines(os.Stderr, validated.Findings)
	}

	// 4. Resolve the row to write to — the first step that changes anything.
	// Whether that is a CREATE is a local decision (see sync_decision.go), so it
	// is taken there rather than re-read off the inspection: the two agree by
	// construction — inspectTarget answers a nil Workflow exactly when the
	// binding names none — and a tree-wide apply must decide it without having
	// inspected anything.
	//
	// Recorded BEFORE the resolution, because the resolution is what destroys the
	// answer: a checkout makes "there is a draft" true whether or not it was true
	// a moment ago. See pushResult.DraftPreexisted.
	result.DraftPreexisted = existing.Row() != nil
	target, err := resolvePushTarget(ctx, client, f, featureID, workflowApplyDecision(f), existing, result)
	if err != nil {
		return nil, err
	}
	result.RuntimePinned = pinned && result.Created
	result.DraftID = target.ID
	// Recorded here rather than at the end, so every success path reports the
	// same link — including the up-to-date one, which returns before the
	// closing re-read. Both describe one row, and a row's page cannot move.
	result.URL = target.URL
	// Every refusal from here to the first write goes through refuseUnwritten:
	// under LiveFirst, a draft THIS push checked out is discarded rather than
	// left behind. See discardUnwrittenCheckout.
	//
	// ownCheckout is asked at the refusal, not here: DraftPreexisted comes from
	// the inspection, and the checkout is get-or-create, so a draft the same user
	// opened in between comes back looking like this run's. What settles it is
	// that the draft still holds what live held when the push read it
	// (draftCopiesLive) — a draft with anybody's work in it is never discarded.
	var draftFiles map[string]string
	ownCheckout := func() bool {
		return opts.LiveFirst && !result.Created && !result.DraftPreexisted &&
			workflowDraftCopiesLive(existing.Workflow, target, liveFiles, draftFiles)
	}
	refuseUnwritten := func(err error) (*pushResult, error) {
		return nil, discardUnwrittenCheckout(ctx, ownCheckout(), target.ID, "wf", client.DiscardWorkflowDraft, err)
	}
	if target.SubmittedForReviewAt != nil {
		result.DraftUnderReview = true
		fmt.Fprintf(os.Stderr, "  Warning: draft %s has already been submitted for review — this push changes what the admin is reviewing.\n",
			target.ID)
	}

	// 5. Read what the row holds. ALWAYS, including for a workflow this push
	// just created: creating a workflow SEEDS a starter file at the entrypoint
	// inside the same transaction, so "just created" does not mean "empty". A
	// push that skipped this read and then failed on the entrypoint's own PUT
	// would record a baseline of zero files against a row holding that seed —
	// and the retry would read the seed as somebody else's drift and demand
	// --force for a workflow the CLI made seconds earlier.
	files, err := client.ListWorkflowFiles(ctx, target.ID)
	if err != nil {
		return refuseUnwritten(fmt.Errorf("read files of %s: %w", target.ID, err))
	}
	remoteFiles := contentByPath(f.Codec, files)
	draftFiles = remoteFiles

	// The drift GUARD is what a fresh create skips, and only that: nothing on
	// the server is older than this push, so there is nothing anyone could have
	// changed underneath it.
	baselineClean := false
	preconditions := filePreconditions{}
	head := headAgreement{}
	verdict := driftVerdict{}
	// writeTitle is the title leg's answer; a push that CREATED the row sent the
	// title in the create and has nothing to decide.
	writeTitle := true
	if !result.Created {
		// A push that CREATED the row anchors it in resolvePushTarget, in the
		// same write that records the binding.
		head = readHead()
		verdict, err = checkDrift(f, target, remoteFiles, hashFiles(f.baselineCodec(), files), local, opts.Force, head,
			driftAsk{draft: result.DraftPreexisted, apply: opts.Apply})
		if err != nil {
			return refuseUnwritten(beyondDraftOpen(f, existing.Workflow, err))
		}
		baselineClean = verdict.BaselineClean
		// The TITLE's own leg (name_attr.go's titleLeg), against the committed
		// applied title as well as the local baseline: metadataDriftOf above
		// checks it only against a LOCAL baseline, so a fresh checkout wrote the
		// title blind and reverted a rename made in the web app.
		var liveRow *titledRow
		if existing.Workflow != nil {
			liveRow = &titledRow{ID: existing.Workflow.ID, Title: existing.Workflow.Title, RetitledInPlace: true}
		}
		// The head anchor can NEVER vouch for a workflow's title: a live
		// workflow in a private feature is retitled IN PLACE (rworkflow.Update),
		// which files no version, so the head does not move — and for the same
		// reason the live row is held to the title leg even while this folder's
		// own rename is staged (RetitledInPlace).
		if writeTitle, err = titleLeg(f, "workflow", liveRow, titledRow{ID: target.ID, Title: target.Title}, false, opts.Force); err != nil {
			return refuseUnwritten(err)
		}
		// Server-side preconditions are armed EXACTLY where the drift guard
		// vouched for the baseline, and suppressed everywhere it was bypassed.
		// See filePreconditions for why that equivalence is the whole rule.
		if !verdict.Bypassed {
			stored := make(map[string]string, len(files))
			for _, file := range files {
				stored[file.Path] = storedContent(file)
			}
			preconditions = filePreconditions{Armed: true, Hashes: verdict.Preconditions}.onTheWire(stored, f.Codec, f.baselineCodec())
		}
	}

	// landed tracks what the baseline may honestly claim as the sync proceeds,
	// so a push that stops half way can still record an accurate one. stop is
	// the single exit for every failure after this point: whatever went wrong,
	// the baseline has to describe what DID land. Leaving it stale would make
	// the author's own half-finished push read as someone else's drift on the
	// next attempt — refusing the retry that fixes it, which is the opposite of
	// what the drift guard is for.
	//
	// It starts as what is ALREADY acknowledged rather than as the whole remote
	// (see acknowledgedRemote): a --force push that stops must not hand the
	// retry a baseline containing the very content it was forcing past.
	noteNotTakenIn(verdict.NotTakenIn)
	landed := acknowledgedRemote(f.State.For(f.Baseline()), remoteFiles, local, result.Created || verdict.StoodIn)
	// The declared calendar is the one metadata field a 2xx does not confirm, so
	// there is a window in which the row's zone is UNKNOWN to us: the patch was
	// accepted, the read-back that would tell us what landed failed. `target`
	// still holds the PRE-patch value there (applyPatch deliberately does not
	// touch the zone), and recording that as the baseline would arm the
	// third-party-change guard against our own successful patch — the next push
	// would refuse, naming a colleague who did nothing.
	//
	// So the baseline records NOTHING for the zone in that window, which is what
	// the read-back's warning already tells the author: a nil zone reads as "not
	// part of this baseline" everywhere (metadataDriftOf and baselineDescribes
	// both skip it), so the next push simply tries again.
	zoneUnconfirmed := false
	// metadataLanded: the metadata patch was accepted, so the draft no longer
	// holds only a copy of live even when no file was written.
	metadataLanded := false
	stop := func(err error) (*pushResult, error) {
		// A stop before anything landed — the server refused the push's first
		// write — is still a refusal before the first write: the draft holds
		// only the copy of live the checkout made, and an apply discards it as
		// refuseUnwritten does (there is then no row to record a baseline for).
		// Not after a timeout: a write whose deadline was ours may still have
		// committed, so the draft and the baseline describing it are kept.
		if len(result.Pushed) == 0 && len(result.Deleted) == 0 && !metadataLanded && !api.IsTimeout(err) && ownCheckout() {
			err = discardUnwrittenCheckout(ctx, true, target.ID, "wf", client.DiscardWorkflowDraft, err)
			result.Error = err.Error()
			return result, err
		}
		result.Error = err.Error()
		saveBaseline(f, target, landed, zoneUnconfirmed)
		return result, err
	}

	// 5b. Jars removed from the folder go before any write: the server holds a
	// workflow's jars to a total, and a renamed jar (a driver's version bump)
	// would otherwise be uploaded beside the one it replaces. A jar is never
	// the entrypoint, so the server never refuses its delete for that.
	warnings, err := deleteFiles(ctx, client, target.ID, local, remoteFiles, landed, preconditions, result, isJarPath)
	result.Warnings = appendDistinct(result.Warnings, warnings...)
	if err != nil {
		return stop(err)
	}

	// 6. Writes first, entrypoint leading: it is the file the server validates
	// the workflow's shape against, a half-finished sync still has a coherent
	// entrypoint — and the metadata patch below cannot name an entrypoint the
	// row holds no file for.
	warnings, err = putFiles(ctx, client, f.Codec, f.Root, target.ID, entrypoint, local, remoteFiles, landed, preconditions, result)
	result.Warnings = appendDistinct(result.Warnings, warnings...)
	if err != nil {
		return stop(err)
	}

	// 7. Then the metadata, BEFORE the deletions. An entrypoint RENAME only
	// works in this order: the new file has to exist on the row before the
	// server accepts the patch, and the row has to have stopped naming the old
	// file before it will let that one be deleted.
	patch := metadataPatch(f.Manifest, f.Codec, target)
	if !writeTitle {
		patch.Title = ""
	}
	// Read now, against the row as the push found it: a raise is decided by the
	// manifest and the server's runtime, neither of which steps 7 and 8 change.
	raise := runtimeRaise(f.Manifest, target)
	if !patch.Empty() {
		patchWarnings, err := client.UpdateWorkflow(ctx, target.ID, patch)
		if err != nil {
			return stop(fmt.Errorf("update %s: %w", describePatch(patch), err))
		}
		metadataLanded = true
		result.Warnings = appendDistinct(result.Warnings, patchWarnings...)
		// The row holds this now, and `target` is what a baseline recorded from
		// here on describes — including the one stop() writes if the deletions
		// below fail. Leaving it stale would record metadata the server stopped
		// holding a request ago, and the next push would read its own change
		// back as somebody else's.
		applyPatch(target, patch)
		// The declared calendar is the one field a 2xx does NOT confirm, so it
		// is the one field `target` learns from the server rather than from what
		// we sent — see confirmDeclaredZone.
		applied := patch
		if patch.ReportingTimezone != nil {
			landedZone, knownZone := confirmDeclaredZone(ctx, client, target, *patch.ReportingTimezone, result)
			if !landedZone {
				applied.ReportingTimezone = nil
			}
			// Only an unreadable row leaves the baseline without a zone. A server
			// that merely dropped the key told us what it holds, and recording
			// that is right.
			zoneUnconfirmed = !knownZone
		}
		// What the push CHANGED, for the success report. Built from the
		// confirmed patch, so an ignored zone is not reported as applied — and a
		// zone-only patch that was ignored leaves this empty and prints nothing.
		result.Metadata = describePatch(applied)
	}

	// 8. The text deletions.
	warnings, err = deleteFiles(ctx, client, target.ID, local, remoteFiles, landed, preconditions, result, func(path string) bool { return !isJarPath(path) })
	result.Warnings = appendDistinct(result.Warnings, warnings...)
	if err != nil {
		return stop(err)
	}

	// 8b. The runtime raise, alone and last: the server checks a raise to 3
	// against the file set the row holds when it arrives, so it goes once that
	// set is final — see runtimeRaise. A refusal stops the push with every file
	// it landed recorded (stop), and the baseline records no runtime, so the next
	// push sends the raise again and nothing else.
	if raise != 0 {
		runtimeBefore := target.RuntimeVersion
		raisePatch := api.WorkflowPatch{RuntimeVersion: raise}
		raiseWarnings, err := client.UpdateWorkflow(ctx, target.ID, raisePatch)
		if err != nil {
			return stop(fmt.Errorf("update %s: %w", describePatch(raisePatch), err))
		}
		result.Warnings = appendDistinct(result.Warnings, raiseWarnings...)
		result.RuntimeUpgradedFrom = runtimeBefore
		result.RuntimeVersion = raise
		target.RuntimeVersion = raise
		if result.Metadata != "" {
			result.Metadata += " and "
		}
		result.Metadata += describePatch(raisePatch)
	}

	// 9. A push that wrote nothing at all, against a baseline that already
	// described the server, has nothing to re-read. A runtime raise is a write
	// like any other: it takes the re-read below.
	if !result.Created && baselineClean && len(result.Pushed) == 0 && len(result.Deleted) == 0 && patch.Empty() && raise == 0 {
		result.UpToDate = true
		// It may still have something to RECORD: a push that had no files to
		// write can perfectly well have checked out a fresh draft on the way
		// here, and the baseline then names the row the files came from rather
		// than the one the next push will compare against. Written only when it
		// would actually change — a no-op push that re-stamped the baseline
		// would move its timestamp to describe a sync that never happened.
		if !baselineDescribes(f.State.For(f.Baseline()), target) {
			f.State.Set(f.Baseline(), baselineFromLocal(f.Codec, target, landed))
			if err := wfdir.SaveState(f.Root, f.State); err != nil {
				return result, err
			}
		}
		if err := anchorAfterPush(f, head, opts.Force); err != nil {
			return result, err
		}
		// An up-to-date push is refused for a dropped binding just like one that
		// wrote something. Nothing landed THIS time, but the workflow on the
		// server still carries the drop, and a CI job that went green on the
		// re-run of the deploy it just failed would be worse than useless.
		return result, refuseDroppedBindings(result)
	}

	// A re-read. The CLI does not read PUT :id's row: an older instance answers
	// only `{warnings}`, as this one does when its read-back fails, and a push
	// can write files without any PUT. The file writes above have re-derived the
	// row's bindings anyway, so the current row has to come from a fresh GET.
	updated, err := client.GetWorkflow(ctx, target.ID)
	if err != nil {
		return stop(fmt.Errorf("re-read %s after pushing: %w", target.ID, err))
	}
	bindings := bindingsOf(updated)
	result.Bindings = &bindings

	// 10. The new baseline is what we just pushed: the server now holds exactly
	// these bytes, and `updated` is the freshest thing we know about the row.
	f.State.Set(f.Baseline(), baselineFromLocal(f.Codec, updated, local))
	if err := wfdir.SaveState(f.Root, f.State); err != nil {
		return result, err
	}
	if err := anchorAfterPush(f, head, opts.Force); err != nil {
		return result, err
	}
	return result, refuseDroppedBindings(result)
}

// validateWorkflowCandidate posts the folder as this push would make it true to
// POST /workflow/validate, and answers the files it posted (the WHOLE folder,
// in wire form — the row's output bindings derive from every file, and the
// write gate must see every write and run edge the published code will make)
// and the verdict. asked reports whether the author asked for the check (not
// --no-validate): when only the gate asked, a failure carries no advice to skip
// a check there is no way to skip.
func validateWorkflowCandidate(ctx context.Context, client *api.Client, f *folder, existing existingTarget, featureID string, local map[string]string, asked bool) ([]api.ValidateFile, *api.ValidateResult, error) {
	// The set this push is about to MAKE TRUE, not the one the row holds now: a
	// managed folder patches its declaration in step 5, so validating the row's
	// would check something this push is about to overwrite — and would never
	// check a newly declared select parameter's optionsQuery markers at all. An
	// unmanaged folder keeps borrowing the row's, which is still the set that
	// will be in force after it pushes.
	validateParams := existing.Parameters()
	if f.Manifest.ManagesParameters() {
		validateParams = f.wireParameters()
	}
	workflowID := ""
	if existing.Workflow != nil {
		workflowID = existing.Workflow.ID
	}
	runtime, err := validateRuntime(ctx, client, f, existing.Workflow)
	if err != nil {
		return nil, nil, err
	}
	in := workflowGateInput(f, featureID, local, validateParams, runtime, workflowID)
	validated, err := client.ValidateWorkflowFiles(ctx, in)
	if err == nil {
		return in.Files, validated, nil
	}
	// No verdict on the folder, so neither feature advice nor --no-validate
	// would help.
	if _, refused := asSpaceEntry(err); refused {
		return nil, nil, err
	}
	if workflowNotFound(err, in) {
		return nil, nil, workflowGone(f)
	}
	if r := workflowMovedOut(ctx, f, err, in); r != nil {
		return nil, nil, r
	}
	// The feature this folder names is not one this credential can use.
	// Reported HERE and not only at create, because validate runs FIRST on the
	// default push — so this is the message a foreign feature id actually
	// produces — and without the special case it arrives as "no rows (HTTP
	// 400) (use --no-validate to skip this check)" on an older backend and "not
	// found (HTTP 404) ..." on a current one — either way advising the reader
	// to skip a check that would fail identically one step later at create.
	if message, ok := explainFeatureUnreachable(err, featureID, f.Resolved); ok {
		return nil, nil, fmt.Errorf("%s\n  %s", message, f.featureFixAdvice())
	}
	if !asked {
		// The gate's own request: there is no check to skip, so no advice to
		// skip it.
		return nil, nil, fmt.Errorf("check where this folder writes before pushing (POST /workflow/validate): %w — nothing was pushed", err)
	}
	// The instance never delivered a verdict. Nothing has been written —
	// validate runs before every write on this path — so the honest report is
	// that the push did not start, not that the folder is wrong. The
	// --no-validate advice is deliberately absent: skipping the check on an
	// instance that did not answer would push files nobody has checked, which
	// is the opposite of what this calls for. "Did not answer" and not "is
	// down", here and in the message: all the CLI saw was silence, and a 5xx
	// from a healthy instance behind a broken dependency looks exactly the same
	// from this side.
	if api.Unanswered(err) {
		return nil, nil, fmt.Errorf(
			"validate before pushing: the instance did not answer (%w) — nothing was pushed, "+
				"and this is not a verdict on your files. Try again in a moment.", err)
	}
	return nil, nil, fmt.Errorf("validate before pushing: %w (use --no-validate to skip this check)", err)
}

// pushNothingLiveHolds is runPush's LiveFirst leg: when the binding names a
// LIVE workflow that already holds this folder, it re-takes the two anchors and
// reports the push up to date, having sent nothing but reads. It answers false
// — and touches nothing — for everything else: an unbound folder, a parentless
// draft (there is no live row; the draft IS the workflow, and it awaits its
// publish), and a live row that differs, which goes on to the ordinary push and
// its drift guard.
//
// Asked whether or not a draft is open, deliberately. A draft that is open over
// a live row already holding the folder is the author's own (`wf push` is the
// classic check-out, and leaves one), or a web edit in progress: either way it
// is not this deploy's to write to or to publish, and live is already what the
// repository says. Asking only when no draft is open would send exactly that
// draft to applyFolder as "pre-existed and up to date" — and committing it
// mints an empty version.
//
// LIVE EQUALS DESIRED is never drift (live_equals_desired.go), so no drift guard
// runs here: there is nothing of anybody's to overwrite. The anchors are what
// that rule says to do instead — the applied title becomes the live one, and
// the head pointer moves onto the live version, which is honest because the
// folder holds exactly that version's content. The local sync baseline is left
// alone: it describes the DRAFT a push writes to, and none was written.
//
// liveFiles is the live row's listing it read (nil when it read none), which the
// push keeps to tell a draft it checked out from one somebody else opened — see
// discardUnwrittenCheckout.
//
// raw is that listing as stored, for a drift guard asked before the checkout.
func pushNothingLiveHolds(ctx context.Context, client *api.Client, f *folder, existing existingTarget, local map[string]string, result *pushResult) (done bool, liveFiles map[string]string, raw []api.WorkflowFile, err error) {
	live := existing.Workflow
	if live == nil {
		return false, nil, nil, nil
	}
	done, liveFiles, err = nothingLiveHolds(ctx, f, liveDraftKindRow{ID: live.ID, Lifecycle: live.Lifecycle, Title: live.Title},
		func(ctx context.Context) (map[string]string, error) {
			files, err := client.ListWorkflowFiles(ctx, live.ID)
			raw = files
			return contentByPath(f.Codec, files), err
		},
		func(liveFiles map[string]string) bool { return workflowRowHoldsFolder(f, live, liveFiles, local) },
		workflowHeadReader(client))
	if done {
		result.UpToDate, result.URL = true, live.URL
	}
	return done, liveFiles, raw, err
}

// liveDraftKindRow is what nothingLiveHolds reads off a draft kind's live row.
type liveDraftKindRow struct {
	ID, Lifecycle, Title string
}

// nothingLiveHolds is the LiveFirst leg the three draft kinds share — the
// workflow's (pushNothingLiveHolds, whose comment carries the reasoning), the
// data app's and the module's: read the LIVE row's files, ask the kind's own
// parity function whether a push would write anything, and when it would not,
// re-take the applied-title and head-version anchors and answer done. listFiles
// answers the live row's files in the folder's disk form; holds is the kind's
// *RowHoldsFolder over them. liveFiles is the listing read (nil when none was),
// which the push keeps to tell a draft it checked out from one somebody else
// opened.
func nothingLiveHolds(ctx context.Context, f *folder, live liveDraftKindRow,
	listFiles func(ctx context.Context) (map[string]string, error),
	holds func(liveFiles map[string]string) bool, head headReader) (done bool, liveFiles map[string]string, err error) {
	if live.Lifecycle != api.LifecycleLive {
		return false, nil, nil
	}
	liveFiles, err = listFiles(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("read files of %s: %w", live.ID, err)
	}
	if !holds(liveFiles) {
		return false, liveFiles, nil
	}
	if f.Manifest.Title != "" {
		recordAppliedTitle(f, live.Title)
	}
	agreement := readHeadAgreement(ctx, head, f, live.ID, true, false)
	return true, liveFiles, anchorAfterPush(f, agreement, false)
}

// discardUnwrittenCheckout is what `sync apply` does with a draft its push
// checked out and then refused to write to: it discards it, so the refusal
// leaves nothing behind on the server. runPush and runAppPush route every
// refusal between resolving their target and their first write through it.
//
// Why the draft has to go: the push resolves its target BEFORE its drift guard
// runs, so a refused apply — a colleague's web publish the repository does not
// hold, say — had checked out a copy of live. Left standing, that copy is a
// draft every LATER fresh-checkout apply finds already open: AnchoredDraft is
// false whenever one pre-exists, so the committed head anchor cannot vouch, and
// the folder is refused ("you already have a draft … run discard") long after
// the author has absorbed the change, until somebody discards it by hand.
//
// `own` is the whole safety argument, and the callers compute it the same way:
// LiveFirst for a workflow (a single-folder `wf push` keeps its draft; a data
// app's push never does),
// not a create (a created row's draft IS the resource, and discarding it is
// a delete), not DraftPreexisted (a draft that was already open is the
// author's or a colleague's work, never this run's to throw away), and the
// draft still holding exactly what live held when the push read it
// (workflowDraftCopiesLive, appDraftCopiesLive). The last is what makes the
// second airtight: DraftPreexisted is read at inspection, and the checkout is
// get-or-create, so a draft the same user opened between the two comes back
// from the checkout as if this run had made it. The callers stand before the
// first write of any kind, or at a stop where the server refused every write
// the push had sent (nothing pushed, deleted or patched).
//
// A discard that fails leaves the refusal as THE error, with the leftover draft
// named beside it — the refusal is what the reader has to act on first.
func discardUnwrittenCheckout(ctx context.Context, own bool, draftID, tool string,
	discard func(context.Context, string) error, refusal error) error {
	if !own || draftID == "" {
		return refusal
	}
	if err := discard(ctx, draftID); err != nil {
		return fmt.Errorf("%w\n  The draft %s this run checked out could not be discarded (%v) — run `ronja %s discard` before the next apply, which would otherwise find it open and refuse",
			refusal, draftID, err, tool)
	}
	return refusal
}

// workflowDraftCopiesLive reports that a draft holds what the live row held when
// the push read it: the same files, title, entrypoint and settings — what a checkout
// copies and what an edit made in the web app or by a second job would change.
// False whenever either listing is missing, so a draft nobody could compare is
// kept.
func workflowDraftCopiesLive(live, draft *api.Workflow, liveFiles, draftFiles map[string]string) bool {
	if live == nil || draft == nil || liveFiles == nil || draftFiles == nil {
		return false
	}
	return filesAgree(liveFiles, draftFiles) && draft.Title == live.Title && draft.Entrypoint == live.Entrypoint &&
		draft.Description == live.Description && draft.UseDedicatedCompute == live.UseDedicatedCompute
}

// workflowRowHoldsFolder reports that a push of this folder onto `row` — or
// onto a fresh checkout of it, which copies its files and metadata — would
// write NOTHING. It is runPush's own write rule, read off the same functions
// rather than restated:
//
//   - files: putFiles skips a path whose remote bytes equal the local ones and
//     deleteFiles removes a remote path the folder lacks, so neither writes
//     exactly when the two sets agree (filesAgree);
//   - metadata: the patch metadataPatch builds — title, entrypoint, declared
//     parameters, declared calendar — with the title dropped where titleLeg
//     would not write it (it compares trimmed; the patch does not);
//   - the runtime raise, which is its own request (runtimeRaise) and so is
//     asked separately: metadataPatch no longer carries it.
//
// ⚠️ PARITY IS THE WHOLE CONTRACT. A row this calls different, while the push
// then writes nothing to a checkout of it, leaves a draft identical to live
// behind — and the NEXT apply finds that draft pre-existing and up to date and
// publishes it, an empty version (see applyFolder). Anything the push learns to
// write has to be added here in the same change.
func workflowRowHoldsFolder(f *folder, row *api.Workflow, remote, local map[string]string) bool {
	if !filesAgree(remote, local) {
		return false
	}
	patch := metadataPatch(f.Manifest, f.Codec, row)
	if f.Manifest.Title != "" && sameName(row.Title, f.Manifest.Title) {
		patch.Title = ""
	}
	return patch.Empty() && runtimeRaise(f.Manifest, row) == 0
}

// droppedBindings names the bindings the validate pass says this candidate's
// SAVE will filter out rather than refuse — today only unreachable secrets,
// which are the server's soft tier.
//
// Read off the finding CODE, never the prose: see api.FindingSecretDropped.
//
// The SEVERITY stays a warning and is not this function's business. Warning is
// the right tier for a person who is about to create the secret and can see the
// line go by; what was wrong is the EXIT CODE, which is the only thing CI reads
// — a workflow that fails at run time shipped, and the deploy reported success.
func droppedBindings(findings []api.ValidateFinding) []string {
	var out []string
	for _, f := range findings {
		if f.Code != api.FindingSecretDropped {
			continue
		}
		// Path first, the way printFindings groups them: the marker is in a
		// file, and "which file" is the first thing anyone needs.
		out = append(out, fmt.Sprintf("%s — %s", f.Path, f.Message))
	}
	return out
}

// validationVerdict is the deploy's verdict on a workflow folder's validation:
// refusal stops the push before its first write, and dropped are the bindings
// it lands without and then refuses (refuseDroppedBindings). admitted are the
// errors a proposal lets through (judgeValidation).
type validationVerdict struct {
	refusal  string
	dropped  []string
	admitted []api.ValidateFinding
}

// judgeValidation is that verdict, which the push's step 3 and the dry run
// both take. atPropose admits what the list being planned may resolve
// (admittedAtPropose); pending are the folder's aliases this run creates
// first.
func judgeValidation(v *api.ValidateResult, atPropose bool, pending []addressPending) validationVerdict {
	out := validationVerdict{dropped: droppedBindings(v.Findings)}
	var refused []string
	for _, f := range v.Errors() {
		if atPropose && admittedAtPropose(f, pending) {
			out.admitted = append(out.admitted, f)
			continue
		}
		refused = append(refused, fmt.Sprintf("%s: %s", findingPath(f), f.Message))
	}
	if n := len(refused); n > 0 {
		if n > 3 {
			refused = append(refused[:3], fmt.Sprintf("and %d more", n-3))
		}
		out.refusal = fmt.Sprintf("%d %s — %s — nothing was saved", n, plural(n, "error"), strings.Join(refused, "; "))
	}
	return out
}

// admittedAtPropose reports an error the list being planned may clear: an
// unresolved_* marker naming its row by something other than an id, which the
// list may create, or a malformed_marker naming an alias pending in this run,
// which the deploy rewrites to the id of the row it creates first. The server
// calls an alias in an id-only family (module, workflow, agent…) malformed,
// not unresolved. Any other non-id stays refused: no list makes a typo
// resolve, and the deploy rewrites only the aliases it resolves. A marker that
// does not scan names nothing this can vouch for.
func admittedAtPropose(f api.ValidateFinding, pending []addressPending) bool {
	found := markers.Scan(f.Marker)
	if len(found) == 0 {
		return false
	}
	o := found[0]
	switch {
	case strings.HasPrefix(f.Code, "unresolved_"):
		return !markers.IsResourceID(o.Family.Kind, o.Arg)
	case f.Code == "malformed_marker":
		return slices.ContainsFunc(pending, func(p addressPending) bool { return p.Kind == o.Family.Kind && p.Alias == o.Arg })
	}
	return false
}

// refuseDroppedBindings is the non-zero exit a landed-but-broken push owes its
// caller, or nil when there is nothing to refuse.
//
// The push is NOT undone. The files are written, the report above says so, and
// this is the exit code alone: the workflow exists, it is simply not the
// workflow the author described, and no CLI can put back a binding the server
// declined to store.
func refuseDroppedBindings(r *pushResult) error {
	if len(r.DroppedBindings) == 0 || r.DroppedBindingsAllowed {
		return nil
	}
	return fmt.Errorf("%d binding(s) were DROPPED — the workflow is saved, and runs that touch them will fail. Make them reachable and push again, or push --allow-dropped-bindings to accept that",
		len(r.DroppedBindings))
}

// acknowledgedRemote seeds the map that becomes the baseline if this push stops
// part-way, with only what the folder may honestly claim: a remote file whose
// hash matches the recorded baseline (we already knew about it), or one whose
// content is exactly what the folder holds (a write of identical bytes takes
// nothing from anyone).
//
// Everything else is somebody's unacknowledged change. Recording that as the
// baseline DISARMS the drift guard, which is how a failed --force used to hand
// the retry a silent overwrite: seeded with the whole remote, a stop() wrote the
// colleague's bytes into the baseline, and the retry without --force then saw
// nothing to refuse.
//
// A push that CREATED the workflow is the exception, and a load-bearing one: the
// server seeds a starter file at the entrypoint inside the create transaction,
// so "just created" does not mean "empty" — and that seed is nobody else's
// content. A first push whose entrypoint PUT fails has to record it, or the
// retry reads the server's own starter as drift and demands --force for a
// workflow the CLI made seconds earlier. A push the live listing stood in for
// (driftVerdict.StoodIn) is the other: what it did not write yet is no more
// anybody else's than the seed, and the retry, on the draft this push opened,
// is held to the record this writes.
func acknowledgedRemote(baseline *wfdir.InstanceState, remote, local map[string]string, whole bool) map[string]string {
	out := make(map[string]string, len(remote))
	if whole {
		for path, content := range remote {
			out[path] = content
		}
		return out
	}
	known := baseline.Hashes()
	for path, content := range remote {
		if hash, ok := known[path]; ok && hash == contentHash(content) {
			out[path] = content
			continue
		}
		if mine, ok := local[path]; ok && mine == content {
			out[path] = content
		}
	}
	return out
}

// acknowledgeIntendedWrite is that same rule seen from the other end — after a
// write whose outcome is unknown — and it is the ONE definition of it that both
// sync loops call.
//
// A reconciling read answers with the server's CURRENT content, which is not the
// question that was asked. Under --force those bytes are precisely the
// colleague's change this push was forcing past: recorded as acknowledged, they
// disarm the drift guard, and the next plain push overwrites that change in
// silence. So only what the write was TRYING to leave behind may ever be
// recorded, and whatever else the server answers with settles the opposite way —
// the write missed.
//
// Shared rather than written once per loop because the two reconcilers
// legitimately differ in their TRIGGER (see reconcileTimedOutPut) and must never
// differ in this.
//
// Reports whether the write landed.
func acknowledgeIntendedWrite(landed map[string]string, path, want, onServer string) bool {
	if want != onServer {
		return false
	}
	landed[path] = onServer
	return true
}

// describePatch names what a failed metadata patch was trying to change, so the
// error reads "update the entrypoint to ..." rather than "update".
func describePatch(patch api.WorkflowPatch) string {
	var parts []string
	if patch.Title != "" {
		parts = append(parts, "the title")
	}
	if patch.Entrypoint != "" {
		parts = append(parts, fmt.Sprintf("the entrypoint to %q", patch.Entrypoint))
	}
	if patch.Parameters != nil {
		parts = append(parts, fmt.Sprintf("the parameters to %s", describeParameters(*patch.Parameters)))
	}
	if patch.ReportingTimezone != nil {
		parts = append(parts, fmt.Sprintf("the reporting timezone to %q", effectiveDeclaredZone(*patch.ReportingTimezone)))
	}
	if patch.PipPackages != nil {
		parts = append(parts, fmt.Sprintf("the Python packages to %s", describePipPackages(*patch.PipPackages)))
	}
	if patch.Description != nil {
		parts = append(parts, "the description")
	}
	if patch.UseDedicatedCompute != nil {
		parts = append(parts, fmt.Sprintf("dedicated compute to %s", onOff(*patch.UseDedicatedCompute)))
	}
	if patch.RuntimeVersion != 0 {
		if label, _ := runtimeInfo(patch.RuntimeVersion); label != "" {
			parts = append(parts, fmt.Sprintf("the runtime to %d (%s)", patch.RuntimeVersion, label))
		} else {
			parts = append(parts, fmt.Sprintf("the runtime to %d", patch.RuntimeVersion))
		}
	}
	return strings.Join(parts, " and ")
}

// saveBaseline records what a stopping push may honestly claim: it runs on the
// partial-push path, where the push has already failed and a second failure must
// not replace the first in the report. zoneUnconfirmed drops the declared
// calendar from the record — see the comment on the caller: `source` carries the
// pre-patch zone in that case, and writing it would make the next push read our
// own change back as somebody else's.
func saveBaseline(f *folder, source *api.Workflow, files map[string]string, zoneUnconfirmed bool) {
	inst := baselineFromLocal(f.Codec, source, files)
	if zoneUnconfirmed {
		inst.ReportingTimezone = nil
	}
	f.State.Set(f.Baseline(), inst)
	if err := wfdir.SaveState(f.Root, f.State); err != nil {
		fmt.Fprintf(os.Stderr, "  Note: could not record what was pushed in the local baseline (%v).\n", err)
	}
}

// existingTarget is what the server already holds for a folder's binding: the
// row the binding names, plus the caller's own edit draft of it when that row
// is live and they have one.
//
// It exists so the READS a push needs — which row, which draft, which
// parameters — happen once, before the validate gate, and the WRITES
// (create, checkout) stay behind it.
type existingTarget struct {
	// Workflow is the row the binding names: nil for an unbound folder, and
	// itself a parentless draft when the workflow has never been published.
	Workflow *api.Workflow
	// Draft is the caller's own edit draft of a LIVE Workflow, nil when they
	// have none (or when Workflow is already a draft).
	Draft *api.Workflow
}

// Row returns the row a push would write to without creating anything, or nil
// when a create or a checkout is still needed.
func (e existingTarget) Row() *api.Workflow {
	if e.Draft != nil {
		return e.Draft
	}
	if e.Workflow != nil && e.Workflow.Lifecycle == api.LifecycleDraft {
		return e.Workflow
	}
	return nil
}

// AnchoredDraft reports that the row a push writes to is one the committed head
// anchor can speak for — see headAgreement.AnchoredDraft, which documents the
// two qualifying shapes and the one they exclude.
//
// The parentless leg is not a relaxation of the guard, it is the guard applied
// to the right row. A workflow that has never been published has no live version
// to protect: the draft IS the workflow, this folder created it, and refusing
// its own fresh checkout left the author a message whose remedy — `wf discard` —
// is refused on a parentless draft and routed to a flag that DELETES the
// workflow. The push still runs under per-file preconditions built from the
// listing it just read, so a concurrent editor is refused with a 409 rather than
// overwritten.
func (e existingTarget) AnchoredDraft() bool {
	row := e.Row()
	if row == nil {
		return true
	}
	return row.ParentWorkflowID == ""
}

// Parameters are the target's PERSISTED parameters — what a save is checked
// against alongside the files, and what a validate that omitted them would miss
// (a stale parameters[N].optionsQuery naming a deleted table validates clean and
// then refuses the first file write).
//
// The draft's win when there is one: it is the row the push writes to. A folder
// with no row on this instance yet reports none, which is the honest answer.
func (e existingTarget) Parameters() []api.WorkflowParameter {
	if row := e.Row(); row != nil {
		return row.Parameters
	}
	if e.Workflow != nil {
		return e.Workflow.Parameters
	}
	return nil
}

// workflowGone is the refusal of a folder whose bound workflow no longer
// exists, or that this credential lost access to.
func workflowGone(f *folder) error {
	return fmt.Errorf("workflow %s no longer exists on %s (or you lost access to it) — clone the workflow you meant into a fresh folder, or remove the binding from %s to start a new one",
		f.Binding.WorkflowID, f.Resolved.URL, wfdir.ManifestPath(f.Root))
}

// inspectTarget reads the binding's current state without changing anything.
//
// Every refusal a push makes about the row it was pointed at lives here, so
// they all happen before the first write — including before the workflow a
// first push would create.
func inspectTarget(ctx context.Context, client *api.Client, f *folder) (existingTarget, error) {
	if f.Binding.WorkflowID == "" {
		return existingTarget{}, nil
	}
	wf, err := client.GetWorkflow(ctx, f.Binding.WorkflowID)
	if err != nil {
		if api.StatusOf(err) == 404 {
			return existingTarget{}, workflowGone(f)
		}
		if refusal := f.placeOwnRow(ctx, markers.KindWorkflow, f.Binding.WorkflowID, "", err); refusal != nil {
			return existingTarget{}, refusal
		}
		return existingTarget{}, err
	}
	if err := f.placeOwnRow(ctx, markers.KindWorkflow, wf.ID, wf.FeatureID, nil); err != nil {
		return existingTarget{}, err
	}
	if err := refuseUnclonable(wf); err != nil {
		return existingTarget{}, err
	}
	if wf.Lifecycle == api.LifecycleDraft {
		// A parentless draft (created by an earlier first push, never
		// published) IS the draft — asking for one of it is not a thing.
		return existingTarget{Workflow: wf}, nil
	}
	draft, err := client.GetWorkflowDraft(ctx, wf.ID)
	if err != nil {
		return existingTarget{}, fmt.Errorf("check for your draft of %s: %w", wf.ID, err)
	}
	return existingTarget{Workflow: wf, Draft: draft}, nil
}

// resolvePushTarget decides which row the files go to, creating the workflow on
// a first push and checking out a draft when there is none. Everything it could
// refuse has already been refused by inspectTarget; what is left is the two
// writes.
//
// Never auto-creates a REPLACEMENT: a binding that names a workflow which has
// been deleted, archived or turned into a proposal is reported as broken. The
// alternative — quietly creating a second workflow — leaves the old one's
// consumers pointing at a row nobody edits any more.
func resolvePushTarget(ctx context.Context, client *api.Client, f *folder, featureID string, decision applyDecision, existing existingTarget, result *pushResult) (*api.Workflow, error) {
	if decision.Creates() {
		return createWorkflowRow(ctx, client, f, featureID, f.wireParameters(), result)
	}

	if row := existing.Row(); row != nil {
		return row, nil
	}
	draft, err := client.CheckoutWorkflow(ctx, existing.Workflow.ID)
	if err != nil {
		return nil, fmt.Errorf("check out a draft of %s: %w", existing.Workflow.ID, err)
	}
	return draft, nil
}

// createWorkflowRow CREATES the folder's workflow, with its claim, and records
// the binding before anything else happens. Its two callers are a first push
// (resolvePushTarget) and `sync apply`'s first pass, which creates every
// missing workflow before any code is written so a `{{ workflow }}` marker —
// a cycle included — always names a row that exists. The second
// passes no parameters: their select queries may read a table by an address
// this run has not resolved yet, and the push that follows writes them.
func createWorkflowRow(ctx context.Context, client *api.Client, f *folder, featureID string, params []api.WorkflowParameter, result *pushResult) (*api.Workflow, error) {
	// A first push is the one path here that WRITES a binding, so this is
	// where the organization has to be authoritative rather than adopted
	// from an entry that does not exist yet.
	//
	// Only when this folder is NOT bound here. A folder that declares a
	// stack (or carries a legacy entry) but has no row yet is creating and
	// bound at once, and it already names both the organization and the
	// stack the create belongs to — re-deriving them writes the new id into
	// a second, unnamed entry beside the stack. Same condition as
	// `pipeline push` and `app push`; see folder.bindNew.
	if !f.Bound {
		if _, err := f.bindNew(ctx); err != nil {
			return nil, err
		}
	}
	// A CREATE names its runtime, always (runPush, step 2c, pins it before
	// validate). Asked here too for `sync apply`'s first pass, which creates
	// without going through runPush: in memory, saved with the binding below.
	// The language gate likewise, or that pass would create a Python workflow
	// out of JavaScript source on an instance that predates js.
	if err := requireLanguageSupport(ctx, client, f); err != nil {
		return nil, err
	}
	pinned := false
	if f.Manifest.Runtime == 0 {
		runtime, err := createRuntimeFor(ctx, client, f)
		if err != nil {
			return nil, err
		}
		f.Manifest.Runtime, pinned = runtime, true
	}
	created, err := client.CreateWorkflow(ctx, api.CreateWorkflowInput{
		FeatureID:  featureID,
		Title:      f.Manifest.Title,
		Entrypoint: f.Manifest.Entrypoint,
		// Declared at creation rather than left to the metadata patch below:
		// the patch only fires when the manifest and the row disagree, and a
		// row created without them would disagree — this just saves the round
		// trip. Nil for an unmanaged folder, which creates none either way —
		// and for `sync apply`'s first pass, whose create carries nothing an
		// address could still be pending in (the push that follows patches
		// them).
		Parameters:  params,
		PipPackages: f.Manifest.DeclaredPipPackages(),
		// The runtime, stamped at create. This is the only request that can
		// pick it FREELY: afterwards it moves one way only, so a push to a
		// workflow that already exists sends the declared runtime as a
		// metadata patch when it is above the row's (reported as an upgrade),
		// and refuses the reverse before writing anything.
		//
		// Never zero here: a folder that declared nothing was pinned to the
		// instance's default above.
		RuntimeVersion: f.Manifest.Runtime,
		// Same round-trip saving for the declared calendar, but the value is
		// the EFFECTIVE one: create refuses an explicit "" outright (unlike
		// patch, where it is the reset), so a folder declaring the reset sends
		// the literal "UTC" here. Empty for an unmanaged folder, where
		// omitempty drops the key and the server stamps the organization
		// default.
		ReportingTimezone:   declaredZoneForCreate(f.Manifest),
		Language:            languageOnTheWire(f.Manifest),
		Description:         derefOr(f.Manifest.Description, ""),
		UseDedicatedCompute: derefOr(f.Manifest.UseDedicatedCompute, false),
		// The address this folder claims, in the create's own transaction —
		// nil (no key) for a folder with no id.
		Managed: f.managedClaim(""),
	})
	if err != nil {
		if _, adopted, refusal := f.adoptOnAddressClaimed(ctx, "", err); adopted {
			if refusal != nil {
				return nil, refusal
			}
			return nil, errAdoptedOnCreate
		}
		// Reachable on `--no-validate`, where nothing asked the server about
		// the feature until this write. With validation on the same failure
		// is caught above.
		if message, ok := explainFeatureUnreachable(err, featureID, f.Resolved); ok {
			return nil, fmt.Errorf("%s\n  %s", message, f.featureFixAdvice())
		}
		return nil, fmt.Errorf("create workflow in feature %s: %w", featureID, err)
	}
	// Recorded IMMEDIATELY, before any file is written: the workflow now
	// exists, and a push that died before saving the manifest would leave
	// an orphan the next push could not find and would create again.
	f.recordBinding(wfdir.Binding{WorkflowID: created.ID, FeatureID: featureID})
	// The created workflow holds the declared title, so it is the title this
	// folder agrees with — recorded in the same write as the binding.
	if f.Manifest.Title != "" {
		f.Lock.SetAppliedTitle(f.Stack, created.Title)
	}
	// A workflow that has just been created has never been versioned, and an
	// unversioned row IS its own head — the same fallback
	// api.HeadVersionID resolves, and the same one rworkflow's commit CAS
	// resolves. Recorded here rather than by a round trip, in the write that
	// records the binding it describes: they are one fact and a folder
	// holding half of it is a folder with an anchor pointing at nothing.
	f.setHeadVersion(created.ID)
	// The runtime is saved with the binding: it is the one the create sent
	// — the folder's own, or the instance's default pinned in memory — so the
	// committed folder states the runtime its workflow was created on,
	// whatever that instance's default becomes later.
	if err := f.saveFolder(); err != nil {
		return nil, fmt.Errorf("record the new workflow %s in %s: %w",
			created.ID, f.bindingFiles(), err)
	}
	result.Created = true
	result.WorkflowID = created.ID
	result.RuntimeVersion = f.Manifest.RuntimeVersion()
	result.RuntimePinned = pinned
	return created, nil
}

// driftVerdict is what the drift guard decided, and it carries two independent
// answers because two later steps need different halves of it.
type driftVerdict struct {
	// BaselineClean reports an EXISTING baseline that already described the
	// server exactly. Only that answer lets a push with nothing to write leave
	// the baseline alone: a forced push past real drift, or one with no
	// baseline at all, has a baseline to record even when it writes nothing.
	BaselineClean bool
	// Bypassed reports that this push is not to be held to the baseline —
	// --force, or the CLI's own half-finished first push. It is what
	// suppresses the server-side preconditions.
	//
	// --force sets it unconditionally, including when the baseline turned out
	// to be clean and nothing needed bypassing. The flag's meaning is
	// "overwrite the remote with what I have", and it does not become
	// conditional on what the drift check happened to see one request earlier:
	// a precondition armed on a clean baseline refuses precisely the mid-push
	// race --force exists to proceed past, with advice to run --force.
	Bypassed bool
	// HeadVouched reports that this push had NO local baseline and was let
	// through by the committed head-version anchor instead — a fresh checkout,
	// which is the case the anchor exists for.
	HeadVouched bool
	// Preconditions are the hashes the per-file compare-and-swap should assert,
	// and it is the guard that says which set rather than the caller: the two
	// have to be the same answer to the same question, which is the whole rule
	// on filePreconditions.
	//
	// Normally the local baseline's. On the HeadVouched path there is no
	// baseline, so it is the REMOTE listing this check just read — which is
	// legitimate there and nowhere else: the anchor established that those bytes
	// are the live row's, unchanged since this folder forked from it, so
	// asserting them is asserting agreement rather than asserting a guess. It is
	// also strictly stronger than what a fresh checkout had before, which was
	// --force and therefore no preconditions at all.
	Preconditions map[string]string
	// StoodIn reports that the live listing stood in for a private record
	// behind it (headAgreement.LiveIsRecorded): nothing live holds is anyone
	// else's change, so a push that stops part-way records all of it.
	StoodIn bool
	// NotTakenIn is, under StoodIn, the files the push puts this folder's
	// older copy back over (folder.notTakenIn).
	NotTakenIn []string
}

// checkDrift refuses a push that would overwrite server-side changes made since
// the last sync.
//
// The comparison is REMOTE vs BASELINE, not remote vs local: the question is
// whether anything moved underneath us, and a file the author edited locally is
// exactly what a push is for. It covers the row's METADATA as well as its files
// — the title and the entrypoint are pushed just as blindly as the code, and a
// colleague renaming the workflow in the web builder used to be reverted
// without a word.
//
// It is a check at ONE INSTANT — the moment the file list was read — which is
// why the writes that follow carry their own per-file preconditions: those
// close the window between this comparison and the byte that overwrites
// something, which nothing local can see.
// head is the committed anchor, and it is consulted in two places: the branch
// where there is no local baseline at all, and a baseline behind the live
// version the stack recorded (headAgreement.LiveIsRecorded).
// Everywhere else the baseline is a finer-grained answer to a question the
// anchor cannot address — the anchor is about the LIVE row, and a baseline is
// about the draft this push writes to.
//
// atBaseline is the remote hashed through the codec the baseline was taken
// under (baselineCodec), the only rendering the baseline can be compared with;
// remote is in the folder's current aliases, for every comparison with local.
func checkDrift(f *folder, target *api.Workflow, remote, atBaseline, local map[string]string, force bool, head headAgreement, ask driftAsk) (driftVerdict, error) {
	baseline := f.State.For(f.Baseline())
	remoteHashes := make(map[string]string, len(remote))
	for path, content := range remote {
		remoteHashes[path] = contentHash(content)
	}
	drift := wfdir.DiffHashes(atBaseline, baseline.Hashes())
	// A file that moved since the baseline TO WHAT THIS FOLDER HOLDS is not
	// drift: there is nothing of anybody else's to overwrite. See
	// live_equals_desired.go.
	//
	// Only against a BASELINE: with none, every remote file reads as added, and
	// excusing them here would walk a fresh checkout past the head anchor on its
	// files alone. That case has its own leg below, which asks the metadata too.
	excused := 0
	if baseline != nil {
		drift, excused = excuseAgreedFiles(drift, remote, local)
	}
	meta := metadataDriftOf(baseline, target, metadataPatch(f.Manifest, f.Codec, target))
	if !drift.Dirty() && len(meta) == 0 {
		// Bypassed still tracks --force here, even though nothing needed
		// bypassing: it is what suppresses the per-file preconditions, and
		// --force means "overwrite the remote with what I have" whether or not
		// the baseline happened to be clean when this check ran. Reporting
		// false would arm preconditions in exactly the window the flag exists
		// to override — a remote that moved AFTER this comparison read it —
		// and answer it with a 409 whose advice is to run --force, which is
		// what the caller just did.
		//
		// An EXCUSED file makes the baseline unclean — it no longer describes the
		// server — so the push records a fresh one rather than leaving it.
		return driftVerdict{BaselineClean: baseline != nil && excused == 0, Bypassed: force,
			Preconditions: baseline.Hashes()}, nil
	}
	if force {
		fmt.Fprintf(os.Stderr, "  Note: --force — overwriting %s that changed on the server since your last sync.\n",
			describeDrifted(drift, meta))
		return driftVerdict{Bypassed: true}, nil
	}
	if baseline != nil && head.LiveIsRecorded() {
		// The live row stands in for a record that is behind it: the writes
		// assert the listing, and the push records a fresh baseline.
		return driftVerdict{Preconditions: remoteHashes, StoodIn: true, NotTakenIn: f.notTakenIn(drift, local)}, nil
	}
	if baseline == nil && filesAgree(remote, local) && metadataPatch(f.Manifest, f.Codec, target).Empty() {
		// LIVE EQUALS DESIRED, with no baseline at all: the row already holds
		// this folder exactly, files and metadata, so a moved head or a missing
		// anchor has nothing to protect. This is the fresh checkout whose lock
		// fell behind a publish this repository made. Armed on the remote
		// listing, as the vouched path is, and anchorAfterPush re-anchors.
		noteLiveEqualsDesired(target.ID)
		return driftVerdict{HeadVouched: true, Preconditions: remoteHashes}, nil
	}
	if baseline == nil {
		// A first push that died between recording the binding and writing the
		// baseline leaves exactly this: bound, no baseline, and a row holding
		// nothing but the entrypoint file the CREATE seeded. Refusing it would
		// be refusing the CLI's own half-finished work with a message about
		// somebody else's — so it proceeds as the first push it is.
		//
		// Deliberately narrow: a parentless draft (never published, so nobody
		// else has ever had a reason to touch it) holding ONE file, at the
		// entrypoint. A colleague's folder from git names a live workflow, or a
		// draft with a file set someone actually built, and still refuses.
		if isUntouchedFirstPush(target, remote) {
			return driftVerdict{Bypassed: true}, nil
		}
		// THE FRESH-CHECKOUT PATH. `.ronja/` is git-ignored, so this is what CI
		// and every colleague's `git clone` looks like, and until the lock file
		// carried an anchor the only way through it was --force — which is also
		// the flag that disarms the per-file preconditions below. The committed
		// head pointer replaces that with an actual answer.
		// See BL-3370.
		if head.Vouches() {
			noteHeadAnchored(target.ID, head.Current)
			// Armed on the REMOTE listing rather than bypassed: see
			// driftVerdict.Preconditions. This is the one place they differ, and
			// it makes a CI push safer than the --force it replaces rather than
			// merely quieter.
			return driftVerdict{HeadVouched: true, Preconditions: remoteHashes}, nil
		}
		if head.Moved() {
			return driftVerdict{}, refuseHeadMoved("workflow", f.Binding.WorkflowID, head,
				"`ronja wf clone "+f.Binding.WorkflowID+"`", f.pullHint("  "))
		}
		// The anchor agreed about the LIVE row and still could not vouch, which
		// leaves exactly one cause: an EDIT SHADOW over the live row was already
		// open when this push started. It may hold an edit made in the web
		// builder that nothing here has ever seen, so the anchor says nothing
		// about it — but naming it is the difference between an actionable
		// refusal and a puzzling one, and the remedy is a command rather than a
		// flag.
		//
		// ⚠️ Reachable ONLY for a draft forked from a live workflow, and that is
		// what makes `wf discard` a safe thing to suggest: a PARENTLESS draft
		// vouches (existingTarget.AnchoredDraft) and never arrives here, which
		// matters because `wf discard` REFUSES a parentless draft and routes to
		// --delete-workflow, which deletes the resource. Widening the vouch
		// condition without widening this message would advertise a remedy that
		// destroys the thing it was asked to protect.
		if head.Recorded != "" && head.Recorded == head.Current {
			return driftVerdict{}, draftOpenRefusal{fmt.Errorf("this folder has no sync baseline for %s, and you already have a draft of %s open there — %s records which live version this folder forked from, but nothing here can say what is in that draft.\n  Run `ronja wf discard` to throw the draft away and %s",
				f.Resolved.URL, f.Binding.WorkflowID, wfdir.LockName, draftOpenRemedy(ask))}
		}
		return driftVerdict{}, fmt.Errorf("this folder has no sync baseline for %s, and the workflow already has %d file(s) there — .ronja/ is local-only, so a copy cloned from git starts without one.\n  %s",
			f.Resolved.URL, len(remote), noBaselineRemedy(f, ask, head, "Clone the workflow"))
	}
	if len(meta) == 0 {
		ask.rebound = f.reboundUnrecorded(drift, remote, local)
	}
	return driftVerdict{}, baselineDriftRefusal(f, ask, driftSummary(drift, meta))
}

// driftAsk is what a drift refusal says beyond the drift itself.
type driftAsk struct {
	// draft: the row compared is a draft that was open before this push —
	// otherwise it is the live row, or a fresh copy of it.
	draft bool
	// apply: the push runs under `sync apply`, which has no --force.
	apply bool
	// rebound: what moved is only a binding re-pointed in ronja.json, read
	// over a baseline that does not record the old one (reboundUnrecorded).
	rebound []reboundAlias
}

// baselineDriftRefusal is the refusal of a workflow or data-app push whose
// row changed since the folder's baseline, action first: what changed, and
// the command that takes it into the folder (`<kind> pull`, for an adopted
// folder and the live row), then which files, then how to see or overwrite
// it — `push --force` in the folder itself, which is what works from `sync
// apply` too.
func baselineDriftRefusal(f *folder, ask driftAsk, summary string) error {
	row := "the live " + f.Kind.Label
	if ask.draft {
		row = "your open draft of the " + f.Kind.Label
	}
	head := fmt.Sprintf("%s changed on the server since your last sync, and pushing would overwrite it", row)
	if f.adoptedHere() && !ask.draft {
		head = fmt.Sprintf("%s changed in Ronja since stack %q last applied it — run `%s pull` to take it into this folder", row, f.Stack, f.Kind.Command)
	}
	how := fmt.Sprintf("`%s status` shows the detail, and `%s push --force` overwrites it", f.Kind.Command, f.Kind.Command)
	if ask.apply {
		how = fmt.Sprintf("`%s status` shows the detail; to overwrite it instead, run `%s push --force` in this folder, then apply again", f.Kind.Command, f.Kind.Command)
	}
	if ask.apply && planningProposal {
		// push --force would deploy without the approval propose asks for.
		how = fmt.Sprintf("`%s status` shows the detail. A change list never overwrites a change made in Ronja: pull rewrites this folder's files from the live version, so commit or copy your own edits first, then propose again", f.Kind.Command)
		if ask.draft {
			how = fmt.Sprintf("`%s status` shows the detail. A change list never overwrites it: copy what you want to keep from that draft into this folder, run `%s discard`, then propose again", f.Kind.Command, f.Kind.Command)
		}
	}
	if len(ask.rebound) > 0 {
		head = reboundRefusalHead(f, row, ask)
	}
	return fmt.Errorf("%s:\n%s%s", head, summary, how)
}

// reboundRefusalHead is the head of a drift refusal whose only cause is a
// binding re-pointed in ronja.json over a baseline an older CLI wrote: what
// the row still holds, why it reads as a change made in Ronja, and the way
// past it — put the binding back, take a baseline that records it (`pull` in
// an adopted folder, a push in a classic one, which writes nothing when the
// row holds the folder), then re-point it.
func reboundRefusalHead(f *folder, row string, ask driftAsk) string {
	held := make([]string, 0, len(ask.rebound))
	for _, r := range ask.rebound {
		held = append(held, fmt.Sprintf("binding `%s` as %s (ronja.json now says %s)", r.Alias, r.From, cmp.Or(r.To, "nothing")))
	}
	again := "push again"
	if ask.apply {
		again = "apply again"
	}
	return fmt.Sprintf("%s still holds %s — this folder's last sync was recorded by an older CLI, which did not note its bindings, so the re-pointed binding reads as a change made in Ronja; %s and %s",
		row, joinAnd(held), reboundWayPast(f), again)
}

// filePreconditions is the compare-and-swap guard a push attaches to each file
// write: the sha256 the server is asserted to hold right now, checked INSIDE
// the write's own transaction and refused with a 409 when it does not match.
//
// The hashes are the local sync baseline's — what the last sync recorded the
// server as holding — which is the same thing checkDrift compares against. That
// is deliberate: the drift guard answers the question once, from a file listing
// read a few requests earlier, and these answer it again at the instant of each
// write. The window between them is small and entirely real, and it is exactly
// the one two agents editing one workflow fall into.
//
// Armed is FALSE in the two cases the drift guard was bypassed, and suppressing
// them is not a weakening — in both, a precondition built from the baseline
// could only ever produce a 409 for a difference the push was already told to
// proceed past:
//
//   - --force. Forcing means "overwrite the remote with what I have". Sending
//     the baseline's hashes would 409 in precisely the case --force exists to
//     override, which is a flag that no longer does anything. That holds
//     whether or not the drift check found anything: on a CLEAN baseline the
//     only difference a precondition could still catch is one that landed
//     after the check read the listing, which is the same race, arriving a
//     little later.
//   - a workflow this push CREATED. There is no baseline at all, and the create
//     SEEDS a starter file at the entrypoint inside its own transaction — so
//     "" (must-not-exist) for that path would 409 on a workflow the CLI made
//     seconds earlier. This is the same reason the drift guard itself is
//     skipped for a fresh create and for the crashed-first-push resume that
//     isUntouchedFirstPush recognises.
type filePreconditions struct {
	Armed  bool
	Hashes map[string]string
}

// onTheWire re-expresses the hashes in the bytes the SERVER stores, which is
// what it compares a baseSha256 against (rworkflow/rdataapp
// store_concurrency.go: sha256 over the raw stored bytes).
//
// The drift guard compares — and the baseline records — DISK form: the remote
// listing de-aliased through the codec (alias.go's invariant). For a folder
// that declares no dependency the two forms are the same bytes; for one that
// does, a disk-form hash asserted on the wire names content the server never
// held, and every armed push of an aliased file was refused 409 as a change
// nobody made. stored is the raw listing the guard just read: a path whose
// de-aliased content hashes to what the guard vouched for is asserted at its
// stored bytes' hash. A path that does not (or that the listing lacks) keeps
// the vouched hash, which the server then refuses exactly as it should.
//
// codecs are every rendering the vouched hashes may be in: the folder's
// current aliases (a hash vouched off the remote listing) and the baseline's
// (a hash off the baseline, taken before a binding was re-pointed). A stored
// file whose rendering through either hashes to what was vouched IS the
// vouched content, so either one asserting its raw bytes is the same claim.
func (p filePreconditions) onTheWire(stored map[string]string, codecs ...aliasCodec) filePreconditions {
	if !p.Armed || !slices.ContainsFunc(codecs, func(c aliasCodec) bool { return !c.identity() }) {
		return p
	}
	out := filePreconditions{Armed: true, Hashes: make(map[string]string, len(p.Hashes))}
	for path, vouched := range p.Hashes {
		out.Hashes[path] = vouched
		raw, ok := stored[path]
		if !ok {
			continue
		}
		for _, codec := range codecs {
			if contentHash(codec.toDisk(raw)) == vouched {
				out.Hashes[path] = contentHash(raw)
				break
			}
		}
	}
	return out
}

// ForWrite returns the baseSha256 a PUT should assert, or nil for none.
//
// A path the baseline has never seen asserts "" — the file must NOT exist yet.
// That is the right assertion for a write: the folder believes it is creating
// this file, and a row that already holds one at that path is a change nobody
// here has seen.
func (p filePreconditions) ForWrite(path string) *string {
	if !p.Armed {
		return nil
	}
	hash := p.Hashes[path]
	return &hash
}

// ForDelete returns the baseSha256 a DELETE should assert, or nil for none.
//
// Unlike ForWrite it sends NOTHING for a path the baseline does not know,
// rather than "": asserting that the file you are deleting does not exist is a
// contradiction, and a precondition that can only ever fail is worse than
// having none. The drift guard already refuses that state — a remote file the
// baseline never recorded is drift — so this is a guard against a contradiction
// rather than a hole anyone can reach.
func (p filePreconditions) ForDelete(path string) *string {
	if !p.Armed {
		return nil
	}
	hash, known := p.Hashes[path]
	if !known {
		return nil
	}
	return &hash
}

// noteFileConflict explains a 409 on a file write in the terms the author has
// to act in. It never retries and never escalates to --force on their behalf:
// the whole value of the refusal is that a human decides what happens to the
// change it just protected.
//
// A DELETE gets its own wording because its 409 has TWO causes the CLI cannot
// tell apart — the file's content moved, or somebody deleted it first — and
// only the first leaves anything on the server. "It was NOT deleted" covers
// both but reads as "the file is still there", which is a claim this code is in
// no position to make: separating the two means parsing the server's prose,
// which is the fragility this whole feature refuses. So the delete note reports
// what it actually knows — that this push did not do it — and leads with the
// remedy that covers the already-gone case for free, since the next push reads
// a listing without the file and does not try to delete it at all.
//
// `cmd` is the sync loop's verb (`wf` / `app`) and `noun` is what it syncs
// ("workflow" / "data app"), because both loops raise the identical refusal and
// the only thing that differs is the commands the remedy names. Telling a data
// app author to run `ronja wf status` is worse than saying nothing — it is a
// command that fails in their folder — while a second copy of this would be two
// places for "never retry, never escalate to --force" to come to mean different
// things.
func noteFileConflict(cmd, noun, verb, path string) {
	if verb == "deleted" {
		fmt.Fprintf(os.Stderr, "  Conflict: %s is not what your last sync recorded — somebody changed or removed it while this push was running, so this push did not delete it.\n", path)
		fmt.Fprintf(os.Stderr, "  Run `ronja %s push` again: if they deleted it too, the retry simply moves on. Otherwise `ronja %s status` shows what moved, and push --force overwrites.\n", cmd, cmd)
		return
	}
	fmt.Fprintf(os.Stderr, "  Conflict: %s changed on the server while this push was running — it was NOT %s.\n", path, verb)
	fmt.Fprintf(os.Stderr, "  Run `ronja %s status` to see what moved, clone the %s into a fresh folder to re-apply your change on top of it, or push --force to overwrite.\n", cmd, noun)
}

// metadataDrift is one metadata field that moved on the server since the last
// sync: the title/entrypoint analogue of a file changed there.
type metadataDrift struct {
	Field    string
	Baseline string
	Remote   string
}

// metadataDriftOf reports the metadata this push would overwrite.
//
// Same test as a file, in both halves: the remote has to differ from what the
// last sync recorded (something moved underneath us) AND from what the folder
// wants (we would overwrite it). The PATCH is the input rather than the manifest
// because the patch already answers the second half — it is empty for a field
// the push would leave alone, whether because the manifest agrees with the row
// or because the manifest has nothing to say.
//
// A baseline with no metadata recorded at all is a state file written before
// this existed. It reports NO drift rather than guessing: turning every folder
// that predates the guard into a refusal would be a strange way to start
// protecting them, and the first push to record a baseline arms it.
func metadataDriftOf(baseline *wfdir.InstanceState, target *api.Workflow, patch api.WorkflowPatch) []metadataDrift {
	if baseline == nil {
		return nil
	}
	var out []metadataDrift
	if patch.Title != "" && baseline.Title != "" && target.Title != baseline.Title {
		out = append(out, metadataDrift{Field: "title", Baseline: baseline.Title, Remote: target.Title})
	}
	if patch.Entrypoint != "" && baseline.Entrypoint != "" && target.Entrypoint != baseline.Entrypoint {
		out = append(out, metadataDrift{Field: "entrypoint", Baseline: baseline.Entrypoint, Remote: target.Entrypoint})
	}
	if patch.Parameters != nil && baseline.Parameters != nil && !sameParameters(target.Parameters, *baseline.Parameters) {
		out = append(out, metadataDrift{
			Field:    "parameters",
			Baseline: describeParameters(*baseline.Parameters),
			Remote:   describeParameters(target.Parameters),
		})
	}
	if patch.PipPackages != nil && baseline.PipPackages != nil && !samePipPackages(target.PipPackages, *baseline.PipPackages) {
		out = append(out, metadataDrift{
			Field:    "Python packages",
			Baseline: describePipPackages(*baseline.PipPackages),
			Remote:   describePipPackages(target.PipPackages),
		})
	}
	if patch.Description != nil && baseline.Description != nil && target.Description != *baseline.Description {
		out = append(out, metadataDrift{Field: "description", Baseline: *baseline.Description, Remote: target.Description})
	}
	if patch.UseDedicatedCompute != nil && baseline.UseDedicatedCompute != nil && target.UseDedicatedCompute != *baseline.UseDedicatedCompute {
		out = append(out, metadataDrift{Field: "dedicated compute", Baseline: onOff(*baseline.UseDedicatedCompute), Remote: onOff(target.UseDedicatedCompute)})
	}
	if patch.ReportingTimezone != nil && baseline.ReportingTimezone != nil &&
		target.ReportingTimezone != *baseline.ReportingTimezone {
		out = append(out, metadataDrift{
			Field:    "reporting timezone",
			Baseline: describeZone(*baseline.ReportingTimezone),
			Remote:   describeZone(target.ReportingTimezone),
		})
	}
	return out
}

// workflowSettingsChanges names each setting patch changes on row, as a card
// shows it.
func workflowSettingsChanges(patch api.WorkflowPatch, row *api.Workflow) []string {
	var out []string
	if patch.Description != nil {
		out = append(out, "description")
	}
	if patch.UseDedicatedCompute != nil {
		out = append(out, fmt.Sprintf("dedicated compute: %s → %s", onOff(row.UseDedicatedCompute), onOff(*patch.UseDedicatedCompute)))
	}
	return out
}

// derefOr is *p, or zero for an unmanaged setting.
func derefOr[T any](p *T, zero T) T {
	if p == nil {
		return zero
	}
	return *p
}

// onOff renders a setting the way a person reads it.
func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func describePipPackages(packages []string) string {
	if cleaned := wfdir.CleanPipPackages(packages); len(cleaned) > 0 {
		return strings.Join(cleaned, ", ")
	}
	return "none"
}

// describeParameters renders a declaration for a drift line — the names, which
// is what identifies a parameter to the person reading the refusal. The full
// shape belongs in the manifest diff, not in a one-line summary.
func describeParameters(params []api.WorkflowParameter) string {
	if len(params) == 0 {
		return "none"
	}
	names := make([]string, 0, len(params))
	for _, p := range params {
		names = append(names, p.Name)
	}
	return strings.Join(names, ", ")
}

// isUntouchedFirstPush reports the row a crashed first push leaves behind: a
// never-published draft holding nothing but the entrypoint file the server
// seeded when it created the workflow.
func isUntouchedFirstPush(target *api.Workflow, remote map[string]string) bool {
	if target.Lifecycle != api.LifecycleDraft || target.ParentWorkflowID != "" {
		return false
	}
	if len(remote) != 1 {
		return false
	}
	_, seeded := remote[target.Entrypoint]
	return seeded
}

// driftSummary renders the per-file drift lines shared by the refusal message,
// with the metadata that moved in the same list — the author wants one answer to
// "what changed over there", not two.
func driftSummary(drift wfdir.Diff, meta []metadataDrift) string {
	out := ""
	for _, group := range []struct {
		label string
		paths []string
	}{
		{"added there", drift.Added},
		{"changed there", drift.Modified},
		{"removed there", drift.Deleted},
	} {
		for _, path := range group.paths {
			out += fmt.Sprintf("    %-14s %s\n", group.label, path)
		}
	}
	for _, m := range meta {
		out += fmt.Sprintf("    %-14s %s is now %q (was %q at your last sync)\n",
			"changed there", m.Field, m.Remote, m.Baseline)
	}
	return out
}

// describeDrifted names what a --force is about to overwrite, files and
// metadata in one breath.
func describeDrifted(drift wfdir.Diff, meta []metadataDrift) string {
	var parts []string
	if n := drift.Total(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d file(s)", n))
	}
	for _, m := range meta {
		parts = append(parts, "the "+m.Field)
	}
	return joinAnd(parts)
}

// joinAnd renders a short list as "a", "a and b", or "a, b and c".
func joinAnd(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// appendDistinct appends each of add that dst does not already hold, in order.
//
// A push's warnings are deduplicated because some are about the WORKFLOW rather
// than the request that carried them: the server re-sends entrypoint_main_guard
// (and the Durable advisories) on every file save until the code changes, so a
// push of N files got N copies of one sentence — which read as N problems and
// buried the warnings that differ. Exact-string equality is the whole rule; the
// server's wording is verbatim, so two warnings that differ at all both print.
func appendDistinct(dst []string, add ...string) []string {
	for _, w := range add {
		if !slices.Contains(dst, w) {
			dst = append(dst, w)
		}
	}
	return dst
}

// putFiles writes the folder's files into the target row, entrypoint leading
// and the rest in path order so a push is reproducible request-for-request.
//
// Failure STOPS rather than continuing with the rest. A push is already
// non-atomic across files, and carrying on after a rejection would spread the
// damage while making the report harder to read; the caller reports what landed
// before the stop, and re-pushing heals.
//
// The two maps are different questions. `remote` is what the server held when
// this push started, and it DECIDES: a file whose content is already there is
// skipped. `landed` is what the baseline may claim, and it RECORDS: it arrives
// holding only what was already acknowledged and gains an entry per successful
// write, so it describes the folder's honest position whether the sync finishes
// or stops.
//
// A jar is uploaded as its bytes, read from root, and only when its sha256
// differs from the listing's, which the skip decides by their stand-ins.
func putFiles(ctx context.Context, client *api.Client, codec aliasCodec, root, targetID, entrypoint string, local, remote, landed map[string]string, pre filePreconditions, result *pushResult) ([]string, error) {
	var warnings []string

	order := []string{}
	if _, ok := local[entrypoint]; ok {
		order = append(order, entrypoint)
	}
	for _, path := range sortedPaths(local) {
		if path != entrypoint {
			order = append(order, path)
		}
	}
	for _, path := range order {
		if remoteContent, ok := remote[path]; ok && remoteContent == local[path] {
			result.Unchanged++
			continue
		}
		saved, err := putWorkflowFile(ctx, client, codec, root, targetID, path, local[path], pre.ForWrite(path))
		if err != nil {
			// A 409 is the precondition refusing: the file moved between the
			// listing this push compared against and this write. Nothing
			// landed, nothing is reconciled, and the author is told what to do
			// — never retried and never escalated to --force automatically.
			if api.StatusOf(err) == api.StatusConflict {
				result.Conflict = true
				noteFileConflict("wf", "workflow", "overwritten", path)
				return warnings, fmt.Errorf("push %s: %w", path, err)
			}
			// A PUT that TIMED OUT may still have committed: the deadline was
			// ours, the transaction was the server's. A rejection is different —
			// the server considered the write and refused it, and the file
			// certainly kept its previous content.
			if api.IsTimeout(err) && reconcileTimedOutPut(ctx, client, codec, targetID, path, local[path], landed) {
				// It landed after all, so the report has to say so — a report
				// that disagrees with the baseline written beside it is worse
				// than either of them being wrong on its own.
				result.Pushed = append(result.Pushed, path)
			}
			return warnings, fmt.Errorf("push %s: %w", path, err)
		}
		landed[path] = local[path]
		warnings = append(warnings, saved.Warnings...)
		result.Pushed = append(result.Pushed, path)
	}
	return warnings, nil
}

// putWorkflowFile writes one file of the folder: a jar's bytes with the raw
// PUT, text in wire form.
func putWorkflowFile(ctx context.Context, client *api.Client, codec aliasCodec, root, targetID, path, content string, baseSha256 *string) (*api.FileSaveResponse, error) {
	if !isJarStandIn(content) {
		return client.PutWorkflowFile(ctx, targetID, path, codec.toWire(content), baseSha256)
	}
	body, err := readJarForUpload(root, path, content)
	if err != nil {
		return nil, err
	}
	return client.PutWorkflowJar(ctx, targetID, path, body, baseSha256)
}

// reconcileTimedOutPut asks what the server actually holds for one file after a
// write whose outcome is unknown, and acknowledges it only when the answer is
// what the write meant to leave behind. `want` is that content.
//
// The trigger is a TIMEOUT and nothing else, which is deliberately narrower than
// the data-app loop's status split (writeOutcomeUncertain) rather than an
// oversight of it. rworkflow.UpsertFile does all of its work inside ONE
// transaction, so an ANSWERED failure of any status — 4xx or 5xx — rolled that
// transaction back and the file certainly kept its previous content; only a
// deadline of ours leaves the server's transaction unobserved. A data-app write
// commits and only then recompiles and uploads the bundle, out of transaction,
// which is why a 5xx there can come from a write that landed and a workflow's
// cannot. Widening this to match would mean asking after refusals that settled
// themselves — and asking is precisely how a colleague's content gets read back.
//
// One read, no retry loop: the question has a single answer and it is worth
// exactly one round trip. A read that ALSO fails changes nothing — the file
// keeps whatever the baseline already acknowledged, which is the conservative
// half of the same choice, and the next push either finds it clean or reports it
// as drift the author can look at.
//
// Reports whether the write is now known to have landed, so the push's report
// and the baseline written beside it describe the same set of files.
func reconcileTimedOutPut(ctx context.Context, client *api.Client, codec aliasCodec, targetID, path, want string, landed map[string]string) bool {
	saved, err := client.GetWorkflowFile(ctx, targetID, path)
	if err != nil {
		return false
	}
	// `want` is DISK form and saved.Content came from the server, so the compare
	// only means anything with the two in one form — and it must be disk form,
	// because what acknowledgeIntendedWrite records is the baseline, which is
	// hashed against the bytes on disk. Getting this one wrong is expensive: it
	// is the function that decides whether a write is treated as landed.
	return acknowledgeIntendedWrite(landed, path, want, remoteContent(codec, *saved))
}

// deleteFiles removes what the server holds and the folder does not, of the
// paths which admits.
//
// Text deletions run LAST, after the metadata patch, so the row has already
// stopped naming a renamed-away entrypoint by the time its old file is deleted.
//
// Enumerated from `remote` — everything the server holds — rather than from the
// baseline-recording `landed`, which no longer describes the whole row: a forced
// push past a colleague's added file must still delete it, since that is what
// forcing the folder onto the row means.
func deleteFiles(ctx context.Context, client *api.Client, targetID string, local, remote, landed map[string]string, pre filePreconditions, result *pushResult, which func(path string) bool) ([]string, error) {
	var warnings []string

	deletions := []string{}
	for path := range remote {
		if _, ok := local[path]; !ok && which(path) {
			deletions = append(deletions, path)
		}
	}
	sort.Strings(deletions)
	for _, path := range deletions {
		deleted, err := client.DeleteWorkflowFile(ctx, targetID, path, pre.ForDelete(path))
		if err != nil {
			// Includes the server's refusal to delete the file the row still
			// names as its entrypoint, whose remedy (point "entrypoint" in
			// ronja.json at a file you are keeping) is its message to give.
			if api.StatusOf(err) == api.StatusConflict {
				result.Conflict = true
				noteFileConflict("wf", "workflow", "deleted", path)
			}
			return warnings, fmt.Errorf("delete %s: %w", path, err)
		}
		delete(landed, path)
		warnings = append(warnings, deleted.Warnings...)
		result.Deleted = append(result.Deleted, path)
	}
	return warnings, nil
}

// contentByPath flattens a fetched file set for content comparison.
//
// De-aliased HERE, at the point the map is built, so everything downstream of it
// — the drift guard, the skip-if-identical test in putFiles, the `landed` map
// that becomes the baseline — compares remote content against local content in
// the one form both are in. Doing it at each of those instead would be four
// places to forget it, and forgetting it in any of them reads as permanent drift.
func contentByPath(codec aliasCodec, files []api.WorkflowFile) map[string]string {
	out := make(map[string]string, len(files))
	for _, f := range files {
		out[f.Path] = remoteContent(codec, f)
	}
	return out
}

// refusedByValidation reports the state the validate gate leaves behind when it
// stops a push: findings, an error, and no target ever resolved. Findings alone
// are not that state — a clean-with-warnings validate carries them too, and the
// push goes ahead.
func (r *pushResult) refusedByValidation() bool {
	return r.Error != "" && r.DraftID == "" && len(r.Findings) > 0
}

func printPushReport(r *pushResult) {
	out := os.Stdout
	defer printTagResult(out, r.Tags)
	// The refusal itself, which lists the errors, is the command's error line.
	if r.refusedByValidation() {
		printFindings(out, r.Findings)
		fmt.Fprintln(out, "\n  Nothing was pushed.")
		return
	}

	if r.UpToDate {
		fmt.Fprintf(out, "  Up to date — the draft %s already holds this folder.\n", r.DraftID)
		printResourceURL(out, reportKeyWidth, r.URL)
		printDroppedBindings(out, r)
		return
	}

	if r.Created {
		fmt.Fprintf(out, "  Created workflow %s\n", r.WorkflowID)
		// Said only for a runtime that has something to say, and only here: this
		// is the moment it was stamped. The gate is the SENTENCE rather than a
		// comparison against RuntimeDurable, because the two journaling runtimes
		// do not mean the same thing and neither does a runtime this build has
		// never heard of — see runtimeInfo.
		if _, sentence := runtimeInfo(r.RuntimeVersion); sentence != "" {
			fmt.Fprintf(out, "    runtime  %d — %s\n", r.RuntimeVersion, sentence)
		}
		if r.RuntimePinned {
			fmt.Fprintf(out, "    note     %s\n", runtimePinnedNote(r.RuntimeVersion))
		}
	}
	// The conversion of an EXISTING workflow, which lands on the draft and takes
	// effect for live runs at `ronja wf publish`. Named as a transition rather
	// than as a value because that is the change the author is making, and it is
	// the one metadata change on this report that cannot be undone.
	if r.RuntimeUpgradedFrom != 0 {
		if label, _ := runtimeInfo(r.RuntimeVersion); label != "" {
			fmt.Fprintf(out, "    runtime  %d → %d (%s) — one way; takes effect for live runs at `ronja wf publish`\n",
				r.RuntimeUpgradedFrom, r.RuntimeVersion, label)
		} else {
			fmt.Fprintf(out, "    runtime  %d → %d — one way; takes effect for live runs at `ronja wf publish`\n",
				r.RuntimeUpgradedFrom, r.RuntimeVersion)
		}
	}
	for _, path := range r.Pushed {
		fmt.Fprintf(out, "    pushed   %s\n", path)
	}
	for _, path := range r.Deleted {
		fmt.Fprintf(out, "    deleted  %s\n", path)
	}
	// The metadata a push changes is as much a change as a file is, and it was
	// previously visible ONLY when the patch failed (describePatch's other call
	// site). A push that silently re-declared a workflow's calendar is exactly
	// the thing this report exists to make visible.
	if r.Metadata != "" {
		fmt.Fprintf(out, "    updated  %s\n", r.Metadata)
	}
	if r.Unchanged > 0 {
		fmt.Fprintf(out, "    %d unchanged\n", r.Unchanged)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "    warning  %s\n", w)
	}

	if r.Error != "" {
		fmt.Fprintf(out, "\n  Push stopped part-way: %s\n", r.Error)
		fmt.Fprintf(out, "  The draft %s holds what is listed above; fix the problem and push again.\n", r.DraftID)
		return
	}
	fmt.Fprintf(out, "\n  Draft:    %s\n", r.DraftID)
	if r.Target != "" {
		fmt.Fprintf(out, "  Target:   %s\n", r.Target)
	}
	if r.Bindings != nil {
		fmt.Fprintf(out, "  Bindings: %s\n", describeBindings(*r.Bindings))
	}
	printResourceURL(out, reportKeyWidth, r.URL)
	printDroppedBindings(out, r)
	fmt.Fprintf(out, "\n  Next: ronja wf publish\n")
}

// printDroppedBindings says what the exit code is about.
//
// It runs on a SUCCESSFUL report, after the files and the draft link, because
// that is what happened: the push landed and the workflow is broken. Rendering
// it through the "stopped part-way" branch instead would tell the author their
// files are not on the server, which is the opposite of true.
func printDroppedBindings(out *os.File, r *pushResult) {
	if len(r.DroppedBindings) == 0 {
		return
	}
	verb := "were DROPPED"
	if r.DroppedBindingsAllowed {
		verb = "were dropped, and accepted (--allow-dropped-bindings)"
	}
	fmt.Fprintf(out, "\n  %d binding(s) %s — runs that touch them will fail:\n", len(r.DroppedBindings), verb)
	for _, dropped := range r.DroppedBindings {
		fmt.Fprintf(out, "    %s\n", dropped)
	}
	if !r.DroppedBindingsAllowed {
		fmt.Fprintf(out, "  Make them reachable and push again, or push --allow-dropped-bindings to accept that.\n")
	}
}
