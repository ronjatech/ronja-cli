package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

func TestParseAgentFileRefusesWhatADeployCannotSend(t *testing.T) {
	prompt := "Hi.\n"
	empty := "  \n"
	for name, tc := range map[string]struct {
		body   string
		prompt *string
		want   string
	}{
		"prompt key":   {`{"prompt": "x"}`, &prompt, "beside this file"},
		"unknown key":  {`{"model": "x"}`, &prompt, `"model" is not a key`},
		"empty name":   {`{"name": " "}`, &prompt, `"name" is empty`},
		"concurrency":  {`{"concurrency": "queue"}`, &prompt, `"skip"`},
		"ref kind":     {`{"references": [{"kind": "codex", "ref": "x"}]}`, &prompt, "the kinds are"},
		"empty ref":    {`{"references": [{"kind": "table", "ref": ""}]}`, &prompt, "carries no ref"},
		"schema":       {`{"outputSchema": [1]}`, &prompt, "JSON object"},
		"no prompt":    {`{}`, nil, "has no prompt"},
		"empty prompt": {`{}`, &empty, "is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseAgentFile("triage.json", tc.body, tc.prompt); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	file, err := parseAgentFile("triage.json", `{"outputSchema": null}`, &prompt)
	if err != nil || !file.outputSchemaSet || len(file.OutputSchema) != 0 {
		t.Fatalf("a declared null contract: %+v, %v", file, err)
	}
}

// TestAgentDeltaReadsTheServersSpellings: what the server stores for what a
// file declares — a wrapped id, a defaulted schema type, "" for "allow", a
// reordered set — is no change, and an undeclared field is never compared.
func TestAgentDeltaReadsTheServersSpellings(t *testing.T) {
	prompt := "Count " + tableOrdersA + ".\n"
	file, err := parseAgentFile("triage.json", `{"concurrency": "allow", "approvedTools": ["b", "a"],
		"outputSchema": {"properties": {}}}`, &prompt)
	if err != nil {
		t.Fatal(err)
	}
	wire := &agentWire{prompt: prompt, references: []api.AgentReference{{ResourceID: "x", ResourceKind: "model"}, {ResourceID: "y", ResourceKind: "note"}}}
	row := &api.Agent{Prompt: "Count {{" + tableOrdersA + "}}.\n", Concurrency: "", ApprovedTools: []string{"a", "b"},
		OutputSchema: json.RawMessage(`{"type":"object","properties":{}}`), Description: "set in the web app",
		References: []api.AgentReference{{ResourceID: "y", ResourceKind: "note"}, {ResourceID: "x", ResourceKind: "model"}}}
	if changed, patch := agentDelta(file, wire, row); len(changed) > 0 || !patch.Empty() {
		t.Fatalf("changed = %v", changed)
	}
	row.Concurrency = "skip"
	if changed, _ := agentDelta(file, wire, row); len(changed) != 1 || changed[0] != "concurrency" {
		t.Fatalf("changed = %v, want concurrency", changed)
	}
}

func TestAgentOrderPutsReferencedFilesFirstAndRefusesACycle(t *testing.T) {
	order, err := agentOrder([]string{"a.json", "b.json", "c.json"}, map[string][]string{"a.json": {"c.json"}, "c.json": {"b.json"}})
	if err != nil || strings.Join(order, " ") != "b.json c.json a.json" {
		t.Fatalf("order = %v, %v", order, err)
	}
	_, err = agentOrder([]string{"a.json", "b.json"}, map[string][]string{"a.json": {"b.json"}, "b.json": {"a.json"}})
	var cycle *agentCycleError
	if !errors.As(err, &cycle) {
		t.Fatalf("err = %v, want a cycle", err)
	}
	if _, err = agentOrder([]string{"a.json"}, map[string][]string{"a.json": {"a.json"}}); !errors.As(err, &cycle) || len(cycle.paths) != 1 {
		t.Fatalf("err = %v, want a new Agent naming itself refused as a cycle", err)
	}
}

func TestAgentSameFolderRefsLeaveOutAgentsThatExist(t *testing.T) {
	root := t.TempDir()
	writeLocal(t, root, wfdir.ManifestName, `{"kind": "agent"}`)
	writeLocal(t, root, "a.json", "{}")
	writeLocal(t, root, "b.json", "{}")
	refs := []agentFileRef{{Kind: "agent", Ref: "b.json"}, {Kind: "agent", Ref: "a.json"}}
	parsed := map[string]*agentFile{"a.json": {References: &refs}}
	got := agentSameFolderRefs(root, parsed, map[string]string{"b.json": agentOtherID})
	if strings.Join(got["a.json"], " ") != "a.json" {
		t.Fatalf("refs = %v, want only the unbound self-reference", got)
	}
}

func TestNormalizePromptWrapsOnlyBareIDs(t *testing.T) {
	in := "Use " + tableOrdersA + ", {{" + tableOrdersB + "}} and {{table:orders}}."
	want := "Use {{" + tableOrdersA + "}}, {{" + tableOrdersB + "}} and {{table:orders}}."
	if got := normalizePrompt(in); got != want {
		t.Fatalf("normalizePrompt = %q", got)
	}
	if got := normalizePrompt(want); got != want {
		t.Fatalf("not idempotent: %q", got)
	}
}

// TestAgentFolderRefusesAnUpperCaseExtension: a Triage.JSON or triage.MD is
// refused naming its lower-case name, never skipped as a file the folder
// does not read.
func TestAgentFolderRefusesAnUpperCaseExtension(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{"triage.JSON": "{}", "helper.json": "{}", "helper.MD": "Help.\n", "notes.txt": "x"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	folder, enumeration, err := readAgentFolder(root)
	if err != nil {
		t.Fatal(err)
	}
	_, problems := folder.parse()
	for p, want := range map[string]string{"triage.JSON": "rename it triage.json", "helper.MD": "rename it helper.md"} {
		if problems[p] == nil || !strings.Contains(problems[p].Error(), want) {
			t.Errorf("%s: %v, want %q", p, problems[p], want)
		}
	}
	if len(enumeration.Skipped) != 1 || enumeration.Skipped[0].Path != "notes.txt" {
		t.Errorf("skipped = %+v, want notes.txt alone", enumeration.Skipped)
	}
}
