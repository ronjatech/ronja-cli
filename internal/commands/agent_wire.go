package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/api"
)

// agentWire is one file resolved for this stack: what the server is sent.
type agentWire struct {
	references []api.AgentReference
	prompt     string
}

// resolveAgentFile resolves a file's references and prompt for this stack.
// A same-folder reference reads the folder's binding as it stands, so a file
// is resolved after the files it names were created (agentOrder).
//
// What does not resolve is an *agentResolveError. When all of it is pending
// (agentRefPending), the wire is returned beside the error, holding what did
// resolve and the prompt with each pending alias spelled as itself.
func resolveAgentFile(f *folder, file *agentFile) (*agentWire, error) {
	failed := &agentResolveError{}
	add := func(line string, pending bool) {
		failed.lines = append(failed.lines, line)
		if !pending {
			failed.refusals = append(failed.refusals, line)
		}
	}
	out := &agentWire{}
	if file.References != nil {
		out.references = []api.AgentReference{}
		first := map[string]int{}
		for i, ref := range *file.References {
			where := fmt.Sprintf("references[%d] (%s %q)", i, ref.Kind, ref.Ref)
			id, err := resolveAgentRef(f, ref)
			if err != nil {
				pending := errors.As(err, new(*agentRefPending))
				failed.referencesPending = failed.referencesPending || pending
				add(fmt.Sprintf("%s: %v", where, err), pending)
				continue
			}
			// The server's key refuses a row named twice as a 5xx (BL-04de).
			key := ref.Kind + "\x00" + id
			if j, seen := first[key]; seen {
				prior := (*file.References)[j]
				add(fmt.Sprintf("%s: names the %s %s, as references[%d] (%s %q) does — an Agent names a row once, so remove one of them",
					where, ref.Kind, id, j, prior.Kind, prior.Ref), false)
				continue
			}
			first[key] = i
			out.references = append(out.references, api.AgentReference{ResourceID: id, ResourceKind: agentReferenceKinds[ref.Kind]})
		}
	}
	prompt, err := promptToWire(f.Codec, file.prompt)
	if err != nil {
		pending := false
		if len(f.addressPending) > 0 {
			if spelled, perr := promptToWire(f.pendingCodec(), file.prompt); perr == nil {
				prompt, pending = spelled, true
			}
		}
		add(fmt.Sprintf("%s: %v", "the prompt", err), pending)
	}
	out.prompt = prompt
	switch {
	case len(failed.refusals) > 0:
		return nil, failed
	case len(failed.lines) > 0:
		return out, failed
	}
	return out, nil
}

// agentResolveError is a file that does not resolve for this stack, one line
// per reference or prompt, in the file's order.
type agentResolveError struct {
	lines []string
	// refusals are the lines no run resolves: every line but a pending one.
	refusals          []string
	referencesPending bool
}

func (e *agentResolveError) Error() string { return strings.Join(e.lines, "\n    ") }

// refusal is what no run of this stack resolves, "" when every line is pending.
func (e *agentResolveError) refusal() string { return strings.Join(e.refusals, "\n    ") }

// agentCreateInput is the create body for a file.
func agentCreateInput(featureID, name string, file *agentFile, wire *agentWire) api.AgentCreateInput {
	in := api.AgentCreateInput{
		FeatureID: featureID, Name: name, Description: file.Description, Icon: file.Icon,
		Prompt: wire.prompt, ModelTier: file.ModelTier, Effort: file.Effort,
		References: wire.references, Concurrency: file.Concurrency,
	}
	if file.ApprovedTools != nil {
		in.ApprovedTools = *file.ApprovedTools
	}
	if file.ApprovedToolGroups != nil {
		in.ApprovedToolGroups = *file.ApprovedToolGroups
	}
	if file.InputKinds != nil {
		in.InputKinds = *file.InputKinds
	}
	if file.outputSchemaSet && len(file.OutputSchema) > 0 {
		in.OutputSchema = file.OutputSchema
	}
	if file.AllowedFolders != nil {
		in.AllowedFolders = folderListToWire(*file.AllowedFolders)
	}
	return in
}

// agentDelta is what a file declares that the live Agent does not hold, as
// the field names and the patch that writes them. Fields the file leaves out
// are never compared.
func agentDelta(file *agentFile, wire *agentWire, row *api.Agent) ([]string, api.AgentPatch) {
	var changed []string
	var patch api.AgentPatch
	str := func(name string, want *string, have string, set func(*string)) {
		if want != nil && *want != have {
			changed = append(changed, name)
			set(want)
		}
	}
	str("name", file.Name, row.Name, func(v *string) { patch.Name = v })
	str("description", file.Description, row.Description, func(v *string) { patch.Description = v })
	str("icon", file.Icon, row.Icon, func(v *string) { patch.Icon = v })
	str("modelTier", file.ModelTier, row.ModelTier, func(v *string) { patch.ModelTier = v })
	str("effort", file.Effort, row.Effort, func(v *string) { patch.Effort = v })
	if file.Concurrency != nil && agentConcurrency(*file.Concurrency) != agentConcurrency(row.Concurrency) {
		changed = append(changed, "concurrency")
		patch.Concurrency = file.Concurrency
	}
	list := func(name string, want *[]string, have []string, set func(*[]string)) {
		if want != nil && !sameStringSet(*want, have) {
			changed = append(changed, name)
			set(want)
		}
	}
	list("approvedTools", file.ApprovedTools, row.ApprovedTools, func(v *[]string) { patch.ApprovedTools = v })
	list("approvedToolGroups", file.ApprovedToolGroups, row.ApprovedToolGroups, func(v *[]string) { patch.ApprovedToolGroups = v })
	list("inputKinds", file.InputKinds, row.InputKinds, func(v *[]string) { patch.InputKinds = v })
	if file.outputSchemaSet && canonicalOutputSchema(file.OutputSchema) != canonicalOutputSchema(row.OutputSchema) {
		changed = append(changed, "outputSchema")
		patch.SetOutputSchema, patch.OutputSchema = true, file.OutputSchema
	}
	if file.AllowedFolders != nil && !sameFolderList(*file.AllowedFolders, row.AllowedFolders) {
		changed = append(changed, "allowedFolders")
		folders := folderListToWire(*file.AllowedFolders)
		patch.AllowedFolders = &folders
	}
	if wire.references != nil && !sameAgentReferences(wire.references, row.References) {
		changed = append(changed, "references")
		refs := wire.references
		patch.References = &refs
	}
	if normalizePrompt(wire.prompt) != row.Prompt {
		changed = append(changed, "prompt")
		prompt := wire.prompt
		patch.Prompt = &prompt
	}
	return changed, patch
}

// agentConcurrency reads "allow", "" and an absent policy as one.
func agentConcurrency(v string) string {
	if v == "allow" {
		return ""
	}
	return v
}

// canonicalOutputSchema is an output contract as the server stores it — with
// its default top-level `"type": "object"` — in one spelling; "" for none.
func canonicalOutputSchema(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return string(raw)
	}
	if _, ok := obj["type"]; !ok {
		obj["type"] = "object"
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return string(raw)
	}
	return string(out)
}

func sameAgentReferences(a, b []api.AgentReference) bool {
	key := func(refs []api.AgentReference) []string {
		out := make([]string, 0, len(refs))
		for _, r := range refs {
			out = append(out, r.ResourceKind+"\x00"+r.ResourceID)
		}
		return out
	}
	return sameStringSet(key(a), key(b))
}
