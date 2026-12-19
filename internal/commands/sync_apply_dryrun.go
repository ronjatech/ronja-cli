package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/tabledocs"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// A dry run's comparison for the two kinds whose units are FILES: a pipeline
// folder's tables and metrics — with its health-check and docs files listed
// beside them — and an automation folder's automations.
//
// Each unit is asked the question its own push asks before its first write,
// through the push's own function — tableHeldLive, metricHeld,
// docsUnchangedSinceRecorded and docsHeldExactly, checksPlanWritesNothing,
// automationHeldLive — so a unit the apply would send nothing for is listed
// `unchanged`, and the preview cannot drift from the apply. Reads only, and
// nothing is recorded: the lock and the baseline are left exactly as they were.
//
// A unit stays `update` whenever the answer is not a clean "nothing": a read
// that failed, a draft that is open (the publish may commit it), a file that
// does not parse. Its Detail says which, so `update` is never a guess dressed
// as a comparison.

// comparePipelineUnits makes the comparison for a pipeline folder's units, and
// adds a unit for each docs file and checks file the push also visits.
func comparePipelineUnits(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	local, _, err := readPipelineFiles(f.Root)
	if err != nil {
		return
	}
	client := f.client()
	codec := newPipelineCodec(f, local)
	// In memory only: pipelineBaseline fills in an empty baseline on the
	// folder, which a dry run never saves.
	inst := pipelineBaseline(f)
	store := f.live(inst)
	compareTableUnits(ctx, f, line, local, codec)
	metrics := map[string]pipelineMetricFile{}
	if files, err := readMetricFiles(f.Root); err == nil {
		for _, file := range resolveMetricFiles(f, codec, store, files) {
			metrics[file.Path] = file
		}
	}
	for i := range line.Units {
		u := &line.Units[i]
		if file, ok := metrics[u.Path]; ok && u.Action == string(applyActionUpdate) {
			prior := u.Detail
			compareMetricUnit(ctx, client, store, u, file)
			keepPriorDetail(u, prior)
		}
	}
	line.Units = append(line.Units, docsUnits(ctx, client, f, store)...)
	line.Units = append(line.Units, checksUnits(ctx, client, f, store, local)...)
}

// compareTableUnits makes the comparison for each .sql unit of line its push
// would update.
func compareTableUnits(ctx context.Context, f *folder, line *syncApplyFolderReport, local map[string]string, codec pipelineCodec) {
	client := f.client()
	inst := pipelineBaseline(f)
	store := f.live(inst)
	// The files a push visits: the rest it skips without a request, so they
	// are unchanged on the push's own terms (see runPipelinePush).
	changed := map[string]bool{}
	for _, path := range pipelineChangedTargets(f, local, inst.Hashes()) {
		changed[path] = true
	}
	// The copy `ronja propose` plans as has no .ronja/: its push visits every
	// file, and records no draft.
	copied := deployedAsCopy(ctx)
	for i := range line.Units {
		u := &line.Units[i]
		content, ok := local[u.Path]
		if !ok || u.Action != string(applyActionUpdate) {
			continue
		}
		prior := u.Detail
		recorded := inst.Tables[u.Path].DraftID
		visited := copied || changed[u.Path] || recorded != ""
		if copied {
			recorded = ""
		}
		compareTableUnit(ctx, client, codec, store, u, content, visited, recorded)
		keepPriorDetail(u, prior)
	}
}

// compareTableUnit answers one .sql file. visited is whether the push would
// look at it at all: a file unchanged since this checkout last pushed it, with
// no staged draft, is skipped without a request. recordedDraft is the draft
// this checkout last pushed into.
func compareTableUnit(ctx context.Context, client *api.Client, codec pipelineCodec, store liveHashes,
	u *syncApplyUnitReport, content string, visited bool, recordedDraft string) {
	if !visited {
		u.Action, u.Detail = string(applyActionUnchanged), "unchanged since this checkout last pushed it, so apply does not send it"
		return
	}
	draft, err := client.GetTableDraft(ctx, u.ID)
	if err != nil {
		u.notCompared = fmt.Sprintf("your draft of %s could not be read (%v)", u.ID, err)
		u.Detail = "not compared: " + u.notCompared
		return
	}
	live, err := client.GetTable(ctx, u.ID)
	if err != nil {
		u.notCompared = fmt.Sprintf("%s could not be read (%v)", u.ID, err)
		u.Detail = "not compared: " + u.notCompared
		return
	}
	if draft != nil {
		if drifted := liveDrift(codec, store, u.Path, content, live); len(drifted) > 0 {
			refuseUnit(u, syncReasonNotDeployed, fmt.Sprintf("%s changed on the server since this folder last applied it, and apply refuses to overwrite it: %s",
				u.ID, strings.Join(drifted, "; ")))
			return
		}
		if draft.ID != recordedDraft && unrecordedDraftHolds(codec, store, u.Path, content, live, draft) {
			d := tableDraftOf(draft)
			refuseUnit(u, syncReasonDraftOpen, tableDraftOpenDetail(u.Path, d))
			u.Draft = d
			return
		}
		u.Detail = fmt.Sprintf("a draft of %s is open, and apply pushes into it and publishes it", u.ID)
		return
	}
	if tableHeldLive(codec, store, u.Path, content, live, nil) {
		u.Action, u.Detail = string(applyActionUnchanged), "the live table already holds this file"
		return
	}
	u.Detail = "the live table differs from this file"
	if docs, _ := tabledocs.ParseHeader(content); !docs.Empty() && docsLanded(docs, live) && !docsHeldExactly(docs, live) {
		u.Detail += unmeasuredColumnsNote
	}
}

// unrecordedDraftHolds reports that a draft this checkout never wrote holds SQL
// or a name neither live nor the file holds: the push's own leg (b) against
// live and the draft half of its name leg, asked once liveDrift found live
// unmoved.
func unrecordedDraftHolds(codec pipelineCodec, store liveHashes, path, content string, live, draft *api.Table) bool {
	declared, _ := tabledocs.ParseName(content)
	if draftNameDrift(store, path, declared, live, draft) != "" {
		return true
	}
	liveCode, unresolved := codec.canonicalDisk(content, live)
	if unresolved {
		return false
	}
	return driftReason(codec, content, "your draft", draft, wfdir.HashString(liveCode)) != ""
}

// liveDrift is what the push's legs against the live table refuse: its SQL
// (leg (a)), its documentation (leg (c)) and the live half of its name leg
// (d). A draft is all that stops apply only when these are clean. The draft
// half of the name leg stays out: the deploy discards the draft before it
// pushes.
func liveDrift(codec pipelineCodec, store liveHashes, path, content string, live *api.Table) []string {
	var drifted []string
	if reason := driftReason(codec, content, "the live table", live, store.get(path)); reason != "" {
		drifted = append(drifted, reason)
	}
	if docs, _ := tabledocs.ParseHeader(content); !docs.Empty() && !docsLanded(docs, live) {
		if reason := docsDriftReason("the live table", live, store.getMeta(path)); reason != "" {
			drifted = append(drifted, reason)
		}
	}
	declared, _ := tabledocs.ParseName(content)
	_, names := tableNameLeg(store, path, declared, live, nil)
	return append(drifted, names...)
}

// unmeasuredColumnsNote is why a documented file can never come out unchanged:
// prose for a column the table does not have yet is stored and never reported
// back, so nothing can show it landed.
const unmeasuredColumnsNote = " — it documents a column the table has not measured yet, and apply sends that prose again on every run until the table has the column"

// compareMetricUnit answers one metric file.
func compareMetricUnit(ctx context.Context, client *api.Client, store liveHashes, u *syncApplyUnitReport, file pipelineMetricFile) {
	if file.Problem != "" {
		return
	}
	draft, err := client.GetTableDraft(ctx, u.ID)
	if err != nil {
		u.Detail = fmt.Sprintf("not compared: your draft of %s could not be read (%v)", u.ID, err)
		return
	}
	liveRow, err := client.GetTable(ctx, u.ID)
	if draft != nil {
		u.Detail = fmt.Sprintf("a draft of %s is open, and apply's publish commits it", u.ID)
		if err == nil {
			tags, _ := metricTagStatus(ctx, client, store, file, liveRow)
			withTagsChange(u, tags)
		} else if file.File.Tags != nil {
			withTagsChange(u, &tagStatus{State: tagStateUnread, Reason: err.Error()})
		}
		return
	}
	if err != nil || liveRow.Kind != api.TableKindMetric {
		u.Detail = fmt.Sprintf("not compared: %s could not be read as a metric", u.ID)
		return
	}
	recordedID, liveBase, declared := store.metricSeen(file.Path)
	if recordedID != file.MetricID {
		liveBase, declared = "", ""
	}
	if metricDefinitionMoved(liveBase, liveRow, file) {
		refuseUnit(u, syncReasonNotDeployed, "the live definition changed since this folder last applied it, and apply refuses to overwrite it")
		return
	}
	if metricHeld(file, declared, metricNeedsRename(file, liveRow, nil), nil, liveRow, true) {
		u.Action, u.Detail = string(applyActionUnchanged), "the live metric already holds this file"
	} else {
		u.Detail = "the live metric differs from this file"
	}
	tags, _ := metricTagStatus(ctx, client, store, file, liveRow)
	withTagsChange(u, tags)
}

// docsUnits is one unit per docs file (tables/<alias>.json), answered on
// pushOneTableDocs' terms.
func docsUnits(ctx context.Context, client *api.Client, f *folder, store liveHashes) []syncApplyUnitReport {
	units, files := listDocsUnits(f)
	for i, file := range files {
		u := &units[i]
		switch {
		case file.Problem != "":
			// listDocsUnits refused it.
		case file.TableID == "":
			// A tags file whose table the push creates: every tag is an add.
			tags, _ := tagStatusOf(ctx, client, tableTaggedFile(file), tagRecord{}, false)
			withTagsChange(u, tags)
		case file.Docs.Empty():
			u.Action, u.Detail = string(applyActionUnchanged), "declares nothing, so nothing is sent"
			var row *api.Table
			if file.Tags != nil {
				row, _ = client.GetTable(ctx, file.TableID)
			}
			tags, _ := tableTagStatus(ctx, client, tableTaggedFile(file), store.tagRecordOf(file.Path, file.TableID), row)
			withTagsChange(u, tags)
		default:
			row, err := client.GetTable(ctx, file.TableID)
			switch {
			case err != nil:
				u.Detail = fmt.Sprintf("not compared: %s could not be read (%v)", file.TableID, err)
			case docsUnchangedSinceRecorded(store, file, row) || docsHeldExactly(file.Docs, row):
				u.Action, u.Detail = string(applyActionUnchanged), "the table already says what this file says"
			case docsLanded(file.Docs, row):
				u.Detail = "the table's documentation differs from this file" + unmeasuredColumnsNote
			default:
				u.Detail = "the table's documentation differs from this file"
			}
			tags, _ := tableTagStatus(ctx, client, tableTaggedFile(file), store.tagRecordOf(file.Path, file.TableID), row)
			withTagsChange(u, tags)
		}
	}
	return units
}

// listDocsUnits is the units of a folder's docs files before any comparison
// with live, the one listing a dry run and a real apply share; files is
// parallel to units.
func listDocsUnits(f *folder) (units []syncApplyUnitReport, files []tableDocsSidecar) {
	read, err := readTableDocsSidecars(f.Root)
	if err != nil {
		return nil, nil
	}
	files = resolveTableDocsSidecars(f, read)
	units = make([]syncApplyUnitReport, len(files))
	for i, file := range files {
		units[i] = syncApplyUnitReport{Path: file.Path, ID: file.TableID, Action: string(applyActionUpdate)}
		switch {
		case file.Problem != "":
			refuseUnit(&units[i], syncReasonNotDeployed, file.Problem)
		case file.TableID == "":
			units[i].Detail = file.SQLPath + " has no table yet, so its tags wait for it"
		}
	}
	return units, files
}

// checksUnits is one unit per checks file (checks/<stem>.json) — and per one
// the folder no longer holds — answered on applyTableChecks' terms.
func checksUnits(ctx context.Context, client *api.Client, f *folder, store liveHashes, local map[string]string) []syncApplyUnitReport {
	units, files := listChecksUnits(f, store, local)
	for i, file := range files {
		u := &units[i]
		if file.Deleted || file.Problem != "" || u.ID == "" {
			continue
		}
		rows, err := client.ListTableChecks(ctx, u.ID)
		if err != nil {
			u.Detail = fmt.Sprintf("not compared: the checks on %s could not be read (%v)", u.ID, err)
			continue
		}
		plan := planTableChecks(file.File.Checks, rows, managedChecksOf(store, file.Path, u.ID), checksClaim{})
		if checksPlanWritesNothing(file.File.Checks, plan) {
			u.Action, u.Detail = string(applyActionUnchanged), "the table's checks already say what this file says"
		} else {
			u.Detail = "the table's checks differ from this file"
		}
	}
	return units
}

// listChecksUnits is the units of a folder's checks files, a removed one
// included, before any comparison with live: the one listing a dry run and a
// real apply share; files is parallel to units.
func listChecksUnits(f *folder, store liveHashes, local map[string]string) (units []syncApplyUnitReport, files []pipelineChecksFile) {
	read, err := readChecksFiles(f.Root, local)
	if err != nil {
		return nil, nil
	}
	files = withDeletedChecksFiles(read, store)
	units = make([]syncApplyUnitReport, len(files))
	for i, file := range files {
		tableID := file.TableID
		if !file.Deleted {
			tableID = f.Binding.Tables[file.SQLPath]
		}
		units[i] = syncApplyUnitReport{Path: file.Path, ID: tableID, Action: string(applyActionUpdate)}
		switch {
		case file.Deleted:
			units[i].Detail = "gone from this folder, so apply looks for the checks it created"
		case file.Problem != "":
			refuseUnit(&units[i], syncReasonChecksNotApplied, file.Problem)
		case tableID == "":
			units[i].Detail = fmt.Sprintf("%s has no table yet, so its checks wait for it", file.SQLPath)
		}
	}
	return units, files
}

// compareAutomationUnits makes the comparison for an automation folder's units,
// over the push's own one listing of the stack's feature.
func compareAutomationUnits(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	files, _, err := readLocalFiles(f.Root, f.Kind)
	if err != nil {
		return
	}
	rows, listErr := plan.automationRows(ctx)
	for i := range line.Units {
		u := &line.Units[i]
		if u.Action != string(applyActionUpdate) && u.Action != string(applyActionCreate) {
			continue
		}
		if file, err := parseAutomationFile(u.Path, files[u.Path]); err == nil {
			if err := refuseTagsWithNoStack(f, map[string]*automationFile{u.Path: file}); err != nil {
				refuseUnit(u, syncReasonNotDeployed, err.Error())
				continue
			}
		}
		if u.Action != string(applyActionUpdate) {
			continue
		}
		prior := u.Detail
		if listErr != nil {
			u.Detail = fmt.Sprintf("not compared: the automations of %s could not be read (%v)", f.Binding.FeatureID, listErr)
			keepPriorDetail(u, prior)
			continue
		}
		switch held, refusal, ok := automationHeldLive(f, u.Path, files[u.Path], u.ID, rows); {
		case !ok:
			u.Detail = "not compared: the file could not be read as an automation"
		case refusal != "":
			refuseUnit(u, syncReasonNotDeployed, refusal)
			continue
		case held:
			u.Action, u.Detail = string(applyActionUnchanged), "the live automation already holds this file"
		default:
			u.Detail = "the live automation differs from this file"
		}
		if file, err := parseAutomationFile(u.Path, files[u.Path]); err == nil {
			tags, _ := tagStatusOf(ctx, f.client(), automationTaggedFile(u.Path, file, u.ID), f.tagRecordOf(u.Path, u.ID), true)
			withTagsChange(u, tags)
		}
		keepPriorDetail(u, prior)
	}
}

// compareAgentUnits reads each Agent an update or adopt unit names and says
// what apply would do with it, and refuses what the dry run and propose cannot
// promise: a file whose references or prompt no run of this stack resolves, a
// change the caller cannot take live, and one nothing can say whether they
// can. A create is refused when nothing can say whether the caller may create
// it here (the plan refuses one the server would).
func compareAgentUnits(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	ap, err := readAgentPlan(f, "compared")
	if err != nil {
		return
	}
	client := f.client()
	for i := range line.Units {
		u := &line.Units[i]
		file := ap.parsed[u.Path]
		switch u.Action {
		case string(applyActionCreate):
			if f.managed != nil && f.managed.canWrite == nil {
				refuseUnit(u, syncReasonCannotTell, "this Ronja did not say whether you may write the feature, which creating an Agent from a folder needs — nothing can tell whether the apply would land it. Update Ronja, or have an Admin apply it")
				continue
			}
			if file == nil {
				continue
			}
			_, err := resolveAgentFile(f, file)
			if refusal := agentRefusal(err); refusal != "" {
				refuseUnit(u, syncReasonNotDeployed, refusal)
			}
			continue
		case string(applyActionUpdate), string(applyActionAdopt):
			// An adopt writes exactly what an update does, so it is compared
			// and decided as one.
		default:
			continue
		}
		prior := u.Detail
		if file == nil {
			continue
		}
		wire, err := resolveAgentFile(f, file)
		if refusal := agentRefusal(err); refusal != "" {
			refuseUnit(u, syncReasonNotDeployed, refusal)
			continue
		}
		row, rerr := plan.agentRow(ctx, u.ID)
		if rerr != nil {
			u.Detail = fmt.Sprintf("not compared: Agent %s could not be read (%v)", u.ID, rerr)
			keepPriorDetail(u, prior)
			continue
		}
		changed, _ := agentDelta(file, wire, row)
		var pending *agentResolveError
		// A pending reference names a row that does not exist yet, which the
		// live Agent cannot hold.
		if errors.As(err, &pending) && pending.referencesPending && !slices.Contains(changed, "references") {
			changed = append(changed, "references")
		}
		_, seen := f.Lock.AgentSeen(f.Stack, u.Path)
		tags, _ := tagStatusOf(ctx, client, agentTaggedFile(u.Path, file, u.ID), f.tagRecordOf(u.Path, u.ID), true)
		switch {
		case len(changed) == 0:
			u.Action, u.Detail = string(applyActionUnchanged), "the live Agent already holds this file"
			withTagsChange(u, tags)
		case seen == "":
			refuseUnit(u, syncReasonNoDriftAnchor, fmt.Sprintf("no drift anchor for Agent %s, and it differs from the file in %s: `ronja sync pull`, or bring the files in line with it", u.ID, strings.Join(changed, ", ")))
			continue
		case seen != row.Stamp():
			again := "applying"
			if planningProposal {
				again = "proposing"
			}
			refuseUnit(u, syncReasonNotDeployed, "this Agent changed in Ronja since this folder last applied it: commit your change, `ronja sync pull`, then check `git diff` before "+again+" again")
			continue
		case row.CanDecideChange == nil:
			refuseUnit(u, syncReasonCannotTell, fmt.Sprintf("Ronja could not say whether your change to Agent %s would go live (it differs in %s), so nothing can promise this unit. %s", u.ID, strings.Join(changed, ", "), agentDecideDetail))
			continue
		case !*row.CanDecideChange:
			refuseUnit(u, syncReasonNeedsDecision, fmt.Sprintf("your change to Agent %s (%s) would not go live: someone else must decide it. %s", u.ID, strings.Join(changed, ", "), agentDecideDetail))
			continue
		default:
			u.Detail = "the live Agent differs from this file in " + strings.Join(changed, ", ")
			withTagsChange(u, tags)
		}
		keepPriorDetail(u, prior)
	}
}

// agentRefusal is what of resolveAgentFile's error no run of this stack
// resolves, as the apply would refuse it; "" for none, or for an error whose
// every reference is to a row this run creates first.
func agentRefusal(err error) string {
	var failed *agentResolveError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &failed):
		return failed.refusal()
	}
	return err.Error()
}

// refuseUnit marks a unit the apply would refuse, on the push's own terms, so
// the dry run says so (refuseCompared) rather than calling it an update.
func refuseUnit(u *syncApplyUnitReport, reason, detail string) {
	u.Action, u.Reason, u.Detail = string(applyActionRefuse), reason, detail
}

// refuseCompared turns a compared folder whose units include one the apply
// would refuse into the refusal the apply would report: the folder is
// refused, under the first such unit's reason. False when there is none.
//
// A checks file is the one refusal that holds nothing else back: apply
// publishes the tables and then reports checks_not_applied. When every refused
// unit is a checks file, the line says what publishes and that the checks
// would not apply, not that apply refuses the folder's files.
func refuseCompared(kind wfdir.Kind, line *syncApplyFolderReport) bool {
	var refused []string
	reason, checksOnly := "", true
	for _, u := range line.Units {
		if u.Action != string(applyActionRefuse) {
			continue
		}
		reason = cmp.Or(reason, u.Reason)
		checksOnly = checksOnly && u.Reason == syncReasonChecksNotApplied
		refused = append(refused, u.Path+": "+u.Detail)
	}
	if len(refused) == 0 {
		return false
	}
	line.Verdict, line.Reason = verdictRefused, reason
	if checksOnly {
		line.Detail = fmt.Sprintf("%s; then the checks would not apply — %s:\n%s",
			describeCompared(kind, line.Units, line.Claims), agree(len(refused), "apply cannot use this checks file", "apply cannot use these checks files"), strings.Join(refused, "\n"))
		return true
	}
	line.Detail = fmt.Sprintf("apply would refuse %s:\n%s", agree(len(refused), "this file", "these files"), strings.Join(refused, "\n"))
	return true
}

// keepPriorDetail keeps what the plan had already said about a unit — that
// apply claims it for this folder, say (markManagedUnits) — after the
// comparison's own sentence.
func keepPriorDetail(u *syncApplyUnitReport, prior string) {
	prior = strings.TrimPrefix(strings.TrimSpace(prior), "— ")
	if prior == "" || prior == u.Detail {
		return
	}
	if u.Detail == "" {
		u.Detail = prior
		return
	}
	u.Detail += " — " + prior
}

// describeCompared is a compared folder's one-line summary, from its units and
// the claims apply records for it (claims).
//
// A declared move or removal is not a file that differs from what is live, and
// a claim is not a write to any row: each is named for what it is, so "nothing
// to push or publish" stays true of the rows and the records are still said.
func describeCompared(kind wfdir.Kind, units []syncApplyUnitReport, claims int) string {
	changing, creates, moves, removes, files := 0, 0, 0, 0, 0
	for _, u := range units {
		switch applyAction(u.Action) {
		case applyActionRefuse:
			// Said apart by refuseCompared: a checks file apply cannot use
			// is not a file it pushes.
			continue
		case applyActionMove:
			moves++
			continue
		case applyActionRemove:
			removes++
			continue
		case applyActionUnchanged:
		case applyActionCreate:
			creates++
		default:
			changing++
		}
		files++
	}
	verb := "push and publish"
	if kind.Name == wfdir.KindAutomation || kind.Name == wfdir.KindAgent {
		verb = "write"
	}
	var records []string
	if moves > 0 {
		records = append(records, fmt.Sprintf("records %d declared %s", moves, plural(moves, "move")))
	}
	if removes > 0 {
		records = append(records, fmt.Sprintf("stops managing %d declared %s, leaving %s as %s", removes, plural(removes, "removal"), agree(removes, "its row", "their rows"), agree(removes, "it is", "they are")))
	}
	records = append(records, claimsRecorded(claims)...)
	if changing+creates == 0 {
		nothing := "push or publish"
		if kind.Name == wfdir.KindAutomation || kind.Name == wfdir.KindAgent {
			nothing = verb
		}
		out := fmt.Sprintf("nothing to %s: the live rows already hold this folder", nothing)
		if len(records) > 0 {
			out += "; apply " + joinAnd(records)
		}
		return out
	}
	var parts []string
	if changing > 0 {
		parts = append(parts, fmt.Sprintf("%s %d of its %d %s, which differ from what is live", verb, changing, files, plural(files, "file")))
	}
	if creates > 0 {
		parts = append(parts, fmt.Sprintf("create %d new %s (--allow-create)", creates, plural(creates, "row")))
	}
	out := "would " + joinAnd(parts)
	if len(records) > 0 {
		out += "; it also " + joinAnd(records)
	}
	return out
}

// claimsRecorded says what apply records for rows the lock names and the
// server holds no claim for (managedBackfill) — writes to Ronja's records,
// never to a row.
func claimsRecorded(claims int) []string {
	if claims == 0 {
		return nil
	}
	return []string{fmt.Sprintf("records %d %s in Ronja for %s this folder's lock names (no row is written)", claims, plural(claims, "claim"), agree(claims, "a row", "rows"))}
}
