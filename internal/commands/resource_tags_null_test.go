package commands

import (
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/metricfile"
	"github.com/ronjatech/ronja-cli/internal/tabledocs"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// TestATagsKeyOfNullIsRefusedInEveryFile: `"tags": null` more likely meant []
// than no key, the opposite, so every file that lists tags refuses it.
func TestATagsKeyOfNullIsRefusedInEveryFile(t *testing.T) {
	parse := map[string]func(t *testing.T) error{
		"ronja.json": func(t *testing.T) error {
			root := t.TempDir()
			writeLocal(t, root, wfdir.ManifestName, `{"kind": "workflow", "title": "x", "entrypoint": "main.py", "tags": null}`)
			_, err := wfdir.LoadManifest(root, wfdir.WorkflowKind)
			return err
		},
		"automation": func(*testing.T) error {
			_, err := parseAutomationFile("nightly.json", `{"cronExpr": "0 2 * * *", "tags": null}`)
			return err
		},
		"Agent": func(*testing.T) error {
			prompt := "Read the inbox.\n"
			_, err := parseAgentFile("triage.json", `{"name": "Triage", "tags": null}`, &prompt)
			return err
		},
		"table file": func(*testing.T) error {
			_, _, err := tabledocs.ParseSidecar([]byte(`{"tags": null}`))
			return err
		},
		"metric": func(*testing.T) error {
			_, err := metricfile.Parse([]byte(`{"recipe": {"source": "orders", "value": "revenue"}, "tags": null}`))
			return err
		},
	}
	for name, parse := range parse {
		t.Run(name, func(t *testing.T) {
			if err := parse(t); err == nil || !strings.Contains(err.Error(), "write [] to assert none") {
				t.Fatalf("\"tags\": null was not refused: %v", err)
			}
		})
	}
}
