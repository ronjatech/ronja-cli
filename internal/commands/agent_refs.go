package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/markers"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// agentPathRef is a reference that names another file of the tree.
type agentPathRef struct {
	// Same is a settings file of this folder, by its address.
	Same string
	// Dep is the address dependency a reference into another folder reads as.
	Dep wfdir.Dependency
}

// isAgentPathRef reports whether a ref is a path rather than an id or alias.
func isAgentPathRef(kind, ref string) bool {
	if markers.IsResourceID(kind, ref) {
		return false
	}
	return strings.Contains(ref, "/") || strings.HasSuffix(ref, ".json")
}

// agentPathRefOf reads a path reference as the address it names: the folder
// holding the path (its nearest ronja.json) and the path within it.
func agentPathRefOf(root, kind, ref string) (agentPathRef, error) {
	target := filepath.Clean(filepath.Join(root, filepath.FromSlash(ref)))
	info, err := os.Stat(target)
	if err != nil {
		return agentPathRef{}, fmt.Errorf("%q names nothing in this tree (the path is relative to this folder)", ref)
	}
	start := filepath.Dir(target)
	if info.IsDir() {
		start = target
	}
	other, err := wfdir.FindRoot(start)
	if err != nil {
		return agentPathRef{}, fmt.Errorf("%q is in no Ronja folder: nothing above it holds a %s", ref, wfdir.ManifestName)
	}
	address := ""
	if other != target {
		rel, err := filepath.Rel(other, target)
		if err != nil {
			return agentPathRef{}, err
		}
		address = filepath.ToSlash(rel)
	}
	if realPath(other) == realPath(root) {
		if kind != markers.KindAgent || address == "" {
			return agentPathRef{}, fmt.Errorf("%q names this folder, which holds Agents: a %s reference here names one of its .json files", ref, kind)
		}
		return agentPathRef{Same: address}, nil
	}
	from, err := filepath.Rel(root, other)
	if err != nil {
		return agentPathRef{}, err
	}
	return agentPathRef{Dep: wfdir.Dependency{Kind: kind, From: filepath.ToSlash(from), Address: address}}, nil
}

// agentPathAlias is the key a path reference into another folder resolves
// under in the folder's address results. It holds spaces, which no alias may,
// so it never meets a declared one.
func agentPathAlias(d wfdir.Dependency) string {
	return "path " + d.Kind + " " + d.From + " " + d.Address
}

// agentPathDependencies are every path reference into another folder that
// the folder's parseable files make, keyed by agentPathAlias.
func agentPathDependencies(root string, parsed map[string]*agentFile) map[string]wfdir.Dependency {
	out := map[string]wfdir.Dependency{}
	for _, p := range sortedKeys(parsed) {
		file := parsed[p]
		if file.References == nil {
			continue
		}
		for _, ref := range *file.References {
			if !isAgentPathRef(ref.Kind, ref.Ref) {
				continue
			}
			pr, err := agentPathRefOf(root, ref.Kind, ref.Ref)
			if err != nil || pr.Same != "" {
				continue
			}
			out[agentPathAlias(pr.Dep)] = pr.Dep
		}
	}
	return out
}

// agentSameFolderRefs lists, per settings file, the files of its own folder it
// references that have no Agent yet (bound maps a file to its Agent). A
// reference to one that exists resolves to its id whatever the order, so
// Agents that exist may name each other in a circle.
func agentSameFolderRefs(root string, parsed map[string]*agentFile, bound map[string]string) map[string][]string {
	out := map[string][]string{}
	for _, p := range sortedKeys(parsed) {
		file := parsed[p]
		if file.References == nil {
			continue
		}
		for _, ref := range *file.References {
			if !isAgentPathRef(ref.Kind, ref.Ref) {
				continue
			}
			if pr, err := agentPathRefOf(root, ref.Kind, ref.Ref); err == nil && pr.Same != "" && bound[pr.Same] == "" {
				out[p] = append(out[p], pr.Same)
			}
		}
	}
	return out
}

// agentOrder orders a folder's settings files so a file referencing another of
// the folder comes after it (Kahn, ties by path). A cycle, a new Agent naming
// itself included, is an error naming its files: no order creates them with
// their references.
func agentOrder(paths []string, refs map[string][]string) ([]string, error) {
	in := map[string]bool{}
	for _, p := range paths {
		in[p] = true
	}
	needs := map[string]int{}
	after := map[string][]string{}
	for _, p := range paths {
		seen := map[string]bool{}
		for _, q := range refs[p] {
			if !in[q] || seen[q] {
				continue
			}
			seen[q] = true
			after[q] = append(after[q], p)
			needs[p]++
		}
	}
	var ready, order []string
	for _, p := range paths {
		if needs[p] == 0 {
			ready = append(ready, p)
		}
	}
	for len(ready) > 0 {
		sort.Strings(ready)
		p := ready[0]
		ready = ready[1:]
		order = append(order, p)
		for _, q := range after[p] {
			needs[q]--
			if needs[q] == 0 {
				ready = append(ready, q)
			}
		}
	}
	if len(order) < len(paths) {
		var cycle []string
		for _, p := range paths {
			if needs[p] > 0 {
				cycle = append(cycle, p)
			}
		}
		sort.Strings(cycle)
		return nil, &agentCycleError{paths: cycle}
	}
	return order, nil
}

// agentCycleError is a folder whose new Agents reference each other, or one
// itself, in a loop.
type agentCycleError struct{ paths []string }

func (e *agentCycleError) Error() string {
	if len(e.paths) == 1 {
		return fmt.Sprintf("%s names itself and has no Agent yet, so it cannot be created with that reference — drop the reference for the first deploy, then add it back", e.paths[0])
	}
	return fmt.Sprintf("these new Agents reference each other in a loop (%s), so there is no order to create them in — drop one of the references for the first deploy, then add it back once they exist", strings.Join(e.paths, ", "))
}

// agentRefPending is a reference to a row this run creates before the file
// naming it is written: a sibling Agent file (agentOrder), or a row of another
// folder the run deploys first (addressPending). At write it has resolved, so
// one still pending there is refused in its message.
type agentRefPending struct{ msg string }

func (e *agentRefPending) Error() string { return e.msg }

// resolveAgentRef is one reference's id for this stack, or why it has none.
func resolveAgentRef(f *folder, ref agentFileRef) (string, error) {
	switch {
	case markers.IsResourceID(ref.Kind, ref.Ref):
		return ref.Ref, nil
	case ref.Kind == markers.KindFeature && ref.Ref == featureSelfRef:
		if f.Binding.FeatureID == "" {
			return "", fmt.Errorf("names the feature %s deploys to, and it names none", describeStackFor(f.Stack))
		}
		return f.Binding.FeatureID, nil
	case isAgentPathRef(ref.Kind, ref.Ref):
		pr, err := agentPathRefOf(f.Root, ref.Kind, ref.Ref)
		switch {
		case err != nil:
			return "", err
		case pr.Same != "":
			if id := f.Binding.Agents[pr.Same]; id != "" {
				return id, nil
			}
			if !isAgentSettingsFile(f.Root, pr.Same) {
				return "", fmt.Errorf("%s is not one of this folder's Agent settings files, so it names no Agent", pr.Same)
			}
			return "", &agentRefPending{fmt.Sprintf("%s has no Agent on %s yet, and this run does not create it first", pr.Same, describeStackFor(f.Stack))}
		}
		alias := agentPathAlias(pr.Dep)
		if bound, ok := f.addressBind[alias]; ok {
			return bound, nil
		}
		if e, failed := f.addressErrors[alias]; failed {
			if _, pending := f.addressPending[alias]; pending {
				return "", &agentRefPending{e.Detail}
			}
			return "", errors.New(e.Detail)
		}
		return "", errors.New("it was not resolved — this command does not read the other folder's state")
	}
	if bound, ok := f.Codec.resolve(ref.Kind, ref.Ref); ok {
		return bound, nil
	}
	if e, failed := f.addressErrors[ref.Ref]; failed && f.pendingAddress(ref.Kind, ref.Ref) {
		return "", &agentRefPending{e.Detail}
	}
	return "", fmt.Errorf("alias %q has no bind in %s — declare it under \"dependencies\" as a %s and bind it (`ronja bind`), write the %s's id, or a path to it in this tree",
		ref.Ref, describeStackFor(f.Stack), ref.Kind, ref.Kind)
}

// isAgentSettingsFile reports whether p is one of the folder's Agent settings
// files, the set agentOrder orders.
func isAgentSettingsFile(root, p string) bool {
	settings, _, err := readLocalFiles(root, wfdir.AgentKind)
	_, ok := settings[p]
	return err == nil && ok
}

// agentFieldRefs are the alias-eligible values an Agent folder writes — its
// references' aliases and ids, and the prompts' aliases and ids — for the
// alias pre-flight's use and literal-id legs.
func agentFieldRefs(root string) []fieldRef {
	folder, _, err := readAgentFolder(root)
	if err != nil {
		return nil
	}
	parsed, _ := folder.parse()
	var out []fieldRef
	for _, p := range sortedKeys(parsed) {
		file := parsed[p]
		if file.References != nil {
			for i, ref := range *file.References {
				if isAgentPathRef(ref.Kind, ref.Ref) || (ref.Kind == markers.KindFeature && ref.Ref == featureSelfRef) {
					continue
				}
				out = append(out, fieldRef{Where: fmt.Sprintf("%s → references[%d]", p, i), Kind: ref.Kind, Value: ref.Ref})
			}
		}
		md := agentPromptPath(p)
		for _, use := range promptAliases(file.prompt) {
			out = append(out, fieldRef{Where: md, Kind: use.Kind, Value: use.Alias})
		}
		for _, id := range promptIDs(file.prompt) {
			for _, kind := range promptAliasKinds {
				if markers.IsResourceID(kind, id) {
					out = append(out, fieldRef{Where: md, Kind: kind, Value: id})
					break
				}
			}
		}
	}
	return out
}

// agentLiteralIDWarnings names each id a prompt or a reference pins that no
// alias of this stack binds: deployed to another stack it names this one's
// row. An id an alias binds is refused instead (literalBindTargets).
func agentLiteralIDWarnings(f *folder, fields []fieldRef) []string {
	bound := f.Codec.bindTargets()
	var out []string
	for _, field := range fields {
		if !markers.IsResourceID(field.Kind, field.Value) {
			continue
		}
		if _, ok := bound[field.Value]; ok {
			continue
		}
		out = append(out, fmt.Sprintf("%s names %s by its id, which pins this stack's row: another stack deploys the same id. Declare it under \"dependencies\" and write the alias instead", field.Where, field.Value))
	}
	return out
}

// agentReferences is `sync check` for an Agent folder: each file's references
// and each id or alias its prompt names, resolved for this stack and asked
// about. An id no alias binds is a warning (agentLiteralIDWarnings).
func agentReferences(ctx context.Context, f *folder, checker *edgeChecker) (
	edges []syncEdgeReport, findings, warnings []string, reason, detail string) {
	_, aliases, err := folderSourceAndAliases(f)
	if err != nil {
		return nil, nil, nil, syncReasonFolderRefused, err.Error()
	}
	edges = append(edges, dependencyEdges(f.Manifest, aliases)...)
	warnings = append(warnings, aliases.Warnings...)
	warnings = append(warnings, agentLiteralIDWarnings(f, agentFieldRefs(f.Root))...)

	folder, _, err := readAgentFolder(f.Root)
	if err != nil {
		return nil, nil, nil, syncReasonFolderRefused, err.Error()
	}
	parsed, problems := folder.parse()
	if _, err := agentOrder(sortedKeys(parsed), agentSameFolderRefs(f.Root, parsed, f.Binding.Agents)); err != nil {
		return nil, nil, nil, syncReasonCyclicDependency, err.Error()
	}
	for _, p := range sortedKeys(problems) {
		edges = append(edges, syncEdgeReport{Kind: "dependency", Where: p, Verdict: edgeUnresolved,
			Detail: fmt.Sprintf("%s is not a valid Agent declaration, so its references could not be read: %v", p, problems[p])})
	}
	resolveRef := func(kind, value string) (string, string) {
		id, ok := f.Codec.resolve(kind, value)
		if !ok {
			return "", fmt.Sprintf("%q is not a %s id and nothing here binds it to one", value, kind)
		}
		return id, ""
	}
	for _, p := range sortedKeys(parsed) {
		file := parsed[p]
		if file.References != nil {
			for i, ref := range *file.References {
				edge := syncEdgeReport{Kind: ref.Kind, Ref: ref.Ref, Where: fmt.Sprintf("%s → references[%d]", p, i)}
				switch {
				case markers.IsResourceID(ref.Kind, ref.Ref):
					edge.ID = ref.Ref
				case ref.Kind == markers.KindFeature && ref.Ref == featureSelfRef:
					if edge.ID = f.Binding.FeatureID; edge.ID == "" {
						edge.Verdict, edge.Detail = edgeUnresolved, fmt.Sprintf("%q names the feature this stack deploys to, and the stack names none", featureSelfRef)
					}
				case isAgentPathRef(ref.Kind, ref.Ref):
					pr, err := agentPathRefOf(f.Root, ref.Kind, ref.Ref)
					switch {
					case err != nil:
						edge.Verdict, edge.Detail = edgeUnresolved, err.Error()
					case pr.Same != "":
						id, err := resolveAgentRef(f, ref)
						if errors.As(err, new(*agentRefPending)) {
							// A sibling with no Agent yet: the deploy creates it first.
							continue
						}
						if edge.ID = id; err != nil {
							edge.Verdict, edge.Detail = edgeUnresolved, err.Error()
						}
					default:
						alias := agentPathAlias(pr.Dep)
						if id, ok := f.addressBind[alias]; ok {
							edge.ID = id
						} else if e, failed := f.addressErrors[alias]; failed {
							edge.Verdict, edge.Detail = edgeUnresolved, e.Detail
						} else {
							edge.Verdict, edge.Detail = edgeUnresolved, "not resolved: this command did not read the other folder's state"
						}
					}
				default:
					if edge.ID, edge.Detail = resolveRef(ref.Kind, ref.Ref); edge.ID == "" {
						edge.Verdict = edgeUnresolved
					}
				}
				edges = append(edges, edge)
			}
		}
		md := agentPromptPath(p)
		for _, use := range promptAliases(file.prompt) {
			edge := syncEdgeReport{Kind: use.Kind, Ref: use.Alias, Where: md}
			if !isPromptAliasKind(use.Kind) {
				edge.Kind, edge.Verdict, edge.Detail = "dependency", edgeUnresolved, fmt.Sprintf("%q is not a kind a prompt can name by alias", use.Kind)
			} else if edge.ID, edge.Detail = resolveRef(use.Kind, use.Alias); edge.ID == "" {
				edge.Verdict = edgeUnresolved
			}
			edges = append(edges, edge)
		}
		for _, id := range promptIDs(file.prompt) {
			for _, kind := range promptAliasKinds {
				if markers.IsResourceID(kind, id) {
					edges = append(edges, syncEdgeReport{Kind: kind, Ref: id, Where: md, ID: id})
					break
				}
			}
		}
	}
	return checker.apply(ctx, edges), addressFormatFindings(f.Manifest), warnings, "", ""
}
