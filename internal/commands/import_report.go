package commands

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// The REPORT of `ronja import feature`: the --json shape and the human
// rendering of what was written, claimed, left out and left literal. Split from
// import.go.

// importClaimOutcome is one row's claim, as the report gives it.
type importClaimOutcome struct {
	Folder  string `json:"folder"`
	Address string `json:"address"`
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Code    string `json:"code,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// importFolderView is one written folder in the report.
type importFolderView struct {
	Path string `json:"path"`
	// Withdrawn: the folder's row was refused a claim and the folder removed.
	Withdrawn bool               `json:"withdrawn,omitempty"`
	Kind      string             `json:"kind"`
	FolderID  string             `json:"folderID"`
	Resources []importRowSummary `json:"resources"`
}

type importRowSummary struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address,omitempty"`
}

// importSkip is a live resource the import did not write, and why.
type importSkip struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// importReport is the --json shape, and what the human report prints.
type importReport struct {
	Root             string                   `json:"root"`
	URL              string                   `json:"url"`
	Stack            string                   `json:"stack"`
	FeatureID        string                   `json:"featureID"`
	FeatureName      string                   `json:"featureName"`
	Verdict          string                   `json:"verdict"`
	Folders          []importFolderView       `json:"folders"`
	Claims           []importClaimOutcome     `json:"claims"`
	Literals         []importLiteral          `json:"literals"`
	DataSources      []importDataSource       `json:"dataSources"`
	Addresses        []importAddress          `json:"addresses"`
	Outputs          []importOutput           `json:"outputs"`
	ClaimedElsewhere []importClaimedElsewhere `json:"claimedElsewhere"`
	NotImported      []importSkip             `json:"notImported"`
	NotCarried       []importNotCarried       `json:"notCarried"`
	// AlsoFires are the automations an --only import carries: the original
	// keeps running once another stack deploys its copy.
	AlsoFires []importAlsoFires `json:"alsoFires"`
	// WritersCarried are the workflows an --only import carried because they
	// write a row it needs.
	WritersCarried []importWriterCarried `json:"writersCarried"`
	Problems       []string              `json:"problems,omitempty"`
	// Notes are true of the tree and need nothing now, but bite later: two
	// folders a fresh stack cannot deploy in one run.
	Notes []string `json:"notes,omitempty"`
}

func (imp *featureImport) report() *importReport {
	imp.markCopies()
	r := &importReport{
		Root: imp.base, URL: imp.resolved.URL, Stack: imp.stack,
		FeatureID: imp.feature.ID, FeatureName: imp.feature.Name, Verdict: verdictApplied,
		Folders: []importFolderView{}, Claims: imp.claims, Literals: imp.literals,
		DataSources: imp.sources, Addresses: imp.addresses, Outputs: imp.outputs, ClaimedElsewhere: imp.claimedElsewhere,
		NotImported: imp.notImported, NotCarried: imp.notCarried, AlsoFires: imp.alsoFires(), WritersCarried: imp.writersCarried, Problems: imp.problems,
		Notes: imp.circleNotes(),
	}
	if r.WritersCarried == nil {
		r.WritersCarried = []importWriterCarried{}
	}
	for _, f := range imp.folders {
		view := importFolderView{Path: f.Rel, Kind: f.Kind.Name, FolderID: f.FolderID, Withdrawn: f.withdrawn}
		for _, row := range f.rows {
			view.Resources = append(view.Resources, importRowSummary{Kind: row.res.Kind, ID: row.res.ID, Name: row.res.Name, Address: row.address})
		}
		r.Folders = append(r.Folders, view)
	}
	if r.Claims == nil {
		r.Claims = []importClaimOutcome{}
	}
	if r.Literals == nil {
		r.Literals = []importLiteral{}
	}
	sort.SliceStable(r.Literals, func(i, j int) bool {
		a, b := r.Literals[i], r.Literals[j]
		if a.Folder != b.Folder {
			return a.Folder < b.Folder
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Line < b.Line
	})
	if r.DataSources == nil {
		r.DataSources = []importDataSource{}
	}
	if r.Addresses == nil {
		r.Addresses = []importAddress{}
	}
	if r.Outputs == nil {
		r.Outputs = []importOutput{}
	}
	if r.ClaimedElsewhere == nil {
		r.ClaimedElsewhere = []importClaimedElsewhere{}
	}
	if r.NotImported == nil {
		r.NotImported = []importSkip{}
	}
	if r.NotCarried == nil {
		r.NotCarried = []importNotCarried{}
	}
	if len(r.Problems) > 0 {
		r.Verdict = verdictRefused
	}
	return r
}

// markCopies marks each readable table data source that is a snapshot copy
// with its source. A read that fails leaves the source unmarked, or unnamed.
func (imp *featureImport) markCopies() {
	if imp.lookup == nil {
		return
	}
	for i := range imp.sources {
		d := &imp.sources[i]
		if d.Kind != markers.KindTable || !d.Readable {
			continue
		}
		if d.CopiedFrom = imp.lookup.copiedFrom(d.BoundTo); d.CopiedFrom != "" {
			_, d.copiedFromName, _, _ = imp.lookup.rowFeature(markers.KindTable, d.CopiedFrom)
		}
	}
}

func printImportReport(r *importReport) {
	out := os.Stdout
	fmt.Fprintf(out, "  Imported %q into %s, for stack %q\n\n", r.FeatureName, r.Root, r.Stack)
	for _, f := range r.Folders {
		fmt.Fprintf(out, "    %-40s %d %s\n", f.Path, len(f.Resources), plural(len(f.Resources), "row"))
	}
	refused := 0
	for _, c := range r.Claims {
		if c.Outcome != api.ManagedOutcomeClaimed && c.Outcome != api.ManagedOutcomeAlreadyClaimed {
			refused++
		}
	}
	fmt.Fprintf(out, "\n  Claimed: %d of %d %s for stack %q\n", len(r.Claims)-refused, len(r.Claims), plural(len(r.Claims), "row"), r.Stack)
	for _, c := range r.Claims {
		if c.Outcome != api.ManagedOutcomeClaimed && c.Outcome != api.ManagedOutcomeAlreadyClaimed {
			fmt.Fprintf(out, "    %s %s %s (%s): %s\n", strings.ToUpper(c.Outcome), c.Folder, describeAddressKey(c.Address), c.ID, c.Detail)
		}
	}
	if len(r.Literals) > 0 {
		fmt.Fprintf(out, "\n  Left in place (%d) — positions no alias reaches:\n", len(r.Literals))
		for _, l := range r.Literals {
			what := l.TargetID
			if what == "" {
				what = l.Arg
			}
			fmt.Fprintf(out, "    %s/%s:%d  %s %s", l.Folder, l.Path, l.Line, l.Position, what)
			if l.Alias != "" {
				fmt.Fprintf(out, " (declared as %q)", l.Alias)
			}
			fmt.Fprintln(out)
		}
	}
	if len(r.DataSources) > 0 {
		fmt.Fprintf(out, "\n  Data sources (%d) — bound in stack %q only; any other stack must bind each one:\n", len(r.DataSources), r.Stack)
		for _, d := range r.DataSources {
			fmt.Fprintf(out, "    %-30s %-10s %-11s %s → %s", d.Folder, d.Kind, d.Access, d.Alias, d.BoundTo)
			if d.CopiedFrom != "" {
				fmt.Fprintf(out, ", a copy of %s", cmp.Or(d.copiedFromName, d.CopiedFrom))
			}
			fmt.Fprintln(out)
		}
	}
	if len(r.Addresses) > 0 {
		fmt.Fprintf(out, "\n  Addresses (%d) — resolved through the other folder's claim, no bind needed:\n", len(r.Addresses))
		for _, a := range r.Addresses {
			fmt.Fprintf(out, "    %-30s %s → %s\n", a.Folder, a.Alias, describeAddressTarget(a.Kind, a.From, a.Address))
		}
	}
	if len(r.Outputs) > 0 {
		fmt.Fprintf(out, "\n  Outputs (%d) — written by name; bound in stack %q to the table it already holds, optional elsewhere:\n", len(r.Outputs), r.Stack)
		for _, o := range r.Outputs {
			fmt.Fprintf(out, "    %-30s %s → %s\n", o.Folder, o.Alias, o.BoundTo)
		}
	}
	if len(r.ClaimedElsewhere) > 0 {
		fmt.Fprintf(out, "\n  Managed by another folder, left there (%d):\n", len(r.ClaimedElsewhere))
		for _, c := range r.ClaimedElsewhere {
			fmt.Fprintf(out, "    %s %s (%s) — folder %s %s\n", c.Kind, c.ID, c.Name, c.FolderID, describeAddressKey(c.Address))
		}
	}
	if len(r.NotImported) > 0 {
		fmt.Fprintf(out, "\n  Not imported (%d) — no folder of the tree holds these:\n", len(r.NotImported))
		for _, s := range r.NotImported {
			fmt.Fprintf(out, "    %s %s (%s) — %s\n", s.Kind, s.ID, s.Name, s.Reason)
		}
	}
	if len(r.NotCarried) > 0 {
		fmt.Fprintf(out, "\n  Not carried (%d) — bindings set outside the code; deploying back leaves them as they are:\n", len(r.NotCarried))
		for _, c := range r.NotCarried {
			what := c.TargetID
			if what == "" {
				what = c.TargetPath
			}
			fmt.Fprintf(out, "    %s %s.%s %s %s — %s\n", c.Folder, c.ResourceID, c.Field, c.TargetKind, what, c.Effect)
		}
	}
	if len(r.WritersCarried) > 0 {
		fmt.Fprintf(out, "\n  Workflows carried because they write a row the import needs (%d):\n", len(r.WritersCarried))
		for _, w := range r.WritersCarried {
			fmt.Fprintf(out, "    %s (%s) writes %s\n", w.Name, w.ID, strings.Join(w.Writes, ", "))
		}
	}
	if len(r.AlsoFires) > 0 {
		fmt.Fprintf(out, "\n  Automations that will fire in both places (%d) — this one keeps running in %s once another stack deploys its copy; switch it off in the web app if it should stop:\n", len(r.AlsoFires), r.FeatureName)
		for _, a := range r.AlsoFires {
			fmt.Fprintf(out, "    %s/%s  %s (%s)\n", a.Folder, a.Path, a.Name, a.ID)
		}
	}
	if len(r.Notes) > 0 {
		fmt.Fprintln(out)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(out, "  Note: %s\n", n)
	}
	if len(r.Problems) > 0 {
		fmt.Fprintln(out)
	}
	for _, p := range r.Problems {
		fmt.Fprintf(out, "  Problem: %s\n", p)
	}
	fmt.Fprintf(out, "\n  Next: commit the tree, then ronja sync status --stack %s\n", r.Stack)
}

// describeAddressTarget names what an address dependency resolves to, as the
// import report lists it: "the workflow in ../../workflows/report" for a
// folder's one row, `"orders.sql" in ../../pipelines/sales` for a file's.
func describeAddressTarget(kind, from, address string) string {
	if address != "" {
		return fmt.Sprintf("%q in %s", address, from)
	}
	label := kind
	if k, ok := wfdir.KindByName(kind); ok {
		label = k.Label
	}
	return fmt.Sprintf("the %s in %s", label, from)
}

// circleNotes names each two folders of the tree that name each other's rows
// by address across deploy groups (a workflow and an Agent that run each
// other): the stack the tree came from holds both, but a fresh stack's first
// deploy refuses the earlier one (address_applies_later).
func (imp *featureImport) circleNotes() []string {
	kinds := map[string]string{}
	for _, f := range imp.folders {
		kinds[f.Rel] = f.Kind.Name
	}
	names := map[[2]string]bool{}
	for _, a := range imp.addresses {
		names[[2]string{a.Folder, path.Clean(path.Join(a.Folder, a.From))}] = true
	}
	var out []string
	for pair := range names {
		a, b := pair[0], pair[1]
		rankA, okA := applyGroupRank[kinds[a]]
		rankB, okB := applyGroupRank[kinds[b]]
		if a >= b || !okA || !okB || rankA == rankB || !names[[2]string{b, a}] {
			continue
		}
		out = append(out, fmt.Sprintf("%s and %s name each other, so a stack that holds neither yet cannot deploy both in one run: remove one of the references for its first deploy, then add it back", a, b))
	}
	sort.Strings(out)
	return out
}
