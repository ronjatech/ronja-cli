package commands

import (
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// TestAStacklessAutomationFolderRefusesTagsBeforeThePush: status and the dry
// run say what the push says, so neither shows a tag change the push refuses.
func TestAStacklessAutomationFolderRefusesTagsBeforeThePush(t *testing.T) {
	f := newFakeAutomationInstance(t)
	signInAutomation(t, f)
	f.AddAutomation(&api.Automation{
		ID: "job-1", Name: "nightly", CronExpr: "0 2 * * *",
		Prompt: "Refresh the nightly aggregates.", Enabled: true,
	})
	dir := t.TempDir()
	manifest := &wfdir.Manifest{
		Kind: wfdir.KindAutomation, Title: "Orders automations",
		Instances: []wfdir.Instance{{
			URL: f.URL(), TenantID: testTenantID,
			Binding: wfdir.Binding{FeatureID: "collection-1", Automations: map[string]string{"nightly.json": "job-1"}},
		}},
	}
	writeAutomationFolder(t, dir, manifest, nil, map[string]string{"nightly.json": withTags(t, cronFile, `["Finance"]`)})
	installTagRoute(&f.hook)

	_, _, pushErr := runAutomationCLI(t, dir, "automation", "push")
	if pushErr == nil || !strings.Contains(pushErr.Error(), "names no stack") {
		t.Fatalf("the push did not refuse the tags: %v", pushErr)
	}
	out, stderr, _ := runAutomationCLI(t, dir, "automation", "status")
	if strings.Contains(out, "+Finance") || !strings.Contains(out+stderr, pushErr.Error()) {
		t.Fatalf("status does not refuse as the push does (%v):\n%s\n%s", pushErr, out, stderr)
	}

	// The dry run: a folder whose one file the push would create, so no
	// missing anchor refuses it first.
	fresh := t.TempDir()
	manifest.Instances[0].Binding.Automations = map[string]string{}
	writeAutomationFolder(t, fresh, manifest, nil, map[string]string{"weekly.json": withTags(t, cronFile, `["Sales"]`)})
	_, _, pushErr = runAutomationCLI(t, fresh, "automation", "push")
	if pushErr == nil || !strings.Contains(pushErr.Error(), "names no stack") {
		t.Fatalf("the push did not refuse the tags: %v", pushErr)
	}
	out, stderr, _ = runAutomationCLI(t, fresh, "sync", "apply", "--dry-run", "--allow-create", "--json")
	if !strings.Contains(out, `"action": "refuse"`) || !strings.Contains(out, "names no stack") {
		t.Fatalf("the dry run does not refuse as the push does:\n%s\n%s", out, stderr)
	}
}
