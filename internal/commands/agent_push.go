package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/config"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// Per-file outcomes of an Agent folder's deploy.
const (
	agentOutcomeCreated   = "created"
	agentOutcomeUpdated   = "updated"
	agentOutcomeUnchanged = "unchanged"
	agentOutcomeRefused   = "refused"
	// agentOutcomePending is a file a pull left for the next deploy: it has no
	// Agent yet, and a pull creates none.
	agentOutcomePending = "pending"
)

type agentPushOptions struct {
	// Pull is the pull's anchor step: nothing is created or written, and each
	// Agent the file already matches is recorded as applied.
	Pull bool
}

type agentPushResult struct {
	Files []agentFileResult
	Error string
}

type agentFileResult struct {
	Path    string
	AgentID string
	Outcome string
	Created bool
	Changed []string
	Error   string
	Notes   []string
	Tags    *tagResult
	// infrastructural is a failure the next file meets too (agentWriteStops).
	infrastructural bool
	drift           bool
}

func (r *agentPushResult) taggedFiles() []fileTags {
	var out []fileTags
	for _, file := range r.Files {
		out = append(out, fileTags{file.Path, file.Tags})
	}
	return out
}

// agentWriteStops is automationWriteIsInfrastructural: a transport error, a
// rate limit or a 5xx stops the folder, where a 4xx is one file's.
func agentWriteStops(err error) bool { return automationWriteIsInfrastructural(err) }

// agentFolderNeedsID is the refusal for an Agent folder Ronja keeps no record
// of on this stack: an Agent folder keeps its rows' ids in its claims, so it
// has no unmanaged mode and deploys only adopted, on a stack with a feature.
func agentFolderNeedsID(f *folder) error {
	switch {
	case !f.Manifest.Adopted() || f.Stack == "":
		return &managedRefusal{Reason: syncReasonNotAdopted, Detail: fmt.Sprintf(
			"%s has no folder id, and an Agent folder deploys only as one Ronja keeps a record of: run `ronja sync adopt --stack <name>` in it and commit %s",
			wfdir.ManifestName, wfdir.ManifestName)}
	case f.Manifest.Stacks[f.Stack].Unmanaged:
		return &managedRefusal{Reason: syncReasonNotAdopted, Detail: fmt.Sprintf(
			"stack %q is marked \"unmanaged\" in %s, and an Agent folder deploys only as one Ronja keeps a record of. Run `ronja sync adopt --stack %s` to manage its Agents from here, and commit %s",
			f.Stack, wfdir.ManifestName, f.Stack, wfdir.ManifestName)}
	case f.Binding.FeatureID == "":
		return f.requireAdoptedStackFeature()
	}
	return nil
}

// agentFolderPlan is an Agent folder read, parsed and ordered: what both the
// plan and the deploy act on.
type agentFolderPlan struct {
	files       *agentFolderFiles
	enumeration *wfdir.Enumeration
	parsed      map[string]*agentFile
	order       []string
}

// readAgentPlan reads, parses and orders an Agent folder, refusing what no
// request could fix: a file that does not parse, a stray prompt, a cycle.
func readAgentPlan(f *folder, what string) (*agentFolderPlan, error) {
	files, enumeration, err := readAgentFolder(f.Root)
	if err != nil {
		return nil, err
	}
	if err := checkPushable(files.settings, wfdir.AgentKind, maxFileBytes); err != nil {
		return nil, err
	}
	parsed, problems := files.parse()
	if len(problems) > 0 {
		return nil, agentParseError(problems, what)
	}
	order, err := agentOrder(sortedPaths(files.settings), agentSameFolderRefs(f.Root, parsed, f.Binding.Agents))
	if err != nil {
		return nil, err
	}
	return &agentFolderPlan{files: files, enumeration: enumeration, parsed: parsed, order: order}, nil
}

// runAgentPush makes each Agent of an adopted folder match its files, in the
// order its same-folder references need.
//
// Every local refusal comes before the first request, and failure is data
// per file: the loop records what happened and exits non-zero at the end.
func runAgentPush(ctx context.Context, f *folder, opts agentPushOptions) (*agentPushResult, error) {
	if err := agentFolderNeedsID(f); err != nil {
		return nil, err
	}
	result := &agentPushResult{}
	plan, err := readAgentPlan(f, "deployed")
	if err != nil {
		return nil, err
	}
	for _, s := range plan.enumeration.Skipped {
		fmt.Fprintf(os.Stderr, "  Note: skipping %s — %s\n", s.Path, s.Reason)
	}
	report, reason, detail := decideApplyBind(f, plan.files.settings)
	if reason != "" {
		return nil, errors.New(detail)
	}
	noteAliasWarnings(report)

	if _, err := f.resolveAddresses(); err != nil {
		return nil, err
	}
	f.noteAddresses()
	gone, err := f.goneAddresses()
	if err != nil {
		return nil, err
	}
	if len(gone) > 0 {
		return nil, errors.New(goneRefusal(gone))
	}
	decisions := applyDecisionsFor(f, plan.order)
	if err := errFromDecisions(decisions); err != nil {
		return nil, err
	}
	if !opts.Pull {
		if err := gateAgentFiles(ctx, f.client(), f, plan.parsed); err != nil {
			return nil, err
		}
		if err := f.saveAddresses(); err != nil {
			return nil, fmt.Errorf("record the moved addresses in %s: %w", f.addressRecordFile(), err)
		}
	}

	client := f.client()
	failed := 0
	stopped := ""
	for _, p := range plan.order {
		if ctx.Err() != nil {
			result.Error = interruptedMessage
			return result, errors.New(interruptedMessage)
		}
		file := pushOneAgent(ctx, client, f, p, plan.parsed[p], opts)
		if file.Outcome != agentOutcomeRefused && file.AgentID != "" {
			tagged, record := agentTaggedFile(p, plan.parsed[p], file.AgentID), f.tagRecordOf(p, file.AgentID)
			if opts.Pull {
				recordHeldTags(ctx, client, tagged, record)
			} else {
				file.Tags = reconcileTags(ctx, client, tagged, record)
				file.Notes = append(file.Notes, tagNotes(file.Tags)...)
			}
		}
		result.Files = append(result.Files, file)
		// Saved after every file, a pull's included: that is how a pull
		// records its anchors.
		if err := f.saveFolder(); err != nil {
			fmt.Fprintf(os.Stderr, "  Note: could not record what was deployed in %s (%v).\n", f.bindingFiles(), err)
		}
		if file.Outcome == agentOutcomeRefused {
			failed++
		}
		if file.infrastructural {
			stopped = p
			break
		}
	}
	if stopped != "" {
		left := len(plan.order) - len(result.Files)
		result.Error = fmt.Sprintf("stopped at %s, and %d further %s not attempted: the instance did not answer (a rate limit, a restart, or a connection that did not land). Every write so far is recorded, so the retry is this same apply",
			stopped, left, plural(left, "file"))
		return result, errors.New(result.Error)
	}
	if failed > 0 {
		result.Error = fmt.Sprintf("%d of %d Agent(s) did not land", failed, len(result.Files))
		for _, r := range result.Files {
			if r.drift {
				result.Error += " — what changed in Ronja since this folder last applied it is taken into the folder with `ronja sync pull` (then commit it)"
				break
			}
		}
		var list []failedFile
		for _, r := range result.Files {
			if r.Outcome == agentOutcomeRefused {
				list = append(list, failedFile{r.Path, r.Error})
			}
		}
		return result, fmt.Errorf("%s%s", result.Error, listFailedFiles(list))
	}
	if err := tagsNotAppliedIn(result.taggedFiles()); err != nil {
		result.Error = err.Error()
		return result, err
	}
	return result, nil
}

// pushOneAgent creates or updates the Agent one settings file declares.
func pushOneAgent(ctx context.Context, client *api.Client, f *folder, p string, file *agentFile, opts agentPushOptions) agentFileResult {
	out := agentFileResult{Path: p, AgentID: f.Binding.Agents[p]}
	refuse := func(format string, args ...any) agentFileResult {
		out.Outcome = agentOutcomeRefused
		out.Error = fmt.Sprintf(format, args...)
		fmt.Fprintf(os.Stderr, "  Refused: %s — %s\n", p, out.Error)
		return out
	}
	refuseWrite := func(err error, format string, args ...any) agentFileResult {
		res := refuse(format, args...)
		res.infrastructural = agentWriteStops(err)
		return res
	}
	wire, err := resolveAgentFile(f, file)
	if err != nil {
		if out.AgentID == "" && opts.Pull {
			out.Outcome, out.Error = agentOutcomePending, "not deployed yet; the next apply creates it (with --allow-create)"
			return out
		}
		return refuse("%v", err)
	}

	if out.AgentID == "" {
		if opts.Pull {
			out.Outcome, out.Error = agentOutcomePending, "not deployed yet; the next apply creates it (with --allow-create)"
			return out
		}
		name := agentNameFor(p)
		if file.Name != nil {
			name = *file.Name
		}
		in := agentCreateInput(f.Binding.FeatureID, name, file, wire)
		in.Managed = f.managedClaim(p)
		if in.Managed == nil {
			return refuse("internal: an Agent create without a claim, so nothing was created — report this; an Agent folder deploys only on an adopted stack")
		}
		row, err := client.CreateAgent(ctx, in)
		if id, adopted, refusal := f.adoptOnAddressClaimed(ctx, p, err); err != nil && adopted {
			if refusal != nil {
				return refuse("%v", refusal)
			}
			out.AgentID = id
			err, row = nil, nil
		}
		switch {
		case err != nil && api.IsManagedCreateNeedsFeatureWrite(err):
			return refuse("%s", agentCreateNeedsWriteDetail(f, api.ErrorMessage(err)))
		case err != nil:
			return refuseWrite(err, "creating it in feature %s failed: %v", f.Binding.FeatureID, err)
		case row != nil && row.Lifecycle != api.AgentLifecycleLive:
			return refuse("Ronja created Agent %s as %q rather than live, so it is not deployed: this Ronja may predate Agent folders — update it, then delete that Agent and apply again", row.ID, row.Lifecycle)
		case row != nil:
			out.AgentID, out.Created, out.Outcome = row.ID, true, agentOutcomeCreated
			recordAgent(f, p, row)
			return out
		}
	}

	row, err := client.GetAgent(ctx, out.AgentID)
	if err != nil {
		if api.StatusOf(err) == 404 || api.StatusOf(err) == 400 {
			return refuse("Agent %s, which this folder manages at %s, cannot be read (deleted, or out of your reach) — run `ronja sync status` to see the claim's state and its remedy", out.AgentID, p)
		}
		return refuseWrite(err, "read Agent %s: %v", out.AgentID, err)
	}
	changed, patch := agentDelta(file, wire, row)
	out.Changed = changed
	_, seen := f.Lock.AgentSeen(f.Stack, p)
	if patch.Empty() {
		out.Outcome = agentOutcomeUnchanged
		f.Lock.SetAgentSeen(f.Stack, p, row.ID, row.Stamp())
		return out
	}
	if opts.Pull {
		out.Outcome, out.Error = agentOutcomePending, "differs from the live Agent in "+strings.Join(changed, ", ")+"; the next apply writes it"
		return out
	}
	if seen == "" {
		detail := fmt.Sprintf("this folder holds no drift anchor for Agent %s, and the Agent differs from the file in %s — with no anchor a write would overwrite whatever changed in Ronja. Take the live Agent in with `ronja sync pull`, or bring the files in line with it",
			out.AgentID, strings.Join(changed, ", "))
		f.noteCreateRefusal(&managedRefusal{Reason: syncReasonNoDriftAnchor, Detail: detail})
		return refuse("%s", detail)
	}
	if seen != row.Stamp() {
		out.drift = true
		return refuse("this Agent changed in Ronja since this folder last applied it (last written %s; this folder agreed with %s): commit your change, `ronja sync pull`, then check `git diff` before applying again",
			row.UpdatedAt.UTC().Format(time.RFC3339), seen)
	}
	if row.CanDecideChange != nil && !*row.CanDecideChange {
		detail := fmt.Sprintf("your change to Agent %s (%s) would not go live: someone else must decide it. %s", out.AgentID, strings.Join(changed, ", "), agentDecideDetail)
		f.noteCreateRefusal(&managedRefusal{Reason: syncReasonNeedsDecision, Detail: detail})
		return refuse("%s", detail)
	}

	// The PUT takes no updatedAt, so an edit landing since the read above is
	// overwritten. See BL-0728.
	updated, err := client.UpdateAgent(ctx, out.AgentID, patch)
	if err != nil {
		return refuseWrite(err, "%v", err)
	}
	if updated.Mode == api.AgentModeDraftCreated {
		draftID := updated.DraftID
		if draftID == "" {
			draftID = updated.Agent.ID
		}
		if err := client.CommitAgentDraft(ctx, draftID); err != nil {
			if agentWriteStops(err) {
				return settleAgentCommit(ctx, client, f, p, file, wire, draftID, err, out)
			}
			why := api.ErrorMessage(err)
			if derr := client.DiscardAgentDraft(ctx, draftID); derr != nil {
				why += fmt.Sprintf("; and discarding the draft %s it forked failed too (%v), so it is still open", draftID, derr)
			}
			return refuse("your change forked a draft, and taking it live was refused: %s. %s. Nothing was changed",
				why, agentDecideDetail)
		}
	}
	out.Outcome = agentOutcomeUpdated
	live, err := client.GetAgent(ctx, out.AgentID)
	if err != nil {
		out.Notes = append(out.Notes, fmt.Sprintf("written, and reading the Agent back failed (%v): the next apply reads it again", err))
		f.Lock.SetAgentSeen(f.Stack, p, out.AgentID, "")
		return out
	}
	recordAgent(f, p, live)
	if left, _ := agentDelta(file, wire, live); len(left) > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("the server accepted the update and the Agent still differs in %s", strings.Join(left, ", ")))
	}
	return out
}

// agentSettleTimeout bounds the reads and the discard that settle a commit
// whose answer was lost.
const agentSettleTimeout = 30 * time.Second

// settleAgentCommit decides a commit whose answer never came (a transport
// error, a rate limit, a 5xx or an interrupt, any of which can follow a
// commit that landed) from what is live, on a context of its own so an
// interrupted run still finds out. It never records an anchor it did not
// read: the folder's last one stays, so the next apply reads the Agent again.
func settleAgentCommit(ctx context.Context, client *api.Client, f *folder, p string, file *agentFile, wire *agentWire,
	draftID string, commitErr error, out agentFileResult) agentFileResult {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentSettleTimeout)
	defer cancel()
	stop := func(format string, args ...any) agentFileResult {
		out.Outcome, out.infrastructural = agentOutcomeRefused, true
		out.Error = fmt.Sprintf("taking your change live did not answer (%v)", commitErr) + fmt.Sprintf(format, args...)
		fmt.Fprintf(os.Stderr, "  Refused: %s — %s\n", p, out.Error)
		return out
	}
	unknown := func(why string) agentFileResult {
		return stop(", and %s, so whether Agent %s changed is not known and its draft %s may still be open: run `ronja sync status`, and discard the draft in Ronja if it is", why, out.AgentID, draftID)
	}
	landed := func() (bool, agentFileResult) {
		row, err := client.GetAgent(settle, out.AgentID)
		if err != nil {
			return true, unknown(fmt.Sprintf("reading the Agent back failed (%v)", err))
		}
		if left, _ := agentDelta(file, wire, row); len(left) > 0 {
			return false, out
		}
		out.Outcome = agentOutcomeUpdated
		out.Notes = append(out.Notes, fmt.Sprintf("taking it live did not answer (%v), and reading the Agent back shows it landed", commitErr))
		recordAgent(f, p, row)
		return true, out
	}
	if done, res := landed(); done {
		return res
	}
	derr := client.DiscardAgentDraft(settle, draftID)
	switch {
	case derr == nil:
		return stop("; the Agent does not hold it, and the draft %s it forked was discarded. Nothing was changed", draftID)
	case api.StatusOf(derr) == 404:
		// The draft is gone, so the commit took it after all.
		if done, res := landed(); done {
			return res
		}
		return unknown("its draft is gone though the Agent does not hold your change")
	}
	return stop("; the Agent does not hold it, and discarding the draft %s it forked failed too (%v), so that draft is still open: discard it in Ronja", draftID, derr)
}

// agentDecideDetail names who can take a change to a shared Agent live, in
// the self-approval policy's terms.
const agentDecideDetail = "A change to an Agent in a shared feature goes live from an Admin, or a maintainer where your organization allows approving your own work"

// agentCreateNeedsWriteDetail is the refusal of a new Agent the caller may not
// create from a folder: the server's sentence, which names who deploys it, or
// the preflight's own when there is none.
func agentCreateNeedsWriteDetail(f *folder, server string) string {
	if server != "" {
		return server + "; ask one of them to deploy it"
	}
	return fmt.Sprintf("you may not write feature %s, so a new Agent cannot be created here with its address. A new Agent in a shared feature is deployed by an Admin, or a maintainer of the feature; ask one to run this apply", f.Binding.FeatureID)
}

// recordAgent binds a settings file to its Agent and records the moment this
// folder agreed with it. The binding goes first: it keeps an anchor only for
// the same id.
func recordAgent(f *folder, p string, row *api.Agent) {
	f.recordBinding(f.Binding.WithAgent(p, row.ID))
	f.Lock.SetAgentSeen(f.Stack, p, row.ID, row.Stamp())
}

// countAgentWrites is how many Agents a deploy created and wrote.
func countAgentWrites(push *agentPushResult) (created, written int) {
	if push == nil {
		return 0, 0
	}
	for _, file := range push.Files {
		if file.Created {
			created++
		}
		if file.Outcome == agentOutcomeCreated || file.Outcome == agentOutcomeUpdated {
			written++
		}
	}
	return created, written
}

// agentFileNotes are the loop's per-file notes, for the folder's line.
func agentFileNotes(push *agentPushResult) []string {
	if push == nil {
		return nil
	}
	var out []string
	for _, file := range push.Files {
		for _, note := range file.Notes {
			out = append(out, file.Path+": "+note)
		}
	}
	return out
}

// agentFiles records the outcome of each file the Agent loop reached.
func (o *applyFolderOut) agentFiles(push *agentPushResult) {
	if push == nil {
		return
	}
	for _, file := range push.Files {
		switch file.Outcome {
		case agentOutcomeCreated, agentOutcomeUpdated, agentOutcomeUnchanged:
			// A file whose tags failed takes the folder's tags_not_applied.
			if !file.Tags.failed() {
				o.set(file.Path, unitOutcomeApplied, "")
			}
		case agentOutcomeRefused:
			o.set(file.Path, unitOutcomeRefused, file.Error)
		default:
			o.set(file.Path, unitOutcomeNotAttempted, file.Error)
		}
	}
}

// agentStatusVerdict is `sync status` for an Agent folder: clean when every
// Agent holds its files, drifted naming each that does not or was never
// deployed.
func agentStatusVerdict(ctx context.Context, d discoveredFolder, resolved *config.Resolved) folderVerdict {
	f, err := openFolderForStatusAt(ctx, d.Root, resolved, d.Kind)
	if err != nil {
		return unknownVerdict("%v", err)
	}
	if f.OrgErr != nil {
		return unknownVerdict("%v", f.OrgErr)
	}
	if err := agentFolderNeedsID(f); err != nil {
		verdict := unknownVerdict("%v", err)
		if r, ok := asManagedRefusal(err); ok {
			verdict.Reason = r.Reason
		}
		return verdict
	}
	plan, err := readAgentPlan(f, "compared")
	if err != nil {
		return unknownVerdict("%v", err)
	}
	gone, err := f.goneAddresses()
	if err != nil {
		return unknownVerdict("%v", err)
	}
	var lines []string
	for _, g := range gone {
		lines = append(lines, describeGone(g))
	}
	client := f.client()
	undeployed := 0
	for _, p := range plan.order {
		id := f.Binding.Agents[p]
		if id == "" {
			undeployed++
			lines = append(lines, p+" has no Agent here yet")
			continue
		}
		row, err := client.GetAgent(ctx, id)
		if err != nil {
			return unknownVerdict("read Agent %s (%s): %v", id, p, err)
		}
		wire, err := resolveAgentFile(f, plan.parsed[p])
		if err != nil && wire != nil {
			lines = append(lines, fmt.Sprintf("%s names an Agent with none here yet, so a deploy creates that one first and then updates it", p))
			continue
		}
		if err != nil {
			lines = append(lines, fmt.Sprintf("%s does not resolve here, so a deploy refuses it: %v", p, err))
			continue
		}
		if changed, _ := agentDelta(plan.parsed[p], wire, row); len(changed) > 0 {
			lines = append(lines, fmt.Sprintf("%s differs from the live Agent in %s", p, strings.Join(changed, ", ")))
		}
		tags, pending := tagStatusOf(ctx, client, agentTaggedFile(p, plan.parsed[p], id), f.tagRecordOf(p, id), true)
		switch {
		case tags != nil && tags.State == tagStateUnread:
			return unknownVerdict("the tags %s lists could not be read: %s", p, tags.Reason)
		case tags != nil && tags.State == tagStateDrifted:
			lines = append(lines, fmt.Sprintf("%s: %s", p, tagsDriftedReason(tags.Drifted, "Agent")))
		}
		if pending {
			lines = append(lines, fmt.Sprintf("a deploy would change the %s of %s", tagsChange(tags), p))
		}
	}
	if len(lines) == 0 {
		return cleanVerdict()
	}
	if undeployed == len(plan.order) && len(gone) == 0 {
		return neverDeployedVerdict(len(plan.order), "its Agents")
	}
	return driftedVerdict("%s — `ronja sync apply --dry-run` says what a deploy would change; a change made in Ronja is taken in with `ronja sync pull`", strings.Join(lines, "; "))
}

// gateAgentReferences is the write gate over an Agent folder, as its deploy
// would send it: a table or feature reference is one the Agent's runs may
// write, on the rule automations' references follow, and a workflow or Agent
// reference is a run edge.
//
// Every reference that resolves is gated before anything is written, and one
// that does not is left out rather than its file. At apply, what is still
// unresolved is a sibling this run creates first (agentOrder), in the stack's
// own feature, which the gate admits; a path into another folder has resolved
// through the run's overlay before the loop, and anything else is refused by
// the deploy itself.
func gateAgentReferences(ctx context.Context, client *api.Client, f *folder) error {
	plan, err := readAgentPlan(f, "deployed")
	if err != nil {
		return nil
	}
	return gateAgentFiles(ctx, client, f, plan.parsed)
}

// gateAgentFiles is gateAgentReferences over files already parsed. An
// unresolved reference keeps its position with no id, which the gate skips.
func gateAgentFiles(ctx context.Context, client *api.Client, f *folder, parsed map[string]*agentFile) error {
	files := map[string]*automationFile{}
	var runs []runEdge
	for _, p := range sortedKeys(parsed) {
		if parsed[p].References == nil {
			continue
		}
		refs := make([]api.AutomationReference, 0, len(*parsed[p].References))
		for i, ref := range *parsed[p].References {
			id, _ := resolveAgentRef(f, ref)
			kind := agentReferenceKinds[ref.Kind]
			refs = append(refs, api.AutomationReference{ResourceID: id, Kind: kind})
			if kind == "agent" && id != "" {
				runs = append(runs, runEdge{Where: fmt.Sprintf("%s → references[%d]", p, i), Kind: markers.KindAgent, ID: id})
			}
		}
		files[p] = &automationFile{References: &refs}
	}
	if err := gateAutomationReferences(ctx, client, f, files); err != nil {
		return err
	}
	return gateRunEdges(ctx, client, f, runs)
}

// agentTaggedFile is an Agent file's `tags` list on row id.
func agentTaggedFile(path string, file *agentFile, id string) taggedFile {
	return taggedFile{Path: path, Tags: file.Tags, Kind: api.TagTargetAgent, Noun: "Agent", ID: id}
}
