package commands

import (
	"errors"

	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// applyFolderOut is what applyFolder learns beside its verdict: metric
// adoptions, the per-unit outcomes the per-file loops report, and the row each
// unit's push wrote to (path → id; "" for a workflow, data app or module).
type applyFolderOut struct {
	adopted  map[string]string
	outcomes map[string]unitOutcome
	ids      map[string]string
	// tables is a pipeline folder's part of a run that publishes each table
	// in its turn (sync_apply_tables.go); nil outside one. It is the one
	// field applyFolder is handed rather than fills in.
	tables *folderTables
}

type unitOutcome struct {
	outcome, detail string
}

func (o *applyFolderOut) set(path, outcome, detail string) {
	if o.outcomes == nil {
		o.outcomes = map[string]unitOutcome{}
	}
	o.outcomes[path] = unitOutcome{outcome: outcome, detail: detail}
}

func (o *applyFolderOut) setID(path, id string) {
	if id == "" {
		return
	}
	if o.ids == nil {
		o.ids = map[string]string{}
	}
	o.ids[path] = id
}

// automationFiles records the outcome of each file the automation loop reached.
func (o *applyFolderOut) automationFiles(push *automationPushResult) {
	if push == nil {
		return
	}
	for _, file := range push.Files {
		o.setID(file.Path, file.AutomationID)
		switch file.Outcome {
		case automationOutcomeCreated, automationOutcomeUpdated, automationOutcomeUnchanged, automationOutcomeDeleted:
			o.set(file.Path, unitOutcomeApplied, "")
		case automationOutcomeRefused:
			o.set(file.Path, unitOutcomeRefused, file.Error)
		default:
			o.set(file.Path, unitOutcomeNotAttempted, file.Error)
		}
	}
}

// pipelinePushed records each file the pipeline push refused, and each unit
// it left live with no draft: a table or metric live already held, and a docs
// sidecar, which writes to the live row. A staged unit's outcome is the
// publish's.
func (o *applyFolderOut) pipelinePushed(push *pipelinePushResult) {
	if push == nil {
		return
	}
	for _, file := range push.Files {
		o.setID(file.Path, file.TableID)
		switch file.Outcome {
		case pushOutcomeRefused, pushOutcomeBuildFailed, pushOutcomeDocsFailed:
			o.set(file.Path, unitOutcomeRefused, file.Error)
		case pushOutcomeNotAttempted:
			o.set(file.Path, unitOutcomeNotAttempted, file.Error)
		}
	}
	for _, path := range push.liveAlready {
		o.set(path, unitOutcomeApplied, "")
	}
	for _, metric := range push.Metrics {
		o.setID(metric.Path, metric.MetricID)
		if metric.Outcome == metricOutcomeUpToDate && (metric.Tags == nil || metric.Tags.Outcome != tagOutcomeFailed) {
			o.set(metric.Path, unitOutcomeApplied, "")
		}
	}
	for _, doc := range push.Docs {
		switch doc.Outcome {
		case docsOutcomeWritten, docsOutcomeUpToDate, docsOutcomeNothing:
			o.set(doc.Path, unitOutcomeApplied, "")
		}
	}
}

// pipelinePublished records each draft the pipeline publish committed, and
// each it did not, with its reason.
func (o *applyFolderOut) pipelinePublished(pub *pipelinePublishResult) {
	if pub == nil {
		return
	}
	record := func(path, outcome, reason string) {
		switch outcome {
		case outcomePublished:
			o.set(path, unitOutcomeApplied, "")
		case pushOutcomeRefused, outcomeConflict:
			o.set(path, unitOutcomeRefused, reason)
		}
	}
	for _, file := range pub.Files {
		record(file.Path, file.Outcome, file.Error)
	}
	for _, metric := range pub.Metrics {
		record(metric.Path, metric.Outcome, metric.Error)
	}
}

// settleUnitOutcomes gives each unit of a folder that ran its outcome: what
// the loop reported for it, else what the folder's result says about it.
func settleUnitOutcomes(line *syncApplyFolderReport, kind wfdir.Kind, known map[string]unitOutcome, err error) {
	var checksErr *checksNotAppliedError
	var tagsErr *tagsNotAppliedError
	sqlLive := errors.As(err, &checksErr) || errors.As(err, &tagsErr)
	for i := range line.Units {
		u := &line.Units[i]
		if o, ok := known[u.Path]; ok {
			u.Outcome, u.OutcomeDetail = o.outcome, o.detail
			continue
		}
		switch {
		case line.Verdict == verdictApplied, sqlLive && kind.Name == wfdir.KindPipeline:
			u.Outcome = unitOutcomeApplied
		case line.Verdict == verdictUnknown:
			// The instance did not answer, or the run was interrupted mid-write:
			// the write may have landed.
		case line.Reason == syncReasonInterrupted:
			u.Outcome = unitOutcomeNotAttempted
		case wfdir.KeysRowsByFile(kind):
			u.Outcome = unitOutcomeNotAttempted
		default:
			u.Outcome, u.OutcomeDetail = unitOutcomeRefused, line.Detail
		}
	}
}

// nameCreatedRows gives each create unit that went live the id of the row its
// push made. A Folder unit has no row of its own to name.
func nameCreatedRows(line *syncApplyFolderReport, ids map[string]string) {
	for i := range line.Units {
		u := &line.Units[i]
		if u.Kind == "" && u.Action == string(applyActionCreate) && u.Outcome == unitOutcomeApplied {
			u.ID = ids[u.Path]
		}
	}
}

func markUnitsNotAttempted(line *syncApplyFolderReport) {
	for i := range line.Units {
		if line.Units[i].Outcome == "" {
			line.Units[i].Outcome = unitOutcomeNotAttempted
		}
	}
}
