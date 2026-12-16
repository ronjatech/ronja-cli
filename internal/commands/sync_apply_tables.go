package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/tablerefs"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// Under `sync apply`, each pipeline table goes live in its turn: its draft is
// written, built on the live tables it reads (those this run published
// included), and published at once, holding the tables that read it
// (`cascade=defer`), so the tables after it build on its new data. Every held
// table is released once the pipeline folders are done, an interrupt or the
// deadline included. A table reading one that did not go live is not
// attempted, naming it; what went live before stays live. The order and the
// rebuild-only tables are planned in sync_apply_tables_plan.go.

// tableDeploy is one run's tables: what their commits hold, and which did not
// go live.
type tableDeploy struct {
	holds []tableHold
	// failed is each table of the run that did not go live, by id.
	failed map[string]notLiveTable
	// older is why the run publishes nothing more: a commit answered by a
	// server too old to say whether it held the readers. olderAt is that
	// table's address.
	older, olderAt string
	// rebuild is each pipeline folder's rebuild-only files, by its path, with
	// the addresses each reads that change (runTables.rebuildOnly), made once
	// before the first publish.
	rebuild map[string]map[string][]string
}

// tableHold is a commit sent to hold its table's readers, by the client of
// the server it was sent to. unanswered is one whose answer never came, which
// may hold them.
type tableHold struct {
	client      *api.Client
	server      spaceLatchKey
	id, address string
	unanswered  bool
}

// notLiveTable is a table that did not go live: its address, and, when it was
// not attempted, the failed table it waited on, or, with older, the table an
// older Ronja answered, which was published. failure is what befell the
// failed table, when it is more than that it failed.
type notLiveTable struct {
	address, root string
	older         bool
	failure       string
}

func (n notLiveTable) waitedOn() string {
	failed := cmp.Or(n.failure, "failed")
	switch {
	case n.older:
		return "waits on " + n.root + ", published by a Ronja older than this CLI, so nothing after it was published"
	case n.root == "":
		return "waits on " + n.address + ", which " + failed
	}
	return "waits on " + n.address + ", which waits on " + n.root + ", which " + failed
}

type tableDeployKey struct{}

func withTableDeploy(ctx context.Context, d *tableDeploy) context.Context {
	return context.WithValue(ctx, tableDeployKey{}, d)
}

func tableDeployFrom(ctx context.Context) *tableDeploy {
	d, _ := ctx.Value(tableDeployKey{}).(*tableDeploy)
	return d
}

func newTableDeploy() *tableDeploy {
	return &tableDeploy{failed: map[string]notLiveTable{}}
}

// planRun plans the run's rebuild-only tables before its first publish, and
// records as not live each table between two changed ones whose comparison
// with live failed, so the tables after it are held back unless its own push
// publishes it.
func (d *tableDeploy) planRun(ctx context.Context, rt *runTables) {
	if d == nil {
		return
	}
	var uncompared map[string]syncApplyUnitReport
	d.rebuild, uncompared = rt.rebuildOnly(ctx)
	for address, u := range uncompared {
		d.failed[u.ID] = notLiveTable{address: address, failure: "could not be compared with live: " + u.notCompared}
	}
}

// folderTables is one pipeline folder's part of the run.
type folderTables struct {
	run    *tableDeploy
	folder string
	server spaceLatchKey
	failed map[string]notLiveTable
	// rebuildOnly is each file the run leaves unchanged between two it
	// changes, with the addresses it reads that change (planRebuildOnly).
	rebuildOnly map[string][]string
	// published is each draft published in its turn.
	published []pipelinePublishedFile
}

// inFolder is plan's part of the run, nil without a run.
func (d *tableDeploy) inFolder(plan *plannedFolder) *folderTables {
	if d == nil {
		return nil
	}
	f := plan.f
	return &folderTables{run: d, folder: plan.line.Path, failed: map[string]notLiveTable{}, rebuildOnly: d.rebuild[plan.line.Path],
		server: spaceLatchKey{url: f.Key.URL, tenantID: f.Key.TenantID, spaceID: f.stackSpaceID()}}
}

// afterTurn records each table plan's folder was to create, update or
// rebuild and did not put live as not live, once its turn is over, so a table
// reading it in a later folder is held back: the folder may have been refused
// before it ran.
func (d *tableDeploy) afterTurn(plan *plannedFolder) {
	if d == nil {
		return
	}
	for _, u := range plan.line.Units {
		planned := d.rebuild[plan.line.Path][u.Path] != nil ||
			(path.Ext(u.Path) == ".sql" && (u.Action == string(applyActionCreate) || u.Action == string(applyActionUpdate)))
		if !planned || u.ID == "" || u.Outcome == unitOutcomeApplied {
			continue
		}
		if _, failed := d.failed[u.ID]; !failed {
			d.failed[u.ID] = notLiveTable{address: path.Join(plan.line.Path, u.Path)}
		}
	}
}

// wentLive reports file's draft published in its turn.
func (t *folderTables) wentLive(file string) bool {
	return t != nil && slices.ContainsFunc(t.published, func(p pipelinePublishedFile) bool { return p.Path == file })
}

// withRebuilds is targets and every rebuild-only file.
func (t *folderTables) withRebuilds(targets []string) []string {
	if t == nil {
		return targets
	}
	for _, file := range slices.Sorted(maps.Keys(t.rebuildOnly)) {
		if !slices.Contains(targets, file) {
			targets = append(targets, file)
		}
	}
	return targets
}

func (t *folderTables) rebuilds(file string) bool {
	return t != nil && t.rebuildOnly[file] != nil
}

// holdBack answers why file is not attempted, recording it as not live, or ""
// to push it.
func (t *folderTables) holdBack(codec pipelineCodec, file, tableID, content string) string {
	if t == nil {
		return ""
	}
	if t.run.older != "" {
		t.fail(file, tableID, notLiveTable{root: t.run.olderAt, older: true})
		return t.run.older
	}
	up, held := t.failedInput(codec, file, content)
	if !held {
		return ""
	}
	t.fail(file, tableID, notLiveTable{root: cmp.Or(up.root, up.address), older: up.older, failure: up.failure})
	return up.waitedOn()
}

// failedInput is a table file reads that did not go live in the run: one of
// its folder, or one of another folder by id.
func (t *folderTables) failedInput(codec pipelineCodec, file, content string) (notLiveTable, bool) {
	for _, up := range codec.folderUpstreams(content) {
		if n, ok := t.failed[up]; ok {
			return n, true
		}
	}
	if wire, err := codec.toWire(file, content); err == nil {
		for _, id := range tablerefs.DeriveInputModels(wire) {
			if n, ok := t.run.failed[id]; ok {
				return n, true
			}
		}
	}
	return notLiveTable{}, false
}

// fail records file as not live, as n says, at its address.
func (t *folderTables) fail(file, tableID string, n notLiveTable) {
	n.address = path.Join(t.folder, file)
	t.failed[file] = n
	if tableID != "" {
		t.run.failed[tableID] = n
	}
}

// publish publishes the draft a push just built for file, so the tables after
// it build on its data. A file that did not build, or whose publish was
// refused, is recorded as not live, and the refusal is its push's; its draft
// is left open for the person. See BL-cbe7.
func (t *folderTables) publish(ctx context.Context, client *api.Client, f *folder, codec pipelineCodec, inst *wfdir.InstanceState,
	local map[string]string, file pipelineFileResult) pipelineFileResult {
	if t == nil || file.Outcome == pushOutcomeUpToDate || file.Outcome == pushOutcomeNotAttempted {
		return file
	}
	if file.Outcome != pushOutcomePushed {
		t.fail(file.Path, file.TableID, notLiveTable{})
		return file
	}
	pub := publishOneTable(ctx, client, f, codec, inst, file.Path, local, nil,
		publishRouting{NoRequestReview: true, CheckDraft: true, commit: t.commit})
	if pub.Outcome != outcomePublished {
		file.Outcome, file.Error = pushOutcomeRefused, "built, and not published: "+pub.Error
		t.fail(file.Path, file.TableID, notLiveTable{})
		return file
	}
	t.published = append(t.published, pub)
	delete(t.run.failed, file.TableID)
	return file
}

// unpublished is created without the tables published in their turn, whose
// data is live.
func (t *folderTables) unpublished(created map[string]bool) map[string]bool {
	if t == nil {
		return created
	}
	out := map[string]bool{}
	for file := range created {
		out[file] = !t.wentLive(file)
	}
	return out
}

// commit commits a table's draft holding the tables that read it. Ronja
// refuses the hold while the live table builds, since that build's landing
// would release it, so the commit waits for the build and tries again, at
// most commitAttempts times.
func (t *folderTables) commit(ctx context.Context, client *api.Client, file, tableID, draftID, confirmHeadVersionID, ifDraftVersion string) (api.DraftVersionEcho, error) {
	address := path.Join(t.folder, file)
	if t.run.older != "" {
		return api.DraftVersionEcho{}, errors.New(t.run.older)
	}
	echo, err := client.CommitTableDraftHoldingReaders(ctx, draftID, confirmHeadVersionID, ifDraftVersion)
	var waited error
	for attempt := 1; commitMetBuild(ctx, client, tableID, draftID, err); attempt++ {
		if attempt == commitAttempts {
			return echo, fmt.Errorf("%s was still building at each of %d commits, waiting for its build between them, so draft %s was not committed and is intact%s", tableID, commitAttempts, draftID, waitedNote(waited))
		}
		fmt.Fprintf(os.Stderr, "  Note: %s is building, and its landing would rebuild the tables that read it now — waiting for that build, then committing again.\n", file)
		_, waited = client.WaitForTableBuild(ctx, tableID)
		if ctx.Err() != nil {
			return echo, fmt.Errorf("%s was still building when %s, so draft %s was not committed and is intact", tableID, stopReason(ctx), draftID)
		}
		echo, err = client.CommitTableDraftHoldingReaders(ctx, draftID, confirmHeadVersionID, ifDraftVersion)
	}
	switch {
	case err == nil && echo.Cascade == api.CascadeDeferred:
		t.run.holds = append(t.run.holds, tableHold{client: client, server: t.server, id: tableID, address: address})
	case err == nil && echo.Cascade == "":
		t.run.older = fmt.Sprintf("Update Ronja, then apply again: the Ronja at %s answered the commit of %s without saying whether it held the tables that read it, so nothing more was published", client.BaseURL, address)
		t.run.olderAt = address
		fmt.Fprintf(os.Stderr, "  Note: %s.\n", t.run.older)
	case err == nil:
		fmt.Fprintf(os.Stderr, "  Note: %s was committed without holding the tables that read it, so they rebuild now.\n", file)
	case commitUnanswered(err):
		t.run.holds = append(t.run.holds, tableHold{client: client, server: t.server, id: tableID, address: address, unanswered: true})
	}
	return echo, err
}

// waitedNote is the end of a refusal after a wait for a build that ended in
// err, "" for none.
func waitedNote(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf(" (the last wait for its build ended: %v)", err)
}

// commitMetBuild reports a commit refused because the live table is building.
// The refusal has no code, so a 409 meeting a build is taken as it. See BL-0665.
func commitMetBuild(ctx context.Context, client *api.Client, tableID, draftID string, err error) bool {
	if api.StatusOf(err) != api.StatusConflict || draftChangedError(draftID, err) != nil {
		return false
	}
	if _, taken := api.AsNameTaken(err); taken {
		return false
	}
	return buildRunning(ctx, client, tableID)
}

// commitUnanswered reports a commit whose answer never came, which may have
// landed.
func commitUnanswered(err error) bool {
	return api.Unanswered(err) || api.IsTimeout(err) || errors.Is(err, context.Canceled)
}

// commitAttempts is how many times a commit, or a release, is tried while a
// live table builds.
const commitAttempts = 3

// publishable is what the folder's publish may still commit once one of its
// tables did not go live: each draft staged before this run whose table reads
// none that failed, and each metric this push staged whose source did not
// fail. The rest are answered with the table each waits on.
func (t *folderTables) publishable(f *folder, push *pipelinePushResult) ([]string, map[string]string) {
	waiting := map[string]string{}
	var publish []string
	local, _, err := readPipelineFiles(f.Root)
	if err != nil {
		return nil, waiting
	}
	codec := newPipelineCodec(f, local)
	for _, file := range pipelineStagedDrafts(pipelineBaseline(f)) {
		content, ok := local[file]
		if _, failed := t.failed[file]; failed || !ok {
			continue
		}
		if up, held := t.failedInput(codec, file, content); held {
			waiting[file] = up.waitedOn()
			continue
		}
		publish = append(publish, file)
	}
	for _, metric := range push.Metrics {
		if metric.Outcome != metricOutcomePushed {
			continue
		}
		if up, failed := t.run.failed[metric.SourceID]; failed {
			waiting[metric.Path] = up.waitedOn()
			continue
		}
		publish = append(publish, metric.Path)
	}
	return publish, waiting
}

// publishRest publishes what the folder still may once one of its tables did
// not go live (publishable), records the rest as not attempted, and answers
// the folder's error: the push's, then the publish's.
func (t *folderTables) publishRest(ctx context.Context, f *folder, push *pipelinePushResult, pushErr error, out *applyFolderOut) error {
	publish, waiting := t.publishable(f, push)
	for file, why := range waiting {
		out.set(file, unitOutcomeNotAttempted, why)
	}
	err := summaryOf(push, pushErr)
	if errors.As(pushErr, new(draftOpenRefusal)) {
		err = draftOpenRefusal{err}
	}
	if len(publish) == 0 {
		return err
	}
	args := make([]string, len(publish))
	for i, file := range publish {
		args[i] = filepath.Join(f.Root, filepath.FromSlash(file))
	}
	published, pubErr := runPipelinePublish(ctx, f, args, true, false, true, t.commit)
	out.pipelinePublished(published)
	if pubErr != nil && !errors.As(pubErr, new(*checksNotAppliedError)) {
		return fmt.Errorf("%w; and %w", err, summaryOf(published, pubErr))
	}
	return err
}

// withPublished is pub with the drafts published in their turn first.
func (t *folderTables) withPublished(pub *pipelinePublishResult) *pipelinePublishResult {
	if t == nil || len(t.published) == 0 {
		return pub
	}
	if pub == nil {
		return &pipelinePublishResult{Files: slices.Clone(t.published)}
	}
	pub.Files = append(slices.Clone(t.published), pub.Files...)
	pub.Nothing = false
	return pub
}

// releaseTimeout is the time a release gets past an interrupt or the run's
// deadline, so the readers it held do not wait for Ronja's own release.
const releaseTimeout = 10 * time.Second

// releaseLastSend is the part of the release's window a wait for a build
// leaves for the send after it.
const releaseLastSend = 3 * time.Second

// releaseWindow is the one context every send and wait of a release runs in,
// fixed on entry: it ends at the run's deadline or releaseTimeout from now,
// whichever is later, and a run with neither a deadline nor an interrupt
// releases on its own context.
func releaseWindow(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok && ctx.Err() == nil {
		return context.WithCancel(ctx)
	}
	until := time.Now().Add(releaseTimeout)
	if ok && deadline.After(until) {
		until = deadline
	}
	return context.WithDeadline(context.WithoutCancel(ctx), until)
}

// leaving is ctx ending room before its deadline, if it has one.
func leaving(ctx context.Context, room time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-room))
	}
	return context.WithCancel(ctx)
}

// release releases the readers the run's commits held, once, by server (its
// instance, organization and Space), at most api.MaxReleaseSet tables a call,
// so one refusal holds back the readers of every table its call names; then,
// in calls of their own, those of each commit whose answer never came: one of
// those still building refuses its call, which must not keep the others
// waiting. It answers a warning for each table whose readers were not
// released, and one for an older server.
func (d *tableDeploy) release(ctx context.Context) []syncApplyWarning {
	if d == nil {
		return nil
	}
	window, cancel := releaseWindow(ctx)
	defer cancel()
	var warnings []syncApplyWarning
	if d.older != "" {
		warnings = append(warnings, syncApplyWarning{Reason: syncWarningOlderServer, Path: d.olderAt, Detail: d.older})
	}
	var servers []spaceLatchKey
	sets := map[spaceLatchKey][2][]tableHold{}
	for _, h := range d.holds {
		set, seen := sets[h.server]
		if !seen {
			servers = append(servers, h.server)
		}
		i := 0
		if h.unanswered {
			i = 1
		}
		set[i] = append(set[i], h)
		sets[h.server] = set
	}
	d.holds = nil
	for _, server := range servers {
		for _, holds := range sets[server] {
			for chunk := range slices.Chunk(holds, api.MaxReleaseSet) {
				ids := make([]string, len(chunk))
				for i, h := range chunk {
					ids[i] = h.id
				}
				err := releaseHeld(window, chunk[0].client, ids)
				if err == nil {
					continue
				}
				fmt.Fprintf(os.Stderr, "  Note: the tables that read %s were not released (%v); Ronja releases them within about 15 minutes.\n", strings.Join(ids, ", "), err)
				for _, h := range chunk {
					warnings = append(warnings, syncApplyWarning{Reason: syncWarningReadersNotReleased, Path: h.address,
						Detail: fmt.Sprintf("the tables that read %s (%s) were held while the run published and were not released (%v), so they keep their old data until Ronja releases them, within about 15 minutes", h.address, h.id, err)})
				}
			}
		}
	}
	return warnings
}

// releaseHeld releases the readers held on ids, within ctx, the release's
// window. A release refused because a table is still building is tried again
// once that build lands; the wait leaves releaseLastSend of the window, and a
// wait cut short by it is followed by one last release.
func releaseHeld(ctx context.Context, client *api.Client, ids []string) error {
	cut := false
	var waited error
	for attempt := 1; ; attempt++ {
		err := client.ReleaseCascade(ctx, ids)
		if err == nil || api.StatusOf(err) != api.StatusConflict || attempt == commitAttempts || cut {
			if err != nil && waited != nil {
				return fmt.Errorf("%w%s", err, waitedNote(waited))
			}
			return err
		}
		wait, cancel := leaving(ctx, releaseLastSend)
		for _, id := range ids {
			if wait.Err() == nil && buildRunning(wait, client, id) {
				if _, err := client.WaitForTableBuild(wait, id); err != nil {
					waited = err
				}
			}
		}
		cut = wait.Err() != nil
		cancel()
	}
}

// The run-level warnings of the tables' release.
const (
	syncWarningReadersNotReleased = "readers_not_released"
	syncWarningOlderServer        = "older_server"
)
