package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/taglist"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// An Agent folder holds, per Saved Agent, a `<name>.json` settings file (the
// address the ledger keys on) and a `<name>.md` prompt beside it.
//
// Every settings field is optional and a field the file leaves out is not
// managed here: a deploy never writes it, so a value set in the web app
// stands. The prompt is always managed, since an Agent has none without it.

// agentFile is one settings file, with its prompt.
type agentFile struct {
	Name               *string         `json:"name,omitempty"`
	Description        *string         `json:"description,omitempty"`
	Icon               *string         `json:"icon,omitempty"`
	ModelTier          *string         `json:"modelTier,omitempty"`
	Effort             *string         `json:"effort,omitempty"`
	ApprovedTools      *[]string       `json:"approvedTools,omitempty"`
	ApprovedToolGroups *[]string       `json:"approvedToolGroups,omitempty"`
	InputKinds         *[]string       `json:"inputKinds,omitempty"`
	OutputSchema       json.RawMessage `json:"outputSchema,omitempty"`
	Concurrency        *string         `json:"concurrency,omitempty"`
	References         *[]agentFileRef `json:"references,omitempty"`
	// AllowedFolders is the Agent's Folder list, as an automation file's.
	AllowedFolders *[]folderEntry `json:"allowedFolders,omitempty"`
	// Tags is the Agent's `tags` list, as an automation file's.
	Tags taglist.List `json:"tags,omitzero"`

	// outputSchemaSet is a declared outputSchema, `null` (no contract) included.
	outputSchemaSet bool
	prompt          string
}

// agentFileRef is one reference, in the folder's words: `ref` is a raw id, a
// path to a file or folder of the same tree (it holds a "/" or ends in
// ".json"), a dependency alias, or for a feature "@feature", the stack's own.
type agentFileRef struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// agentReferenceKinds maps the folder's reference kinds to the server's.
var agentReferenceKinds = map[string]string{
	markers.KindTable:     "model",
	markers.KindWorkflow:  "workflow",
	markers.KindNote:      "note",
	markers.KindSecret:    "secret",
	markers.KindDataApp:   "dataapp",
	markers.KindMCPServer: "mcpserver",
	markers.KindAgent:     "agent",
	markers.KindFeature:   "feature",
	markers.KindMailbox:   "mailbox",
}

// agentKindOfServer is agentReferenceKinds reversed.
func agentKindOfServer(kind string) string {
	for k, v := range agentReferenceKinds {
		if v == kind {
			return k
		}
	}
	return ""
}

// agentModelTiers and agentEfforts are the values the server accepts
// (ragent), checked here so a typo is refused before any write.
var (
	agentModelTiers = []string{"fast", "standard", "mega"}
	agentEfforts    = []string{"off", "med", "high"}
)

var agentFileKeys = []string{"name", "description", "icon", "modelTier", "effort", "approvedTools",
	"approvedToolGroups", "inputKinds", "outputSchema", "concurrency", "references", "allowedFolders", "tags"}

// agentPromptPath is the prompt file beside a settings file.
func agentPromptPath(settings string) string {
	return strings.TrimSuffix(settings, ".json") + ".md"
}

// agentNameFor is the name a create gives an Agent whose file declares none.
func agentNameFor(settings string) string {
	return strings.TrimSuffix(path.Base(settings), ".json")
}

// parseAgentFile decodes one settings file and its prompt.
func parseAgentFile(p, body string, prompt *string) (*agentFile, error) {
	var loose map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &loose); err != nil {
		return nil, fmt.Errorf("this file is not a valid Agent declaration: %w", err)
	}
	for _, key := range sortedKeys(loose) {
		if key == "prompt" {
			return nil, fmt.Errorf("\"prompt\" is not a key here: the prompt is %s, beside this file", path.Base(agentPromptPath(p)))
		}
		if !slices.Contains(agentFileKeys, key) {
			return nil, fmt.Errorf("%q is not a key an Agent file may carry — the keys are %s", key, strings.Join(agentFileKeys, ", "))
		}
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(body)))
	dec.DisallowUnknownFields()
	var file agentFile
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("this file is not a valid Agent declaration: %w", err)
	}
	if raw, ok := loose["outputSchema"]; ok {
		file.outputSchemaSet = true
		if string(bytes.TrimSpace(raw)) == "null" {
			file.OutputSchema = nil
		} else {
			var obj map[string]any
			if json.Unmarshal(raw, &obj) != nil {
				return nil, fmt.Errorf("\"outputSchema\" must be a JSON object, or null for no output contract")
			}
		}
	}
	// Trimmed as the server stores them, which it does not do on every write:
	// an untrimmed value would read as a change on every deploy.
	for _, v := range []**string{&file.Name, &file.Description, &file.Icon, &file.ModelTier, &file.Effort, &file.Concurrency} {
		if *v != nil {
			trimmed := strings.TrimSpace(**v)
			*v = &trimmed
		}
	}
	if file.Name != nil && *file.Name == "" {
		return nil, fmt.Errorf("\"name\" is empty — remove the key to leave the Agent's name alone, or write the name it should have")
	}
	if file.ModelTier != nil && !slices.Contains(agentModelTiers, *file.ModelTier) {
		return nil, fmt.Errorf("\"modelTier\" is %q — it is one of %s", *file.ModelTier, quotedList(agentModelTiers))
	}
	if file.Effort != nil && !slices.Contains(agentEfforts, *file.Effort) {
		return nil, fmt.Errorf("\"effort\" is %q — it is one of %s", *file.Effort, quotedList(agentEfforts))
	}
	if file.Concurrency != nil && *file.Concurrency != "skip" && *file.Concurrency != "allow" {
		return nil, fmt.Errorf("\"concurrency\" is %q — it is \"skip\" (one run at a time) or \"allow\"", *file.Concurrency)
	}
	if file.References != nil {
		for i, ref := range *file.References {
			if _, ok := agentReferenceKinds[ref.Kind]; !ok {
				return nil, fmt.Errorf("references[%d].kind is %q — the kinds are %s", i, ref.Kind, strings.Join(sortedKeys(agentReferenceKinds), ", "))
			}
			if strings.TrimSpace(ref.Ref) == "" {
				return nil, fmt.Errorf("references[%d] names a %s and carries no ref", i, ref.Kind)
			}
		}
	}
	if err := wfdir.CheckFolderList(file.AllowedFolders); err != nil {
		return nil, err
	}
	if prompt == nil {
		return nil, fmt.Errorf("has no prompt: write it in %s, beside this file", path.Base(agentPromptPath(p)))
	}
	if strings.TrimSpace(*prompt) == "" {
		return nil, fmt.Errorf("%s is empty, and an Agent needs a prompt", path.Base(agentPromptPath(p)))
	}
	file.prompt = *prompt
	return &file, nil
}

// agentFolderFiles are an Agent folder's files: each settings file's content,
// and each prompt keyed by its settings file.
type agentFolderFiles struct {
	settings map[string]string
	prompts  map[string]string
	// strays are prompt files with no settings file.
	strays []string
	// miscased are settings and prompt files whose extension is not lower
	// case: the walk matches it in any case, but a file is addressed, and its
	// prompt found, by the lower-case name.
	miscased []string
}

// agentMetricsDir is where the server keeps a metric's address, which an
// Agent's may not take (rmanaged.ValidateAddress).
const agentMetricsDir = "metrics/"

// enumerateAgentMarkdown is every .md file of an Agent folder: its prompts,
// a README, and any prompt with no settings file.
func enumerateAgentMarkdown(root string) (*wfdir.Enumeration, error) {
	mdKind := wfdir.AgentKind
	mdKind.SyncExt = ".md"
	return wfdir.Enumerate(root, mdKind)
}

// agentReadme is documentation beside the Agents, never a prompt.
func agentReadme(md string) bool { return strings.EqualFold(path.Base(md), "README.md") }

// readAgentFolder reads an Agent folder's settings files and their prompts.
func readAgentFolder(root string) (*agentFolderFiles, *wfdir.Enumeration, error) {
	settings, enumeration, err := readLocalFiles(root, wfdir.AgentKind)
	if err != nil {
		return nil, nil, err
	}
	mds, err := enumerateAgentMarkdown(root)
	if err != nil {
		return nil, nil, err
	}
	var underMetrics []string
	for p := range settings {
		if strings.HasPrefix(p, agentMetricsDir) {
			underMetrics = append(underMetrics, p)
		}
	}
	if len(underMetrics) > 0 {
		sort.Strings(underMetrics)
		return nil, nil, fmt.Errorf("%s: an Agent folder holds no settings file under %s, the address Ronja keeps for a pipeline's metrics — move %s out of it",
			strings.Join(underMetrics, ", "), agentMetricsDir, agree(len(underMetrics), "it", "them"))
	}
	// A .md is a prompt, the README or a stray parse refuses, so the walk of
	// .json files is not the one to say it was skipped.
	kept := enumeration.Skipped[:0]
	for _, s := range enumeration.Skipped {
		if _, md := mds.Files[s.Path]; !md {
			kept = append(kept, s)
		}
	}
	enumeration.Skipped = kept
	out := &agentFolderFiles{settings: settings, prompts: map[string]string{}}
	for p := range settings {
		if path.Ext(p) != ".json" {
			out.miscased = append(out.miscased, p)
			delete(settings, p)
		}
	}
	for md := range mds.Files {
		if agentReadme(md) {
			continue
		}
		if path.Ext(md) != ".md" {
			out.miscased = append(out.miscased, md)
			continue
		}
		owner := strings.TrimSuffix(md, ".md") + ".json"
		if _, ok := settings[owner]; !ok {
			out.strays = append(out.strays, md)
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(md)))
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", md, err)
		}
		out.prompts[owner] = string(body)
	}
	sort.Strings(out.strays)
	sort.Strings(out.miscased)
	return out, enumeration, nil
}

// parse decodes every settings file, keeping the refusals per file, and
// refuses each prompt file no settings file claims.
func (a *agentFolderFiles) parse() (map[string]*agentFile, map[string]error) {
	parsed := map[string]*agentFile{}
	problems := map[string]error{}
	for p, body := range a.settings {
		var prompt *string
		if text, ok := a.prompts[p]; ok {
			prompt = &text
		}
		file, err := parseAgentFile(p, body, prompt)
		if err != nil {
			problems[p] = err
			continue
		}
		parsed[p] = file
	}
	for _, p := range a.miscased {
		ext := path.Ext(p)
		problems[p] = fmt.Errorf("an Agent folder reads %s files only by a lower-case name: rename it %s", strings.ToLower(ext), path.Base(strings.TrimSuffix(p, ext)+strings.ToLower(ext)))
	}
	for _, md := range a.strays {
		problems[md] = fmt.Errorf("a prompt with no settings file: add %s beside it (an empty {} will do), or delete it", path.Base(strings.TrimSuffix(md, ".md")+".json"))
	}
	return parsed, problems
}

// agentParseError is the refusal for files that do not parse.
func agentParseError(problems map[string]error, what string) error {
	var lines []string
	for _, p := range sortedKeys(problems) {
		lines = append(lines, fmt.Sprintf("%s: %v", p, problems[p]))
	}
	return fmt.Errorf("these files are not valid Agent declarations, so nothing was %s:\n    %s", what, strings.Join(lines, "\n    "))
}

// quotedList is `"a", "b" or "c"`.
func quotedList(xs []string) string {
	quoted := make([]string, len(xs))
	for i, x := range xs {
		quoted[i] = strconv.Quote(x)
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}
