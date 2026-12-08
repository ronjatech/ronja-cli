package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/spf13/cobra"
)

// `ronja alerts` is a read verb outside "sync verbs yes, resource verbs no",
// admitted because it is the first step of debugging a feature (see the README,
// "Alerts"). It filters nothing itself: every flag is a query parameter the
// server checks, and --json prints the server's answer undecoded.

func newAlertsCmd() *cobra.Command {
	var state, feature, source, key, since string

	cmd := &cobra.Command{
		Use:   "alerts",
		Short: "What has gone wrong, now and before: the alerts you can see",
		Long: `What has gone wrong, now and before. Start here when something is not working.

  ronja alerts --feature <feature-id>          a feature's alerts, ongoing and past
  ronja alerts --source workflows --key <id>   one thing's alerts
  ronja alerts --state open --since 7d
  ronja alerts feature <feature-id>            whether the feature is watched, and its last 30 days

Every broken thing raises an alert, and each one stays listed after it ends,
with its error, since when, who was told and who acknowledged it. An alert is
quiet (raised and listed, telling nobody) unless its feature is watched and it
opened after the watch began; sign-ins, outposts and test alerts always tell
people. A quiet alert is as much a record of what broke as any other.

--state is open or acknowledged (alerts that tell people), quiet (open and
acknowledged alerts that tell nobody) or ended; without it every state is
listed. --source is the kind of thing (workflows, automations, table_updates,
table_checks, connections, secrets, outposts, test) and --key one thing's id
within it. --since is a time (RFC 3339) or a span back from now (30d, 12h).
The server checks each one. Newest first, at most 500.

--json prints the server's answer as it is (GET /api/v2/alerts).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveInstance()
			if err != nil {
				return err
			}
			q := url.Values{}
			for name, v := range map[string]string{"state": state, "feature": feature, "source": source, "key": key, "since": since} {
				if v = strings.TrimSpace(v); v != "" {
					q.Set(name, v)
				}
			}
			raw, err := newClient(resolved.URL, resolved.Token).Alerts(cmd.Context(), q)
			if err != nil {
				return alertsError(err, "", false)
			}
			if flagJSON {
				return emitJSON(raw)
			}
			var list api.AlertList
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("read the alerts: %w", err)
			}
			printAlerts(os.Stdout, &list)
			return nil
		},
	}

	cmd.Flags().StringVar(&state, "state", "", "open, acknowledged, quiet or ended (default: every state)")
	cmd.Flags().StringVar(&feature, "feature", "", "only this feature's alerts (its id)")
	cmd.Flags().StringVar(&source, "source", "", "only this kind of thing's alerts: workflows, automations, table_updates, table_checks, …")
	cmd.Flags().StringVar(&key, "key", "", "with --source: only this thing's alerts (its id)")
	cmd.Flags().StringVar(&since, "since", "", "only alerts open at some time since then: a time (RFC 3339) or a span such as 30d or 12h")
	cmd.AddCommand(newAlertsFeatureCmd())
	return cmd
}

func newAlertsFeatureCmd() *cobra.Command {
	var watch, off bool

	cmd := &cobra.Command{
		Use:   "feature <feature-id>",
		Short: "Whether a feature is watched, and its last 30 days; --watch watches it, --off stops",
		Long: `Whether a feature is watched, who asked and when, and every thing in it
that could alert, with whether it is broken now and how often it broke in the
last 30 days.

  ronja alerts feature <feature-id>
  ronja alerts feature <feature-id> --watch
  ronja alerts feature <feature-id> --off

--watch watches the feature: every alert in it tells people, the alerts of
things added later too, each saying who asked and when. An alert already open
stays quiet until it ends, and its thing tells people the next time it breaks.
On a feature already watched it changes nothing. Only when the person you work
for asks.

--off stops watching it: every alert in the feature is quiet at once, and
nobody already told hears more. Only on the person's explicit word.

Only an Admin, or someone with Edit or Manage on the whole feature, may watch
or stop; for a private feature, only its owner. --json prints the server's
answer as it is.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			featureID := strings.TrimSpace(args[0])
			resolved, err := resolveInstance()
			if err != nil {
				return err
			}
			client := newClient(resolved.URL, resolved.Token)
			ctx := cmd.Context()

			var raw json.RawMessage
			switch {
			case off:
				raw, err = client.StopWatchingFeature(ctx, featureID)
			case watch:
				raw, err = client.WatchFeature(ctx, featureID)
			default:
				raw, err = client.FeatureAlertSetup(ctx, featureID)
			}
			if err != nil {
				return alertsError(err, featureID, off || watch)
			}
			if flagJSON {
				return emitJSON(raw)
			}
			if off {
				fmt.Fprintf(os.Stdout, "Feature %s is not watched: every alert in it is quiet, and nobody is told.\n", featureID)
				return nil
			}
			var setup api.FeatureAlerts
			if err := json.Unmarshal(raw, &setup); err != nil {
				return fmt.Errorf("read whether the feature is watched: %w", err)
			}
			printFeatureAlerts(os.Stdout, &setup)
			return nil
		},
	}

	cmd.Flags().BoolVar(&watch, "watch", false, "watch the feature: every alert in it tells people")
	cmd.Flags().BoolVar(&off, "off", false, "stop watching the feature: its alerts are quiet at once")
	cmd.MarkFlagsMutuallyExclusive("watch", "off")
	return cmd
}

// alertsError keeps the server's sentence and adds its code, which a caller
// branches on. A 403 on a write and a 404 drop the server's prose (so neither
// can probe a hidden feature), so those name the rule themselves.
func alertsError(err error, featureID string, write bool) error {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	msg := apiErr.Code
	if msg == "" {
		msg = apiErr.Body
	}
	code := api.WireCodeOf(err)
	switch {
	case apiErr.Status == http.StatusForbidden && (code == api.InsufficientScopeCode || scopeDenied(err)):
		return err
	case apiErr.Status == http.StatusForbidden && write:
		return fmt.Errorf("refused (HTTP 403): only an Admin, or someone with Edit or Manage on the whole feature, may watch it or stop; for a private feature, only its owner")
	case apiErr.Status == http.StatusNotFound && featureID != "":
		return fmt.Errorf("no feature %s that you can read (HTTP 404)", featureID)
	case code != "" && msg != "":
		return fmt.Errorf("%s (%s, HTTP %d)", msg, code, apiErr.Status)
	}
	return err
}

func printAlerts(w io.Writer, list *api.AlertList) {
	if len(list.Alerts) == 0 {
		fmt.Fprintln(w, "No alerts.")
		return
	}
	noun := "alerts"
	if len(list.Alerts) == 1 {
		noun = "alert"
	}
	fmt.Fprintf(w, "%d %s, newest first.\n", len(list.Alerts), noun)
	for _, a := range list.Alerts {
		fmt.Fprintln(w)
		printAlert(w, a)
	}
	if list.Truncated {
		fmt.Fprintf(w, "\nOnly the newest %d are listed: narrow it with --since, --feature, or --source and --key.\n", len(list.Alerts))
	}
}

func printAlert(w io.Writer, a api.Alert) {
	ended := a.EndedAt != nil
	label := a.State
	if a.Quiet && !ended {
		label += ", quiet"
	}
	fmt.Fprintf(w, "[%s] %s\n", label, terminalSafe(a.Title))

	thing := a.Source
	if a.ResourceID != "" {
		thing += " " + a.ResourceID
	}
	if a.FeatureID != "" {
		thing += " · feature " + a.FeatureID
	}
	fmt.Fprintf(w, "  %s · alert %s\n", thing, a.ID)

	when := "broken since " + alertTime(a.BrokenSince)
	if a.Failures > 0 {
		when += fmt.Sprintf(", %d failed runs", a.Failures)
	}
	if a.LastFailureAt != nil {
		when += ", last at " + alertTime(*a.LastFailureAt)
	}
	if ended {
		when += "; ended " + alertTime(*a.EndedAt)
	}
	fmt.Fprintf(w, "  %s\n", when)

	if detail := strings.TrimSpace(terminalSafe(a.Detail)); detail != "" {
		for _, line := range strings.Split(detail, "\n") {
			fmt.Fprintf(w, "    %s\n", line)
		}
	}
	if a.LatestRunID != "" {
		fmt.Fprintf(w, "  Latest failed run: %s\n", a.LatestRunID)
	}
	if a.AcknowledgedAt != nil {
		by := terminalSafe(a.AcknowledgedBy)
		if by == "" {
			by = "someone"
		}
		fmt.Fprintf(w, "  Acknowledged by %s, %s\n", by, alertTime(*a.AcknowledgedAt))
	}
	switch {
	case a.Reason != nil:
		fmt.Fprintf(w, "  %s\n", reasonSentence(a.Reason.AskedBy, a.Reason.AskedAt, a.Reason.FeatureName))
	case a.Quiet && !ended && a.FeatureWatched:
		fmt.Fprintln(w, "  Quiet: this was already broken when the feature was watched. People are told the next time it breaks.")
	case a.Quiet && !ended:
		fmt.Fprintln(w, "  Quiet: nobody has asked Ronja to watch its feature.")
	}
	if told := toldLine(a.Deliveries); told != "" {
		fmt.Fprintf(w, "  Told: %s\n", told)
	}
}

// toldLine is each address once, with its latest status; deliveries come in
// the order the server sent them, oldest first.
func toldLine(deliveries []api.AlertDelivery) string {
	var order []string
	status := map[string]string{}
	for _, d := range deliveries {
		if _, seen := status[d.Address]; !seen {
			order = append(order, d.Address)
		}
		status[d.Address] = d.Status
	}
	parts := make([]string, 0, len(order))
	for _, addr := range order {
		name := terminalSafe(addr)
		if name == "" {
			name = "nobody"
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", name, status[addr]))
	}
	return strings.Join(parts, ", ")
}

// reasonSentence is why an alert tells people, the sentence its email and
// the Alerts tab show.
func reasonSentence(askedBy string, askedAt time.Time, feature string) string {
	return fmt.Sprintf("You are told because %s asked Ronja on %s to watch the feature '%s'.",
		terminalSafe(askedBy), askedAt.Local().Format("2006-01-02"), terminalSafe(feature))
}

func alertTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04")
}

func printFeatureAlerts(w io.Writer, f *api.FeatureAlerts) {
	name := terminalSafe(f.FeatureName)
	if name == "" {
		name = f.FeatureID
	} else {
		name += " (" + f.FeatureID + ")"
	}
	if !f.Watched {
		fmt.Fprintf(w, "Feature %s is not watched: nobody is told when something in it stops working. Its alerts are quiet: raised and listed, telling nobody.\n", name)
	} else {
		fmt.Fprintf(w, "Feature %s is watched: people are told when something in it stops working.\n", name)
		if f.AskedAt != nil {
			fmt.Fprintln(w, reasonSentence(f.AskedBy, *f.AskedAt, f.FeatureName))
		}
		if f.Waiting > 0 {
			if f.Waiting == 1 {
				fmt.Fprintln(w, "1 thing is already broken; people are told the next time it breaks.")
			} else {
				fmt.Fprintf(w, "%d things are already broken; people are told the next time they break.\n", f.Waiting)
			}
		}
	}

	fmt.Fprintln(w, "\nEverything in it that can alert, over the last 30 days:")
	if len(f.Candidates) == 0 {
		fmt.Fprintln(w, "  nothing you can read")
	} else {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  NOW\tALERTS\tFAILURES\tSOURCE\tKEY\tNAME")
		for _, c := range f.Candidates {
			now := "works"
			if c.BrokenNow {
				now = "BROKEN"
			}
			thingName := terminalSafe(c.Name)
			if c.Since != nil {
				thingName += " (new: record from " + c.Since.Local().Format("2006-01-02") + ")"
			}
			fmt.Fprintf(tw, "  %s\t%d\t%d\t%s\t%s\t%s\n", now, c.Alerts30d, c.Failures30d, c.Source, c.Key, thingName)
		}
		_ = tw.Flush()
		fmt.Fprintln(w, "ALERTS counts recorded alerts (breaking again within a day is one); FAILURES every time it went from working to broken.")
	}
	if !f.Watched && f.MayChange {
		fmt.Fprintf(w, "\nTo watch it, only when the person asks: ronja alerts feature %s --watch (see --help).\n", f.FeatureID)
	}
}
