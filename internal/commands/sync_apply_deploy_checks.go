package commands

import (
	"fmt"
	"slices"
	"strings"
)

// deployWrites reports a dry-run folder the deploy would write, which is the
// one its deploy checks judge: its line plans, or only the proposer's own
// draft holds it (which propose lets through), and a unit creates or updates
// its row, or adopts one live does not hold already.
func deployWrites(plan *plannedFolder) bool {
	line := &plan.line
	if line.Verdict != verdictApplied && heldOnlyByOwnDrafts(*line) == nil {
		return false
	}
	return slices.ContainsFunc(line.Units, func(u syncApplyUnitReport) bool {
		return givesWrites(u) && (u.Action != string(applyActionAdopt) || !plan.liveHolds)
	})
}

// judgePlannedValidation judges the plan-time gate's validate as the push's
// step 3 would, for a workflow folder the deploy writes: it does not validate
// a folder live already holds.
func judgePlannedValidation(plan *plannedFolder) {
	line := &plan.line
	if plan.f.validation == nil || !deployWrites(plan) {
		return
	}
	v := judgeValidation(plan.f.validation, true, plan.pending)
	for _, f := range v.admitted {
		line.Notes = append(line.Notes, fmt.Sprintf("%s: %s — not refused here: it names its row by a name or an alias this list may create first; the deploy refuses it otherwise", findingPath(f), f.Message))
	}
	switch {
	case v.refusal != "":
		line.Verdict, line.Reason, line.Detail = verdictRefused, syncReasonNotDeployed, v.refusal
	case len(v.dropped) > 0:
		line.Verdict, line.Reason = verdictRefused, syncReasonNotDeployed
		line.Detail = fmt.Sprintf("%d binding(s) would be DROPPED — %s: the deploy saves the workflow without them and then refuses it. Make them reachable first",
			len(v.dropped), strings.Join(v.dropped, "; "))
	}
}
