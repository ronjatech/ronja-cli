package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// Each Agent of the feature becomes a `<slug>.json` and its `<slug>.md`
// prompt in one Agent folder. The file declares every field the row holds,
// and names what it references the way the portability pass decided: a
// sibling Agent by its file ("other.json"), a row imported into another folder
// by address, the Agent's own feature as "@feature", and anything else as a
// data source bound in the importing stack. An id in the prompt that the
// folder binds through an alias is written as that alias. The file is then
// read back as a deploy reads it, and one that would not round-trip refuses
// the import before anything is written.

// agentBody is one Agent's two files.
type agentBody struct{ settings, prompt string }

// agentFileFor renders one row as its files.
func (imp *featureImport) agentFileFor(f *importFolder, address string, row *api.Agent) (agentBody, error) {
	fail := func(format string, args ...any) (agentBody, error) {
		return agentBody{}, fmt.Errorf("Agent %s (%s) %s", row.ID, row.Name, fmt.Sprintf(format, args...))
	}
	str := func(s string) *string { return &s }
	list := func(in []string) *[]string {
		if len(in) == 0 {
			return nil
		}
		out := append([]string{}, in...)
		return &out
	}
	concurrency := "allow"
	if row.Concurrency == "skip" {
		concurrency = "skip"
	}
	file := agentFile{
		Name: str(row.Name), Concurrency: &concurrency,
		ApprovedTools: list(row.ApprovedTools), ApprovedToolGroups: list(row.ApprovedToolGroups), InputKinds: list(row.InputKinds),
	}
	if row.Description != "" {
		file.Description = str(row.Description)
	}
	if row.Icon != "" {
		file.Icon = str(row.Icon)
	}
	if row.ModelTier != "" {
		file.ModelTier = str(row.ModelTier)
	}
	if row.Effort != "" {
		file.Effort = str(row.Effort)
	}
	if canonicalOutputSchema(row.OutputSchema) != "" {
		file.OutputSchema = row.OutputSchema
	}
	refs := make([]agentFileRef, 0, len(row.References))
	for _, r := range row.References {
		kind := agentKindOfServer(r.ResourceKind)
		if kind == "" {
			return fail("references a %s, which an Agent file cannot name (its kinds are %s), so it was not imported; this is a bug in ronja",
				r.ResourceKind, strings.Join(sortedKeys(agentReferenceKinds), ", "))
		}
		refs = append(refs, agentFileRef{Kind: kind, Ref: imp.agentRefSpelling(f, kind, r.ResourceID)})
	}
	file.References = &refs
	if tags := f.tags[address]; len(tags) > 0 {
		file.Tags = recordedNames(tags)
	}
	if len(row.AllowedFolders) > 0 {
		folders := pulledFolderList(nil, row.AllowedFolders)
		file.AllowedFolders = &folders
	}

	body, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return agentBody{}, err
	}
	out := agentBody{settings: string(body) + "\n", prompt: promptToDisk(f.codec(), row.Prompt)}

	// The round trip, checked as a deploy reads it.
	parsed, err := parseAgentFile(address, out.settings, &out.prompt)
	if err != nil {
		return fail("cannot be written as files a deploy accepts: %v", err)
	}
	wire, err := imp.agentWireOf(f, parsed)
	if err != nil {
		return fail("%v", err)
	}
	if changed, _ := agentDelta(parsed, wire, row); len(changed) > 0 {
		return fail("would not read back as written — %s differ — so it was not imported; this is a bug in ronja", strings.Join(changed, ", "))
	}
	return out, nil
}

// agentRefSpelling is how an Agent file of folder f names one reference.
func (imp *featureImport) agentRefSpelling(f *importFolder, kind, id string) string {
	if kind == markers.KindFeature && id == imp.feature.ID {
		return featureSelfRef
	}
	if target := imp.byID[id]; target != nil && target.folder == f {
		return target.address
	}
	if alias, ok := f.aliasOf[targetKey(kind, id)]; ok {
		return alias
	}
	return id
}

// agentWireOf resolves a rendered file as a deploy into the importing stack
// would: the files are not on disk yet, so a sibling is read from the plan.
func (imp *featureImport) agentWireOf(f *importFolder, file *agentFile) (*agentWire, error) {
	codec := f.codec()
	out := &agentWire{references: []api.AgentReference{}}
	for _, ref := range *file.References {
		id := ref.Ref
		switch {
		case markers.IsResourceID(ref.Kind, ref.Ref):
		case ref.Kind == markers.KindFeature && ref.Ref == featureSelfRef:
			id = imp.feature.ID
		default:
			if sibling := f.agents[ref.Ref]; sibling != nil {
				id = sibling.ID
			} else if bound, ok := codec.resolve(ref.Kind, ref.Ref); ok {
				id = bound
			} else {
				return nil, fmt.Errorf("names %q, which this import neither binds nor holds; this is a bug in ronja", ref.Ref)
			}
		}
		out.references = append(out.references, api.AgentReference{ResourceID: id, ResourceKind: agentReferenceKinds[ref.Kind]})
	}
	prompt, err := promptToWire(codec, file.prompt)
	if err != nil {
		return nil, err
	}
	out.prompt = prompt
	return out, nil
}

// writeAgents lays the Agent folder down: each Agent's two files, ronja.json
// with the stack and declarations, and the lock with each row's id, its
// `updatedAt` anchor and the tags its file lists.
func (imp *featureImport) writeAgents(f *importFolder, root string, hooks cloneHooks) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", root, err)
	}
	for _, address := range sortedKeys(f.agentBodies) {
		body := f.agentBodies[address]
		if err := wfdir.WriteFile(root, address, body.settings); err != nil {
			return fmt.Errorf("write %s: %w", address, err)
		}
		if err := wfdir.WriteFile(root, agentPromptPath(address), body.prompt); err != nil {
			return fmt.Errorf("write %s: %w", agentPromptPath(address), err)
		}
	}
	key := wfdir.InstanceKey{URL: imp.resolved.URL, TenantID: imp.resolved.TenantID}
	manifest := &wfdir.Manifest{Kind: wfdir.KindAgent, Title: imp.feature.Name}
	binding := wfdir.Binding{FeatureID: imp.feature.ID, Agents: map[string]string{}}
	for address, row := range f.agents {
		binding.Agents[address] = row.ID
	}
	lock := &wfdir.Lock{}
	if err := recordFirstBindingInto(manifest, lock, key, binding); err != nil {
		return err
	}
	stampSpace(manifest, flagStack, hooks.space)
	for _, address := range sortedKeys(f.agents) {
		row := f.agents[address]
		lock.SetAgentSeen(imp.stack, address, row.ID, row.Stamp())
		lock.SetTagsApplied(imp.stack, f.Kind, address, row.ID, f.tags[address])
	}
	hooks.finishManifest(manifest)
	return wfdir.SaveFolder(root, manifest, lock)
}
