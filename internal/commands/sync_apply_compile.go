package commands

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// compilePlannedApp asks POST /dataapp/compile, which saves nothing, whether
// the app a data-app folder's push would write compiles, so the dry run
// refuses what the deploy's draft build would refuse after the approval.
func compilePlannedApp(ctx context.Context, plan *plannedFolder) {
	line, f := &plan.line, plan.f
	if f.Kind.Name != wfdir.KindDataApp || line.preview == nil || !f.gateApplies() || !deployWrites(plan) {
		return
	}
	in := api.DataAppCompileInput{
		FeatureID: f.Binding.FeatureID, DataAppID: f.Binding.DataAppID, Entrypoint: f.Manifest.Entrypoint,
		Files: line.preview.Files, Access: line.preview.Access, Pending: compilePending(plan.pending, plan.newFolders),
	}
	if f.Manifest.AllowedFolders != nil {
		folders := declaredAppFolders(f.Manifest)
		in.AllowedFolders = &folders
	}
	answer, err := compileWaitingWhileBusy(ctx, f.client(), in)
	var busy *api.BusyError
	status := api.StatusOf(err)
	switch {
	case err == nil && answer.Compiled:
		for _, w := range answer.Warnings {
			line.Notes = append(line.Notes, formatLintWarning(w))
		}
	case err == nil:
		message := "the server gave no reason"
		if answer.CompileError != nil {
			message = answer.CompileError.Message
		}
		line.Verdict, line.Reason, line.Detail = verdictRefused, syncReasonNotDeployed, "the app does not compile: "+message
	case errors.As(err, &busy):
		line.Verdict, line.Reason, line.Detail = verdictUnknown, syncReasonUnanswered, "could not compile now: this Ronja is compiling other apps; try again"
	case status == http.StatusNotFound && api.WireCodeOf(err) == api.DataAppNotFoundCode:
		line.Verdict, line.Reason, line.Detail = verdictRefused, syncReasonLost, appGone(f, f.Binding.DataAppID).Error()
	case noRoute(err):
		line.Notes = append(line.Notes, "not compiled: this Ronja cannot compile an app without saving it; the deploy compiles it")
	case status >= 400 && status < 500:
		line.Verdict, line.Reason, line.Detail = verdictRefused, syncReasonNotDeployed, cmp.Or(api.CodeOf(err), err.Error())
	default:
		line.Verdict, line.Reason, line.Detail = verdictUnknown, syncReasonUnanswered, "could not compile the app (POST /dataapp/compile): "+err.Error()
	}
}

// compileWaitingWhileBusy is the compile, waited out at most
// maxCompileBusyWaits times while the server is busy, for no more than
// maxCompileBusyWait in all: a proposal's check has 60 s.
func compileWaitingWhileBusy(ctx context.Context, client *api.Client, in api.DataAppCompileInput) (*api.DataAppCompileResult, error) {
	var waited time.Duration
	for waits := 0; ; waits++ {
		answer, err := client.CompileDataApp(ctx, in)
		var busy *api.BusyError
		if !errors.As(err, &busy) || waits == maxCompileBusyWaits {
			return answer, err
		}
		wait := compileRetryWait(busy.RetryAfter, waited)
		if wait <= 0 {
			return answer, err
		}
		select {
		case <-ctx.Done():
			return answer, err
		case <-time.After(wait):
		}
		waited += wait
	}
}

const (
	maxCompileBusyWaits = 3
	maxCompileBusyWait  = 20 * time.Second
)

// compileRetryWait is how long a busy compile is waited out next: what the
// server asks, 5 s when it asks nothing, at most 10 s, and only what is left
// of maxCompileBusyWait after waited.
func compileRetryWait(retryAfter, waited time.Duration) time.Duration {
	return min(cmp.Or(retryAfter, 5*time.Second), 10*time.Second, maxCompileBusyWait-waited)
}

// compilePending is what an app's compile reads as rows this run creates
// first: the tables, Agents and workflows pending by alias, which its access
// and files may name, and folders, the Folders it creates that the app's
// Folder list names (appFolderPending).
func compilePending(pending []addressPending, folders []api.PendingName) []api.PendingName {
	var out []api.PendingName
	for _, p := range pending {
		switch p.Kind {
		case markers.KindTable, markers.KindAgent, markers.KindWorkflow:
			out = append(out, api.PendingName{Kind: p.Kind, Alias: p.Alias})
		}
	}
	return append(out, folders...)
}

// appFolderPending are the entries of a data-app folder's Folder list that
// name, in the app's own feature, a Folder this run creates (planNamedFolders),
// each by its entry's spelling as the compile is sent it.
func appFolderPending(f *folder, named []*plannedNamedFolder) []api.PendingName {
	if f == nil || f.Kind.Name != wfdir.KindDataApp {
		return nil
	}
	var out []api.PendingName
	for _, e := range declaredAppFolders(f.Manifest) {
		created := slices.ContainsFunc(named, func(p *plannedNamedFolder) bool {
			return p.missing && p.feature == f.Binding.FeatureID && strings.EqualFold(strings.TrimPrefix(e.Folder, "/"), p.name)
		})
		if created && !slices.ContainsFunc(out, func(n api.PendingName) bool { return n.Alias == e.Folder }) {
			out = append(out, api.PendingName{Kind: markers.KindFolder, Alias: e.Folder})
		}
	}
	return out
}
