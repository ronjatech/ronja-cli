package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/taglist"
)

// `ronja sync pull` in an Agent folder: each Agent the folder manages on the
// stack, read live and written back into its `.json` and `.md`.
//
// As for automations, a key the file leaves out stays out (a claimed Agent
// whose files are gone is written whole, as `ronja import feature` writes
// one), and a reference keeps its spelling while it still names the live id.
// A new one is spelled as a sibling's file, a path this folder already names,
// "@feature", or the folder's alias, and otherwise as the literal id, which is
// reported. The prompt keeps its bytes while they deploy to what is live;
// otherwise it is the live prompt with each id the folder binds written as its
// alias.
//
// It never refuses undeployed_changes: nothing records what the folder last
// applied, so a committed change that was never deployed is replaced. See
// BL-6a74.
func pullAgent(ctx context.Context, client *api.Client, f *folder) (*pullPlan, error) {
	disk, _, err := readAgentFolder(f.Root)
	if err != nil {
		return nil, err
	}
	parsed, problems := disk.parse()
	if len(problems) > 0 {
		return nil, agentParseError(problems, "pulled")
	}

	plan := &pullPlan{files: map[string]*string{}}
	planned := map[string]*agentFile{}
	for p, file := range parsed {
		planned[p] = file
	}
	for _, address := range sortedKeys(f.managed.claims) {
		claim := f.managed.claims[address]
		row, err := client.GetAgent(ctx, claim.ResourceID)
		if err != nil {
			if s := api.StatusOf(err); s == 404 || s == 400 {
				return nil, &managedRefusal{Reason: syncReasonLost, Detail: fmt.Sprintf(
					"Agent %s, which this folder manages at %s on stack %q, cannot be read (deleted, or out of your reach) — there is nothing live to pull. Run `ronja sync apply --stack %s` to see the claim's state and its remedy",
					claim.ResourceID, address, f.Stack, f.Stack)}
			}
			return nil, fmt.Errorf("read Agent %s: %w", claim.ResourceID, err)
		}
		have := parsed[address]
		var tags taglist.List
		if have != nil {
			var changed bool
			if tags, changed, err = pulledTagList(ctx, client, api.TagTargetAgent, row.ID, have.Tags); err != nil {
				return nil, err
			}
			if wire, err := resolveAgentFile(f, have); err == nil && !changed {
				if changed, _ := agentDelta(have, wire, row); len(changed) == 0 {
					continue
				}
			}
		}
		file, literals := pulledAgentFile(f, address, have, row)
		file.Tags = tags
		settings, err := renderPulledAgent(f, address, file, row)
		if err != nil {
			return nil, err
		}
		planned[address] = file
		if before, ok := disk.settings[address]; !ok || before != settings {
			plan.files[address] = &settings
		}
		md := agentPromptPath(address)
		if before, ok := disk.prompts[address]; !ok || before != file.prompt {
			prompt := file.prompt
			plan.files[md] = &prompt
		}
		plan.literals = append(plan.literals, literals...)
	}
	plan.gate = func(ctx context.Context) error {
		return gateAgentFiles(ctx, client, f, planned)
	}
	plan.anchor = func(ctx context.Context, f *folder) ([]string, error) {
		res, err := runAgentPush(ctx, f, agentPushOptions{Pull: true})
		if err != nil {
			return nil, err
		}
		var pending []string
		for _, file := range res.Files {
			switch file.Outcome {
			case agentOutcomeUnchanged:
			case agentOutcomePending:
				pending = append(pending, fmt.Sprintf("%s — %s", file.Path, file.Error))
			default:
				return nil, fmt.Errorf("%s: the deploy in pull mode answered %q", file.Path, file.Outcome)
			}
		}
		return pending, nil
	}
	return plan, nil
}

// pulledAgentFile is the file the live row makes: every key `have` declares
// (all of them, for a file not in the folder), valued from the row.
func pulledAgentFile(f *folder, address string, have *agentFile, row *api.Agent) (*agentFile, []pullLiteral) {
	full := have == nil
	if have == nil {
		have = &agentFile{}
	}
	declares := func(present bool) bool { return full || present }
	str := func(s string) *string { return &s }
	list := func(in []string) *[]string {
		out := append([]string{}, in...)
		return &out
	}
	// The `tags` list is pullAgent's.
	out := &agentFile{}
	var literals []pullLiteral
	if declares(have.Name != nil) {
		out.Name = str(row.Name)
	}
	if declares(have.Description != nil) && (!full || row.Description != "") {
		out.Description = str(row.Description)
	}
	if declares(have.Icon != nil) && (!full || row.Icon != "") {
		out.Icon = str(row.Icon)
	}
	if declares(have.ModelTier != nil) && (!full || row.ModelTier != "") {
		out.ModelTier = str(row.ModelTier)
	}
	if declares(have.Effort != nil) && (!full || row.Effort != "") {
		out.Effort = str(row.Effort)
	}
	if declares(have.Concurrency != nil) {
		c := "allow"
		if row.Concurrency == "skip" {
			c = "skip"
		}
		out.Concurrency = &c
	}
	if declares(have.ApprovedTools != nil) && (!full || len(row.ApprovedTools) > 0) {
		out.ApprovedTools = list(row.ApprovedTools)
	}
	if declares(have.ApprovedToolGroups != nil) && (!full || len(row.ApprovedToolGroups) > 0) {
		out.ApprovedToolGroups = list(row.ApprovedToolGroups)
	}
	if declares(have.InputKinds != nil) && (!full || len(row.InputKinds) > 0) {
		out.InputKinds = list(row.InputKinds)
	}
	if declares(have.outputSchemaSet) && (!full || canonicalOutputSchema(row.OutputSchema) != "") {
		out.outputSchemaSet = true
		if canonicalOutputSchema(row.OutputSchema) != "" {
			out.OutputSchema = append(json.RawMessage{}, row.OutputSchema...)
		}
	}
	if declares(have.References != nil) && (!full || len(row.References) > 0) {
		refs := make([]agentFileRef, 0, len(row.References))
		for i, r := range row.References {
			kind := agentKindOfServer(r.ResourceKind)
			spelling := agentRefSpellingIn(f, have, kind, r.ResourceID)
			if spelling == r.ResourceID {
				literals = append(literals, pullLiteral{Path: address, Field: fmt.Sprintf("references[%d].ref", i), Kind: kind, ID: r.ResourceID})
			}
			refs = append(refs, agentFileRef{Kind: kind, Ref: spelling})
		}
		out.References = &refs
	}
	if declares(have.AllowedFolders != nil) && (!full || len(row.AllowedFolders) > 0) {
		folders := pulledFolderList(have.AllowedFolders, row.AllowedFolders)
		out.AllowedFolders = &folders
	}

	out.prompt = row.Prompt
	if have.prompt != "" {
		if wire, err := promptToWire(f.Codec, have.prompt); err == nil && normalizePrompt(wire) == row.Prompt {
			out.prompt = have.prompt
		}
	}
	if out.prompt == row.Prompt {
		out.prompt = promptToDisk(f.Codec, row.Prompt)
		before := map[string]bool{}
		for _, id := range promptIDs(have.prompt) {
			before[id] = true
		}
		for _, id := range promptIDs(out.prompt) {
			if before[id] {
				continue
			}
			before[id] = true
			for _, kind := range promptAliasKinds {
				if markers.IsResourceID(kind, id) {
					literals = append(literals, pullLiteral{Path: agentPromptPath(address), Kind: kind, ID: id})
					break
				}
			}
		}
	}
	return out, literals
}

// agentRefSpellingIn is how an Agent file names a live reference: the
// spelling the file already uses for it, else a sibling's file, a path into
// another folder this folder already resolves, "@feature", the folder's alias,
// and the literal id last.
func agentRefSpellingIn(f *folder, have *agentFile, kind, id string) string {
	if have.References != nil {
		for _, ref := range *have.References {
			if ref.Kind != kind {
				continue
			}
			if resolved, ok := agentRefResolves(f, ref); ok && resolved == id {
				return ref.Ref
			}
		}
	}
	if kind == markers.KindAgent {
		for _, p := range sortedKeys(f.Binding.Agents) {
			if f.Binding.Agents[p] == id {
				return p
			}
		}
	}
	for _, alias := range sortedKeys(f.addressBind) {
		if f.addressBind[alias] != id {
			continue
		}
		if rest, ok := strings.CutPrefix(alias, "path "+kind+" "); ok {
			from, address, _ := strings.Cut(rest, " ")
			return path.Join(from, address)
		}
	}
	if kind == markers.KindFeature && id == f.Binding.FeatureID {
		return featureSelfRef
	}
	if alias, ok := f.Codec.toAlias[aliasKey{kind: kind, name: id}]; ok {
		return alias
	}
	return id
}

// agentRefResolves resolves one reference spelling as a deploy would.
func agentRefResolves(f *folder, ref agentFileRef) (string, bool) {
	file := &agentFile{References: &[]agentFileRef{ref}, prompt: "x"}
	wire, err := resolveAgentFile(f, file)
	if err != nil || len(wire.references) != 1 {
		return "", false
	}
	return wire.references[0].ResourceID, true
}

// renderPulledAgent lays the settings file out and reads it back as a deploy
// would, so a pull that would not round-trip is refused before anything is
// written.
func renderPulledAgent(f *folder, address string, file *agentFile, row *api.Agent) (string, error) {
	body, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return "", err
	}
	text := string(body) + "\n"
	if file.outputSchemaSet && len(file.OutputSchema) == 0 {
		text, err = withNullOutputSchema(text)
		if err != nil {
			return "", err
		}
	}
	prompt := file.prompt
	parsed, err := parseAgentFile(address, text, &prompt)
	if err != nil {
		return "", pullInexpressible(f, fmt.Sprintf("%s would not be a file a deploy accepts: %v", address, err))
	}
	wire, err := resolveAgentFile(f, parsed)
	if err != nil {
		return "", pullInexpressible(f, fmt.Sprintf("%s: %v", address, err))
	}
	if changed, _ := agentDelta(parsed, wire, row); len(changed) > 0 {
		return "", pullInexpressible(f, fmt.Sprintf("%s would still differ from Agent %s in %s", address, row.ID, strings.Join(changed, ", ")))
	}
	return text, nil
}

// withNullOutputSchema writes a declared "no output contract" as
// `"outputSchema": null`, which omitempty drops.
func withNullOutputSchema(text string) (string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		return "", err
	}
	obj["outputSchema"] = json.RawMessage("null")
	ordered := make([]string, 0, len(obj))
	for _, k := range agentFileKeys {
		if _, ok := obj[k]; ok {
			ordered = append(ordered, k)
		}
	}
	var b strings.Builder
	b.WriteString("{\n")
	for i, k := range ordered {
		v, _ := json.MarshalIndent(obj[k], "  ", "  ")
		fmt.Fprintf(&b, "  %q: %s", k, v)
		if i < len(ordered)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("}\n")
	return b.String(), nil
}
