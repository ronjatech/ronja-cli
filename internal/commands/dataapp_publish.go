package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
	"github.com/spf13/cobra"
)

// `ronja app publish` takes your draft live — or, when you may not, asks an
// admin to.
//
// The two-outcome honesty is the point, and it is the same one `wf publish`
// makes: a non-admin publishing a draft of an app in a shared feature cannot
// commit it, and reporting "published" when what actually happened was "an admin
// now has a review request" is the kind of lie people discover a week later.
//
// What is different here is the compile gate. commitDraftInTx refuses a draft
// whose validated_at is NULL, because committing one would publish a bundle that
// is not its source — so publish CHECKS first and refuses locally with the
// diagnostics, rather than letting the server answer with an error about a
// column.
func newDataAppPublishCmd() *cobra.Command {
	var noRequestReview bool
	cmd := &cobra.Command{
		Use:   "publish",
		Short: "Publish your draft, or submit it for review",
		Long: `Publish your draft, or submit it for review.

What happens depends on the app's feature:

  your own feature        the draft is committed and goes live
  a shared feature        an admin or a maintainer of the feature commits it:
                          as one, the draft is committed; otherwise it is
                          submitted for review and you are told so
  a shared feature, and   an admin or a maintainer approves the app itself, so
  never published yet     anyone else's is submitted for approval and you are
                          told so

--no-request-review turns the second case into an error instead of a review
request, which is what CI wants when a merge is expected to land directly.

Agents: ship with ` + "`ronja propose`" + `, the recommended way for an agent to
ship an adopted folder; the person this login belongs to approves it in Ronja,
which then deploys it as them.

The draft must compile. A data app that does not compile cannot be published —
the live app would otherwise keep serving its previous bundle while claiming to
be the new code — so publish checks first and shows you the diagnostics. A new
app, and a draft of an app that has an icon, must also have an icon, icon.svg at
its root (the rules are in the data-apps-icon skill); the server refuses one
without.

Push first: publish sends what is already on the server, and warns when the
folder has local changes that are not in the draft.`,
		Args: folderNoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveDeployInstance(false)
			if err != nil {
				return err
			}
			f, err := openFolderForDeploy(cmd.Context(), resolved, wfdir.DataAppKind)
			if err != nil {
				return err
			}
			result, err := runAppPublish(cmd.Context(), f, noRequestReview, false)
			printManagedNotices(f.notices)
			var refused publishedByOtherRefusal
			if flagJSON && errors.As(err, &refused) {
				if emitErr := emitJSON(refused.report(f)); emitErr != nil {
					return emitErr
				}
			}
			// A publish that landed and whose tags did not still reports.
			if result == nil {
				return err
			}
			result.ManagedInGit = f.notices
			if flagJSON {
				if emitErr := emitJSON(result); emitErr != nil {
					return emitErr
				}
				return err
			}
			printAppPublishReport(result)
			return err
		},
	}
	cmd.Flags().BoolVar(&noRequestReview, "no-request-review", false,
		"fail instead of submitting the draft for admin review")
	return cmd
}

type appPublishResult struct {
	Outcome   string `json:"outcome"`
	DataAppID string `json:"dataAppID"`
	DraftID   string `json:"draftID"`
	// Detail is a human sentence about what actually happened.
	Detail string `json:"detail,omitempty"`
	// AppURL is where to look at the result, on a publish that went live — as
	// the SERVER reported it on the row, never templated from the instance URL
	// (which is the API origin; see printResourceURL). Omitted when the instance
	// has no configured frontend origin, which is silent, not an error.
	//
	// ⚠️ That omission is a CHANGE to a shipped --json shape. The field used to
	// be derived locally from the instance URL, so it was ALWAYS present — and
	// always pointing at the API host, i.e. wrong. `ronja app publish --json |
	// jq -r .appURL` therefore goes from a wrong string to `null` on any
	// instance with no frontend origin configured, which is every dev box and
	// every self-hosted install that has not set one.
	AppURL string `json:"appURL,omitempty"`
	Target string `json:"target,omitempty"`
	// Audience is who ends up able to open the app and what they can do once
	// they do — server-computed, printed verbatim (see api.DataAppAudience).
	// It is the thing this command never said: "published" is not an answer to
	// "who can use it", and both endings of publish need one.
	//
	// Omitted when the server did not supply it (an older instance, or a
	// hydration failure). The publish still happened.
	Audience *api.DataAppAudience `json:"audience,omitempty"`
	// Warnings is the server's guidance on the app, printed verbatim after the
	// audience sentence.
	Warnings []api.DataAppWarning `json:"warnings,omitempty"`
	// ManagedInGit is the app's `managedBy`, when a repository folder other
	// than this one deploys it (managed_notice.go).
	ManagedInGit []managedNotice `json:"managedInGit,omitempty"`
	// Tags is set on a FIRST publish only: the folder's `tags` waited for it.
	Tags *tagResult `json:"tags,omitempty"`
}

// checkDraft is `sync apply`'s publishOptions.CheckDraft.
func runAppPublish(ctx context.Context, f *folder, noRequestReview, checkDraft bool) (*appPublishResult, error) {
	client := f.client()
	parent, draft, err := resolveAppDraft(ctx, client, f, "nothing to publish")
	if err != nil {
		return nil, err
	}

	// A dirty folder is a WARNING, not a refusal: publishing the draft as it
	// stands is a perfectly reasonable thing to want. But it is also the one way
	// to publish something other than what you are looking at.
	if err := warnIfAppDirty(f); err != nil {
		return nil, err
	}

	// The WRITE GATE over the access the draft would put live — the server's
	// copy, which the web app may have changed since this folder pushed it.
	if err := gateAppAccess(ctx, client, f, draft.DataAppAccess); err != nil {
		return nil, err
	}

	// The compile gate, checked BEFORE anything else happens.
	//
	// Asked of the server rather than read off the row we already have: a draft
	// can be stale-validated in exactly one direction that matters — the row says
	// validated, but a file has changed since — and this command's whole job is
	// to not publish source that does not compile. One request buys certainty.
	validated, verr := client.ValidateDataApp(ctx, draft.ID)
	switch {
	case verr == nil && validated.IsValidated():
		// Good to go.
	case verr != nil && api.StatusOf(verr) != 400:
		return nil, fmt.Errorf("check whether %s compiles: %w", draft.ID, verr)
	default:
		message := ""
		if verr != nil {
			message = compileMessageOf(verr, nil)
		}
		return nil, fmt.Errorf("the draft does not compile, so it cannot be published — the app would keep serving its previous version while claiming to be this one.%s\n  Run `ronja app validate` for the full diagnostics",
			formatCompileDetail(message))
	}

	result := &appPublishResult{
		DataAppID: f.Binding.DataAppID,
		DraftID:   draft.ID,
		Target:    describeTarget(f.Resolved),
	}

	// Whether this is an app's FIRST publish decides which review route even
	// exists. resolveAppDraft returns the same row as both parent and draft when
	// the app has never been published, so identity IS the test.
	//
	// The distinction is load-bearing rather than cosmetic: request-review covers
	// only a draft proposing a change to an existing live app and REFUSES a
	// parentless one, so pre-routing a first publish there is a dead end. The
	// server handles that case inside the commit — raising a proposal and
	// reporting `proposed` — which is why a first publish always commits and
	// reads the answer rather than deciding up front.
	firstPublish := parent.ID == draft.ID

	// For an EDIT draft the route is decided UP FRONT from the two facts that
	// decide it server-side — the feature's scope and the draft's canDecide (an
	// admin, or a maintainer of the feature) — rather than by trying a commit
	// and reading the rejection prose. Matching on an error message is how a
	// client silently starts doing the wrong thing the day someone rewords it.
	shared, err := featureIsShared(ctx, client, appFeatureID(parent))
	if err != nil {
		fmt.Fprintf(os.Stderr, "  Note: could not read the feature's scope (%v) — trying to commit.\n", err)
	}
	if !noRequestReview && shared && !firstPublish {
		commits, err := mayCommit(ctx, client, draft.CanDecide)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Note: could not read your role (%v) — trying to commit.\n", err)
		} else if !commits {
			review, err := client.RequestDataAppReview(ctx, draft.ID)
			if stale, ok := api.AsPublishedSinceDraft(err); ok {
				return nil, publishedSinceDraftRefusal(f, parent, stale)
			}
			if err != nil {
				return nil, fmt.Errorf("submit %s for review: %w", draft.ID, err)
			}
			result.Outcome = outcomeSubmittedForReview
			result.Detail = fmt.Sprintf("%q is in a shared feature, so an admin or a maintainer of it commits changes to it", parent.Name)
			result.Audience, result.Warnings = audienceAndWarnings(review)
			return result, nil
		}
	}

	// After the validate above, which stamps the draft and so moves its version.
	var ifVersion string
	if checkDraft {
		if ifVersion, err = checkAppDraft(ctx, client, f, draft.ID); err != nil {
			return nil, err
		}
	}
	outcome, commitErr := client.CommitDataAppDraft(ctx, draft.ID, ifVersion)
	if commitErr == nil {
		result.Audience, result.Warnings = audienceAndWarnings(outcome)
		// Nothing went live: a first publish into a shared feature by a
		// non-admin was handed to an admin as a proposal. Saying "published"
		// here is exactly the lie this command's two-outcome shape exists to
		// prevent — and there is no baseline to refresh, since the row still
		// holds the draft content that is already on disk.
		if outcome != nil && outcome.Proposed {
			result.Outcome = outcomeSubmittedForReview
			result.Detail = fmt.Sprintf("a new app in the shared feature %q needs the approval of an admin or a maintainer of it, so it was submitted for one", parent.Name)
			return result, nil
		}
		if outcome != nil {
			warnUncheckedDraftVersion("app", draft.ID, ifVersion, outcome.DraftVersionEcho)
		}
		result.Outcome = outcomePublished
		result.Detail = fmt.Sprintf("committed to %q", parent.Name)
		// The PARENT's page — which is also the app's page for a first publish,
		// since a parentless draft is promoted in place and resolveAppDraft
		// returns that one row as both halves.
		result.AppURL = parent.URL
		noteBaselineRefresh(f.Kind, refreshAppBaselineFromLive(ctx, client, f, parent.ID, anchorOnLive))
		if !firstPublish {
			return result, nil
		}
		// The tags the pushes held back while only an admin could see it.
		result.Tags = reconcileLiveTags(ctx, client, f, "", parent.ID, api.LifecycleLive)
		return result, tagsNotAppliedIn([]fileTags{{wfdir.ManifestName, result.Tags}})
	}

	// The race the up-front routing cannot close: the feature was shared, or the
	// caller's role or grant changed, between the read above and the commit — or
	// the organization disallows approving one's own draft. A first
	// publish is excluded because request-review cannot express it — its refusal
	// would replace the commit's real diagnostic with an unrelated one.
	if err := draftChangedError(draft.ID, commitErr); err != nil {
		return nil, err
	}
	if stale, ok := api.AsPublishedSinceDraft(commitErr); ok {
		return nil, publishedSinceDraftRefusal(f, parent, stale)
	}
	if noRequestReview || firstPublish || api.StatusOf(commitErr) != 400 {
		return nil, fmt.Errorf("commit %s: %w", draft.ID, commitErr)
	}
	fmt.Fprintf(os.Stderr, "  Note: the commit was refused (%v) — submitting the draft for review instead.\n", commitErr)
	review, err := client.RequestDataAppReview(ctx, draft.ID)
	if stale, ok := api.AsPublishedSinceDraft(err); ok {
		return nil, publishedSinceDraftRefusal(f, parent, stale)
	}
	if err != nil {
		return nil, fmt.Errorf("commit %s was refused (%v), and submitting it for review failed too: %w",
			draft.ID, commitErr, err)
	}
	result.Outcome = outcomeSubmittedForReview
	result.Detail = fmt.Sprintf("the commit was refused (%v), so the draft was submitted for review", commitErr)
	result.Audience, result.Warnings = audienceAndWarnings(review)
	return result, nil
}

// publishedSinceDraftRefusal is publish's answer to the server's refusal of a
// draft opened before the version now live, typed as the push's refusal so
// `sync apply` and --json report it as published_by_other. A change list's
// deploy that lost the race between its push and its publish gets the change
// list's words.
func publishedSinceDraftRefusal(f *folder, app *api.DataApp, stale *api.PublishedSinceDraft) error {
	at := stale.PublishedAt
	other := otherPublish{App: cmp.Or(app.Name, f.Binding.DataAppID),
		Version: api.DataApp{ID: stale.HeadVersionID, CreatedByName: cmp.Or(stale.PublishedBy, "someone"), CommittedAt: &at}, DraftBefore: true}
	if os.Getenv(changeListDeployEnv) == "1" {
		return changeListRefusal(&other)
	}
	return publishedByOtherRefusal{fmt.Errorf("your draft was opened before version %s (published by %s on %s): `%s push --take-over` replaces it with this folder; to continue from theirs: %s",
		stale.HeadVersionID, other.publisher(), other.publishedOn(), f.Kind.Command, continueFromTheirs(f, true, "push")), other}
}

// audienceAndWarnings is the nil-safe read of the outcome's audience and
// warnings. Both routes return the same shape, and both may omit the audience
// (an older instance, or a server-side hydration failure) — the publish still
// happened either way.
func audienceAndWarnings(outcome *api.DataAppCommitOutcome) (*api.DataAppAudience, []api.DataAppWarning) {
	if outcome == nil {
		return nil, nil
	}
	return outcome.Audience, outcome.Warnings
}

// formatCompileDetail appends the compiler's own message when there is one.
func formatCompileDetail(message string) string {
	if message == "" {
		return ""
	}
	return "\n  " + message
}

// appFeatureID is the app's feature, or "" for a nil row — the nil check
// featureIsShared cannot make for a caller holding a typed pointer.
//
// Unlike rdb.Workflow, rdb.DataApp carries no joined featureScope column, which
// is why this loop asks the feature at all.
func appFeatureID(app *api.DataApp) string {
	if app == nil {
		return ""
	}
	return app.FeatureID
}

// resolveAppDraft finds the draft a validate, publish or discard acts on,
// returning the app row alongside it.
//
// For an app that has never been published the two are THE SAME ROW — a
// parentless draft is the app. Returning it as both (where the workflow
// equivalent returns a nil parent and special-cases it) is what lets every
// caller keep one code path: the feature-scope check, the app's name and the
// `/apps/<id>` URL all read correctly off it, because it really is the app.
//
// noun prefixes the "there is nothing here" message so each command says its own
// thing about the same state.
func resolveAppDraft(ctx context.Context, client *api.Client, f *folder, noun string) (parent, draft *api.DataApp, err error) {
	if !f.Bound || f.Binding.DataAppID == "" {
		return nil, nil, fmt.Errorf("%s — this folder has no data app on %s yet; run `ronja app push` first",
			noun, f.Resolved.URL)
	}
	target, err := inspectAppTarget(ctx, client, f)
	if err != nil {
		return nil, nil, err
	}
	row := target.Row()
	if row == nil {
		return nil, nil, fmt.Errorf("%s — you have no open draft of %s; run `ronja app push` first",
			noun, target.App.ID)
	}
	if target.Draft == nil {
		// Never published: the row the binding names IS the draft.
		return row, row, nil
	}
	return target.App, target.Draft, nil
}

// refreshAppBaselineFromLive re-reads the now-live app and resets the sync
// baseline to it, reporting what went wrong when it cannot.
//
// It reports rather than prints because the CALLER decides what a failure means,
// and for every caller so far it means "note it and carry on": the server-side
// change has already happened, and failing the command afterwards would report
// something that did happen as something that did not.
func refreshAppBaselineFromLive(ctx context.Context, client *api.Client, f *folder, liveID string, anchor anchorPolicy) error {
	// Read before the files, for the version this publish made, which the
	// files then hold; a discard sees nothing new and keeps the one it had.
	seen := ""
	if anchor == anchorOnLive {
		head, err := client.DataAppHeadVersionID(ctx, liveID)
		if err != nil {
			return fmt.Errorf("re-read the current version of %s: %w", liveID, err)
		}
		seen = head
	}
	live, err := client.GetDataApp(ctx, liveID)
	if err != nil {
		return fmt.Errorf("re-read %s: %w", liveID, err)
	}
	files, err := client.ListDataAppFiles(ctx, liveID)
	if err != nil {
		return fmt.Errorf("re-read the files of %s: %w", liveID, err)
	}
	// The same gate `app clone` applies before it writes a byte, for the same
	// reason: a baseline is a promise that these paths are on disk, and a path no
	// local walk can ever produce is a promise the next status reads as a LOCAL
	// DELETION and the next push acts on by deleting the file server-side.
	if err := wfdir.CheckLocalPaths(appPathsOf(files), wfdir.DataAppKind); err != nil {
		return fmt.Errorf("the files of %s cannot all be tracked locally: %w", liveID, err)
	}
	baseline := baselineFromApp(f.Codec, live, files)
	baseline.SeenVersionID = seen
	f.State.Set(f.Baseline(), baseline)
	if err := wfdir.SaveState(f.Root, f.State); err != nil {
		return fmt.Errorf("write the local baseline: %w", err)
	}
	// And the COMMITTED anchor beside the local one, for the callers that just
	// PRODUCED the live row's current version. A discard passes keepAnchor; see
	// reanchorOnLive's ⚠️ for why.
	if anchor != anchorOnLive {
		return nil
	}
	// The applied TITLE, at the moment it is true: the publish just landed the
	// draft's title on the live app, and when that is the manifest's, it is the
	// title this folder now agrees with. Read off the row, not assumed.
	return reanchorTitleAndHead(ctx, dataAppHeadReader(client), f, liveID, live.Name)
}

func printAppPublishReport(r *appPublishResult) {
	out := os.Stdout
	defer printTagResult(out, r.Tags)
	switch r.Outcome {
	case outcomeSubmittedForReview:
		fmt.Fprintf(out, "  Submitted for review — an admin must approve it.\n")
	default:
		fmt.Fprintf(out, "  Published.\n")
	}
	if r.Detail != "" {
		fmt.Fprintf(out, "  %s\n", r.Detail)
	}
	// Who can use it, on EVERY path — the answer publish never gave. Printed
	// verbatim from the server so this loop, the app's own commit response and
	// what Ronja says in chat are one sentence, not three.
	if r.Audience != nil && r.Audience.Sentence != "" {
		fmt.Fprintf(out, "  %s\n", r.Audience.Sentence)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(out, "  %s\n", w.Message)
	}
	fmt.Fprintf(out, "\n  Data app: %s\n", r.DataAppID)
	fmt.Fprintf(out, "  Draft:    %s\n", r.DraftID)
	if r.Target != "" {
		fmt.Fprintf(out, "  Target:   %s\n", r.Target)
	}
	printResourceURL(out, reportKeyWidth, r.AppURL)
}
