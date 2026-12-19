// Package taglist reads the `tags` list a repository file declares: a
// metric's, a workflow's or data app's ronja.json, an automation's or Agent's
// file, and a table file under tables/.
//
// The list holds tag NAMES, never ids: a folder deployed to two organizations
// names one tag the same way in both. A name shaped like an id is not refused
// here: the server refuses it, and a tag already on the resource is never sent.
package taglist

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MaxNameBytes and MaxTags are the server's two tag caps (rtag.MaxTagNameLen,
// rtag.MaxTagsPerResource), mirrored so a file that breaks either is refused
// where it was written.
//
// ⚠️ BYTES, NOT CHARACTERS: the server measures a name with len().
//
// ⚠️ MaxTags bounds the FILE only: the server's cap is on the resource's FINAL
// set, which also holds what colleagues added in the web app. The push checks
// that against the tags it has just read.
const (
	MaxNameBytes = 64
	MaxTags      = 20
)

// List is a parsed `tags` value: names trimmed and otherwise as spelled. It is
// three-state: nil (no key) leaves the resource's tags alone, an empty list
// asserts none. A file's field is a List, never a *List, tagged `omitzero` so
// [] is written and nil is not: encoding/json hands `null` to a value field's
// UnmarshalJSON, which refuses it, where a pointer field would quietly read it
// as no key.
type List []string

// UnmarshalJSON refuses every shape Parse refuses, `null` included.
func (l *List) UnmarshalJSON(raw []byte) error {
	names, err := Parse(raw)
	if err != nil {
		return err
	}
	*l = names
	return nil
}

// Names is the list as a plain slice; nil for no key.
func (l List) Names() []string { return l }

// Parse reads a `tags` value, refusing every shape the server would refuse and
// one it would not: a DUPLICATE after case-folding, which the server would
// collapse into one tag while the file still says two.
//
// `null` is refused rather than read as absent: the person who wrote it more
// likely meant `[]`, which is the opposite of no key.
func Parse(raw []byte) ([]string, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("this file's \"tags\" is not a list of names (%s) — write [\"Finance\", \"Sales\"], write [] to assert none, or remove the key to leave the tags alone", string(raw))
	}
	if len(entries) > MaxTags {
		return nil, fmt.Errorf("this file's \"tags\" lists %d names, and a resource holds at most %d tags", len(entries), MaxTags)
	}
	out := make([]string, 0, len(entries))
	seen := map[string]string{}
	for i, entry := range entries {
		var name string
		if err := json.Unmarshal(entry, &name); err != nil {
			return nil, fmt.Errorf("this file's \"tags\" entry %d is not a string (%s) — a tag is named by its name", i+1, string(entry))
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("this file's \"tags\" entry %d is empty — a tag needs a name", i+1)
		}
		if len(name) > MaxNameBytes {
			return nil, fmt.Errorf("this file's tag %q is %d bytes, over the %d-byte limit on a tag name", name, len(name), MaxNameBytes)
		}
		fold := Fold(name)
		if first, dup := seen[fold]; dup {
			return nil, fmt.Errorf("this file's \"tags\" lists %q and %q, which are one tag — tag names are compared case-insensitively (as %q)", first, name, fold)
		}
		seen[fold] = name
		out = append(out, name)
	}
	return out, nil
}

// Fold is the server's tag-name equality, lower(trim()), in Go: the one
// comparison the parser, the plan and the record make.
//
// It can disagree with Postgres' lower() on a few non-ASCII letters (İ, ß); the
// server's handler folds the same way before its merge, so a name the two
// disagree on is at worst reported pending once and then matched by id.
func Fold(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
