package commands

import (
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/markers"
)

// The order a run publishes its pipeline tables in, its rebuild-only tables,
// and the release order that prints them (sync_apply_tables.go runs them).

// rebuildOnlyDetail is a rebuild-only unit's detail.
func rebuildOnlyDetail(reads []string) string {
	return "rebuild only: reads " + strings.Join(reads, ", ")
}

// tableStep is one table a folder publishes, in order, for the release order:
// step is its place among every table the run publishes, and after is the
// steps of the tables it reads that the run publishes before it, in its
// folder or another.
type tableStep struct {
	file        string
	step        int
	rebuildOnly bool
	after       []int
}

// runTables are the tables of a run's pipeline folders in the order the run
// publishes them, and the tables of the run each reads: one of its folder by
// name, one of another folder by address. A read by raw id is outside the
// tree.
type runTables struct {
	folders []runFolder
	// order is every table's address, each folder's after the folders it
	// reads, each table after the tables of its folder it reads.
	order []string
	reads map[string][]string
	at    map[string]tableAt
}

type runFolder struct {
	plan  *plannedFolder
	f     *folder
	local map[string]string
	codec pipelineCodec
}

// tableAt is a table's folder, an index of runTables.folders, and file.
type tableAt struct {
	folder int
	file   string
}

// pipelineTables are the tables of the pipeline folders the run deploys,
// pipelines being their indexes in build order.
func pipelineTables(planned []plannedFolder, pipelines []int) *runTables {
	rt := &runTables{reads: map[string][]string{}, at: map[string]tableAt{}}
	byRoot := map[string]int{}
	var orders [][]string
	for _, i := range pipelines {
		p := &planned[i]
		if p.f == nil {
			continue
		}
		local, _, err := readPipelineFiles(p.f.Root)
		if err != nil {
			continue
		}
		codec := newPipelineCodec(p.f, local)
		order, err := topoOrder(codec, local, sortedPaths(local))
		if err != nil {
			continue
		}
		byRoot[realPath(p.line.Root)] = len(rt.folders)
		rt.folders = append(rt.folders, runFolder{plan: p, f: p.f, local: local, codec: codec})
		orders = append(orders, order)
	}
	for fi, rf := range rt.folders {
		across := rt.tableAliases(fi, byRoot)
		for _, file := range orders[fi] {
			address := path.Join(rf.plan.line.Path, file)
			rt.order = append(rt.order, address)
			rt.at[address] = tableAt{fi, file}
			var reads []string
			for _, up := range rf.codec.folderUpstreams(rf.local[file]) {
				if _, ok := rf.local[up]; ok && up != file {
					reads = append(reads, path.Join(rf.plan.line.Path, up))
				}
			}
			for _, o := range markers.Scan(rf.local[file]) {
				if _, sibling := rf.codec.pathByStem[o.Arg]; sibling || o.Family.Kind != markers.KindTable || o.Positional {
					continue
				}
				if up, ok := across[o.Arg]; ok && !slices.Contains(reads, up) {
					reads = append(reads, up)
				}
			}
			sort.Strings(reads)
			rt.reads[address] = reads
		}
	}
	return rt
}

// tableAliases are folder fi's aliases of the tables of an earlier folder of
// the run it reads by address, resolved or deferred, as their addresses.
func (rt *runTables) tableAliases(fi int, byRoot map[string]int) map[string]string {
	rf := rt.folders[fi]
	out := map[string]string{}
	add := func(alias, root, address string) {
		j, ok := byRoot[realPath(root)]
		if !ok || j >= fi {
			return
		}
		if _, held := rt.folders[j].local[address]; held {
			out[alias] = path.Join(rt.folders[j].plan.line.Path, address)
		}
	}
	for _, e := range rf.f.crossFolderTableReads() {
		add(e.Alias, e.FromRoot, e.Address)
	}
	for _, d := range rf.plan.pending {
		if d.Kind == markers.KindTable && strings.HasSuffix(d.Address, ".sql") {
			add(d.Alias, d.FromRoot, d.Address)
		}
	}
	return out
}

// planRebuildOnly plans, as an update, each table the run leaves unchanged on
// a path between two it changes, in any of its folders. lines are the
// folders' compared lines, parallel to rt.folders: it marks each such unit and
// records each folder's tables in publish order (tables). It answers each such
// file, by its folder's path, with the changed addresses it reads; and, by
// address, each unit on such a path whose comparison failed, which is neither
// a change nor rebuild only.
func (rt *runTables) planRebuildOnly(lines []*syncApplyFolderReport) (map[string]map[string][]string, map[string]syncApplyUnitReport) {
	units := map[string]*syncApplyUnitReport{}
	for fi, line := range lines {
		for i := range line.Units {
			if _, ok := rt.folders[fi].local[line.Units[i].Path]; ok {
				units[path.Join(line.Path, line.Units[i].Path)] = &line.Units[i]
			}
		}
	}
	changed := func(address string) bool {
		u := units[address]
		return u != nil && (u.Action == string(applyActionCreate) || u.Action == string(applyActionUpdate))
	}
	changes := func(address string) bool {
		return changed(address) && units[address].notCompared == ""
	}
	owes := map[string][]string{}
	for _, p := range rt.order {
		if changes(p) {
			continue
		}
		for _, up := range rt.reads[p] {
			if changes(up) || len(owes[up]) > 0 {
				owes[p] = append(owes[p], up)
			}
		}
	}
	needed := map[string]bool{}
	for i := len(rt.order) - 1; i >= 0; i-- {
		down := rt.order[i]
		if !changes(down) && !needed[down] {
			continue
		}
		for _, up := range rt.reads[down] {
			if len(owes[up]) > 0 {
				needed[up] = true
			}
		}
	}
	rebuild := map[string]map[string][]string{}
	uncompared := map[string]syncApplyUnitReport{}
	for _, p := range rt.order {
		if u := units[p]; u != nil && needed[p] && u.notCompared != "" {
			uncompared[p] = *u
		}
		if u := units[p]; u != nil && needed[p] && u.Action == string(applyActionUnchanged) {
			at := rt.at[p]
			folder := lines[at.folder].Path
			if rebuild[folder] == nil {
				rebuild[folder] = map[string][]string{}
			}
			rebuild[folder][at.file] = owes[p]
			u.Action, u.Detail = string(applyActionUpdate), rebuildOnlyDetail(owes[p])
		}
	}
	for _, line := range lines {
		line.tables = nil
	}
	published := map[string]int{}
	for _, p := range rt.order {
		if !changed(p) {
			continue
		}
		at := rt.at[p]
		line := lines[at.folder]
		step := tableStep{file: at.file, step: len(published) + 1, rebuildOnly: rebuild[line.Path][at.file] != nil}
		for _, up := range rt.reads[p] {
			if n, ok := published[up]; ok {
				step.after = append(step.after, n)
			}
		}
		published[p] = step.step
		line.tables = append(line.tables, step)
	}
	return rebuild, uncompared
}

// rebuildOnly is planRebuildOnly for the apply, on the dry run's comparison
// of each table with live, made before the run publishes anything: once a
// table is live, one reading it in a later folder compares as unchanged.
// Without a table that both reads and is read in the run there is none, and
// nothing is asked; a folder none of whose tables reads or is read is not
// compared, and neither is one waiting on a row this run creates, which the
// dry run does not compare either.
func (rt *runTables) rebuildOnly(ctx context.Context) (map[string]map[string][]string, map[string]syncApplyUnitReport) {
	edged := map[int]bool{}
	read := map[string]bool{}
	for address, ups := range rt.reads {
		if len(ups) > 0 {
			edged[rt.at[address].folder] = true
		}
		for _, up := range ups {
			edged[rt.at[up].folder], read[up] = true, true
		}
	}
	middle := false
	for address, ups := range rt.reads {
		middle = middle || (len(ups) > 0 && read[address])
	}
	if !middle {
		return nil, nil
	}
	lines := make([]*syncApplyFolderReport, len(rt.folders))
	for fi, rf := range rt.folders {
		line := syncApplyFolderReport{Path: rf.plan.line.Path, Units: slices.Clone(rf.plan.line.Units)}
		if edged[fi] && len(rf.plan.pending) == 0 {
			compareTableUnits(ctx, rf.f, &line, rf.local, rf.codec)
		}
		lines[fi] = &line
	}
	return rt.planRebuildOnly(lines)
}

// describeRebuildOnly is the dry run's second pass, once every pipeline
// folder is compared: it plans rebuild only across the folders, and a folder
// it marks a unit of says so in its detail.
func (rt *runTables) describeRebuildOnly() {
	lines := make([]*syncApplyFolderReport, len(rt.folders))
	for fi, rf := range rt.folders {
		lines[fi] = &rf.plan.line
	}
	rebuild, _ := rt.planRebuildOnly(lines)
	for _, rf := range rt.folders {
		line := &rf.plan.line
		if rebuild[line.Path] != nil && !refuseCompared(rf.f.Kind, line) {
			line.Detail = describeCompared(rf.f.Kind, line.Units, line.Claims)
		}
	}
}

// printTableSteps lists a folder's tables in the order they are published,
// as the release order shows them.
func printTableSteps(out io.Writer, steps []tableStep) {
	for _, s := range steps {
		var notes []string
		if s.rebuildOnly {
			notes = append(notes, "rebuild only")
		}
		if len(s.after) > 0 {
			nums := make([]string, len(s.after))
			for i, n := range s.after {
				nums[i] = strconv.Itoa(n)
			}
			notes = append(notes, "after "+strings.Join(nums, ", "))
		}
		line := fmt.Sprintf("      %d  %s", s.step, s.file)
		if len(notes) > 0 {
			line += "  " + strings.Join(notes, ", ")
		}
		fmt.Fprintln(out, line)
	}
}
