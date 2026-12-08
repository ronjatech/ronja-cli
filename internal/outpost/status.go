package outpost

import (
	"fmt"
	"io"
	"time"
)

// Status prints the service's state, the last report's answer, the
// machine's list and each check.
func Status(out io.Writer) error {
	p := DefaultPaths()
	cfg, err := LoadConfig(p)
	if err != nil {
		return err
	}
	printStatus(out, cfg, osService().state(), LoadState(p.State), readUpdateState(p.Versions), time.Now())
	return nil
}

func printStatus(out io.Writer, cfg *Config, service string, st State, u updateState, now time.Time) {
	name := cfg.OutpostID
	if cfg.Name != "" {
		name = fmt.Sprintf("%s (%s)", cfg.Name, cfg.OutpostID)
	}
	fmt.Fprintf(out, "Ronja Outpost %s\n", Version)
	fmt.Fprintf(out, "Outpost:      %s\n", name)
	fmt.Fprintf(out, "Server:       %s\n", cfg.URL)
	fmt.Fprintf(out, "Service:      %s\n", service)
	if u.Current != "" {
		fmt.Fprintf(out, "Running:      %s, which it updated itself to\n", u.Current)
	}
	if cfg.NoSelfUpdate {
		fmt.Fprintln(out, "Self-update:  off (turned off at install); ronja-outpost update updates it")
	} else {
		fmt.Fprintln(out, "Self-update:  on, to signed releases Ronja names")
	}
	if u.Note != "" {
		fmt.Fprintf(out, "Last update:  %s (%s)\n", u.Note, u.At.Local().Format("2006-01-02 15:04"))
	}
	if st.Update != nil && st.Update.At.After(u.At) {
		fmt.Fprintf(out, "Last fetch:   %s (%s)\n", st.Update.Note, st.Update.At.Local().Format("2006-01-02 15:04"))
	}
	if st.LastReportAt == nil {
		fmt.Fprintln(out, "Last report:  none yet")
	} else {
		answer := "waiting for an Admin to confirm this machine in Ronja on the Outposts page"
		switch {
		case st.Revoked:
			answer = "revoked in Ronja; the service stays stopped"
		case st.Confirmed:
			answer = "confirmed"
		}
		fmt.Fprintf(out, "Last report:  %s (%s ago): %s\n", st.LastReportAt.Local().Format("2006-01-02 15:04"), now.Sub(*st.LastReportAt).Round(time.Second), answer)
	}
	if st.LastError != "" {
		fmt.Fprintf(out, "Last error:   %s (%s)\n", st.LastError, st.UpdatedAt.Local().Format("2006-01-02 15:04"))
	}
	for i, r := range st.Relays {
		label := "Relays:      "
		if i > 0 {
			label = "             "
		}
		held := "held"
		switch {
		case !r.Held && r.Error != "":
			held = "not held: " + r.Error
		case !r.Held:
			held = "connecting"
		}
		fmt.Fprintf(out, "%s %s: %s\n", label, r.Host, held)
	}
	for i, line := range cfg.Reach.Describe() {
		label := "May reach:   "
		if i > 0 {
			label = "             "
		}
		fmt.Fprintf(out, "%s %s\n", label, line)
	}
	if len(st.Checks) == 0 {
		return
	}
	for i, c := range st.Checks {
		label := "Checks:      "
		if i > 0 {
			label = "             "
		}
		answer := "no answer"
		if c.Answers {
			answer = "answers"
		}
		fmt.Fprintf(out, "%s %s port %d: %s\n", label, c.Range, c.Port, answer)
	}
}
