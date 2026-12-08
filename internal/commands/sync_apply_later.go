package commands

import (
	"fmt"
	"path"

	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// syncReasonAddressAppliesLater — a folder names, by address or path, a row
// this run creates in a group that applies after its own.
const syncReasonAddressAppliesLater = "address_applies_later"

// pendingTarget is the planned folder a deferred address waits on, or -1.
func pendingTarget(planned []plannedFolder, d addressPending) int {
	root := realPath(d.FromRoot)
	for j := range planned {
		if realPath(planned[j].line.Root) == root {
			return j
		}
	}
	return -1
}

// refuseLaterAddresses refuses every folder that waits on a row a folder of a
// later group creates: by the time that row exists, this folder has run.
func refuseLaterAddresses(planned []plannedFolder) {
	for i := range planned {
		p := &planned[i]
		if p.f == nil {
			continue
		}
		own, ranked := applyGroupRank[p.line.Kind]
		if !ranked {
			continue
		}
		for _, d := range p.pending {
			j := pendingTarget(planned, d)
			if j < 0 {
				continue
			}
			other, ok := applyGroupRank[planned[j].line.Kind]
			if !ok || other <= own {
				continue
			}
			target := planned[j].line.Path
			if d.Address != "" {
				target = path.Join(target, d.Address)
			}
			p.line.Verdict, p.line.Reason = verdictRefused, syncReasonAddressAppliesLater
			p.line.Detail = fmt.Sprintf("%s names %s, which this run creates after %s: deploy %s first, then add the reference",
				p.line.Path, target, groupNoun(p.line.Kind), target)
			if namesBack(planned, j, i) {
				p.line.Detail += fmt.Sprintf(". %s names %s too, so neither can go first: remove one of the two references for the first deploy, then add it back",
					planned[j].line.Path, p.line.Path)
			}
			p.f = nil
			break
		}
	}
}

// groupNoun names a kind's group in a sentence.
func groupNoun(kind string) string {
	switch kind {
	case wfdir.KindModule:
		return "modules"
	case wfdir.KindPipeline:
		return "pipelines"
	case wfdir.KindWorkflow:
		return "workflows"
	case wfdir.KindAgent:
		return "Agents"
	case wfdir.KindDataApp:
		return "apps"
	case wfdir.KindAutomation:
		return "automations"
	}
	return kind + " folders"
}

// namesBack reports whether planned folder j waits on a row folder i creates.
func namesBack(planned []plannedFolder, j, i int) bool {
	for _, d := range planned[j].pending {
		if pendingTarget(planned, d) == i {
			return true
		}
	}
	return false
}
