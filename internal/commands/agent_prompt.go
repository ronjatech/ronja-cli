package commands

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/ronjatech/ronja-cli/internal/markers"
)

// An Agent's prompt names rows by id inside `{{…}}` (the server wraps a bare
// id when it saves: backend agent/tools wrapBareResourceIDs). In a folder an
// id this stack binds through an alias is written `{{<kind>:<alias>}}` instead,
// so a prompt pulled from one stack deploys to another with that stack's ids;
// an id no alias binds stays as it is.

// promptIDPattern is the server's resourceIDPattern (backend
// agent/tools/mcp_schedule.go), byte for byte: agent/tools'
// TestPromptIDPatternIsTheCLIs reads this literal. A narrower or wider copy
// would wrap differently from the server, and every deploy would then report
// a prompt the server already holds as changed.
var promptIDPattern = regexp.MustCompile(`(?:workflow-[0-9a-v]{20}|note-[0-9a-v]{20}|skill-[0-9a-v]{20}|script-[0-9a-v]{20}|table-[0-9a-v]{20}|modelv2-[0-9a-v]{20}|memo-[0-9a-v]{20}|memo-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|memo_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|collection-[0-9a-v]{20}|col-[0-9a-v]{20}|collection_(?:[a-z]+_)?tenant-[0-9a-v]{20}(?:_[a-z0-9-]+)*|secret-[0-9a-v]{20}|data_app-[0-9a-v]{20}|mcpsrv-[0-9a-v]{20}|agent-[0-9a-v]{20}|sjob-[0-9a-v]{20}|mailbox-[0-9a-v]{20}|cdx-[0-9a-v]{20})`)

// promptAliasPattern is the folder's spelling of an aliased id in a prompt.
var promptAliasPattern = regexp.MustCompile(`^\s*([a-z]+):([A-Za-z0-9][A-Za-z0-9._-]*)\s*$`)

// promptAliasKinds are the dependency kinds a prompt may name by alias: every
// alias kind whose ids the server recognises in a prompt.
var promptAliasKinds = []string{
	markers.KindTable, markers.KindWorkflow, markers.KindNote, markers.KindSecret,
	markers.KindDataApp, markers.KindMCPServer, markers.KindAgent, markers.KindFeature,
	markers.KindMailbox, markers.KindCodex,
}

// normalizePrompt is what the server stores for a prompt it is sent: every
// bare id outside a `{{…}}` block wrapped in one.
func normalizePrompt(prompt string) string {
	if prompt == "" {
		return prompt
	}
	var b strings.Builder
	i := 0
	for i < len(prompt) {
		if i+1 < len(prompt) && prompt[i] == '{' && prompt[i+1] == '{' {
			if rel := strings.Index(prompt[i+2:], "}}"); rel >= 0 {
				end := i + 2 + rel + 2
				b.WriteString(prompt[i:end])
				i = end
				continue
			}
		}
		next := strings.Index(prompt[i:], "{{")
		segEnd := len(prompt)
		if next >= 0 {
			segEnd = i + next
		}
		b.WriteString(promptIDPattern.ReplaceAllString(prompt[i:segEnd], "{{$0}}"))
		i = segEnd
	}
	return b.String()
}

// promptBlocks calls fn with the inside of every `{{…}}` block, replacing the
// block with what fn returns (the block unchanged when fn answers ok false).
func promptBlocks(prompt string, fn func(inner string) (string, bool)) string {
	var b strings.Builder
	i := 0
	for {
		start := strings.Index(prompt[i:], "{{")
		if start < 0 {
			b.WriteString(prompt[i:])
			return b.String()
		}
		start += i
		rel := strings.Index(prompt[start+2:], "}}")
		if rel < 0 {
			b.WriteString(prompt[i:])
			return b.String()
		}
		end := start + 2 + rel + 2
		b.WriteString(prompt[i:start])
		if sub, ok := fn(prompt[start+2 : end-2]); ok {
			b.WriteString("{{" + sub + "}}")
		} else {
			b.WriteString(prompt[start:end])
		}
		i = end
	}
}

// promptAliasUse is one `{{<kind>:<alias>}}` in a prompt.
type promptAliasUse struct{ Kind, Alias string }

// promptAliases lists the aliased ids a prompt names, in order.
func promptAliases(prompt string) []promptAliasUse {
	var out []promptAliasUse
	promptBlocks(prompt, func(inner string) (string, bool) {
		if m := promptAliasPattern.FindStringSubmatch(inner); m != nil {
			out = append(out, promptAliasUse{Kind: m[1], Alias: m[2]})
		}
		return "", false
	})
	return out
}

// promptIDs lists the ids a prompt names in a `{{…}}` block or bare, in order.
func promptIDs(prompt string) []string {
	return promptIDPattern.FindAllString(normalizePrompt(prompt), -1)
}

// promptToWire resolves a prompt's aliases to this stack's ids. An alias the
// codec does not bind is an error naming it, so nothing unresolved is sent.
func promptToWire(codec aliasCodec, prompt string) (string, error) {
	var missing []string
	out := promptBlocks(prompt, func(inner string) (string, bool) {
		m := promptAliasPattern.FindStringSubmatch(inner)
		if m == nil {
			return "", false
		}
		if !isPromptAliasKind(m[1]) {
			missing = append(missing, fmt.Sprintf("{{%s}} names a %q, which is not a kind a prompt can name by alias (%s)", strings.TrimSpace(inner), m[1], strings.Join(promptAliasKinds, ", ")))
			return "", false
		}
		id, ok := codec.resolve(m[1], m[2])
		if !ok {
			missing = append(missing, fmt.Sprintf("{{%s}}: alias %q is not a %s this stack binds — declare it under \"dependencies\" and bind it, or write the id", strings.TrimSpace(inner), m[2], m[1]))
			return "", false
		}
		lead, _, trail := spacedBlock(inner)
		return lead + id + trail, true
	})
	if len(missing) > 0 {
		sort.Strings(missing)
		return "", fmt.Errorf("%s", strings.Join(missing, "; "))
	}
	return out, nil
}

// promptToDisk writes the ids of a live prompt that this stack binds through
// an alias as that alias.
func promptToDisk(codec aliasCodec, prompt string) string {
	if len(codec.toAlias) == 0 {
		return prompt
	}
	return promptBlocks(prompt, func(inner string) (string, bool) {
		lead, id, trail := spacedBlock(inner)
		if !promptIDPattern.MatchString(id) || promptIDPattern.FindString(id) != id {
			return "", false
		}
		for _, kind := range promptAliasKinds {
			if !markers.IsResourceID(kind, id) {
				continue
			}
			if alias, ok := codec.toAlias[aliasKey{kind: kind, name: id}]; ok {
				return lead + kind + ":" + alias + trail, true
			}
		}
		return "", false
	})
}

func isPromptAliasKind(kind string) bool { return slices.Contains(promptAliasKinds, kind) }

// spacedBlock splits a block's inside into its spacing and what it names: the
// spacing is kept both ways, since the server stores a prompt as sent and a
// `{{ id }}` written back as `{{id}}` would read as a change on every deploy.
func spacedBlock(inner string) (lead, core, trail string) {
	core = strings.TrimSpace(inner)
	if core == "" {
		return inner, "", ""
	}
	start := strings.Index(inner, core)
	return inner[:start], core, inner[start+len(core):]
}
