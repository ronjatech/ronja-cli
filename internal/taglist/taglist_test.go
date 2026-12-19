package taglist

import (
	"strings"
	"testing"
)

// TestParseTagsRefusals: every shape the server would refuse, refused where it
// was written and naming the offending entry.
func TestParseTagsRefusals(t *testing.T) {
	long := strings.Repeat("a", 65)
	// 33 two-byte runes: 33 characters, under 64, but 66 BYTES — the server's
	// cap is len().
	multibyte := strings.Repeat("ö", 33)
	many := make([]string, 21)
	for i := range many {
		many[i] = `"t` + strings.Repeat("x", i) + `"`
	}
	for name, tc := range map[string]struct {
		tags string
		want string
	}{
		"not a list":       {`"Finance"`, "list"},
		"null":             {`null`, "list"},
		"a number":         {`["Finance", 3]`, "3"},
		"an object":        {`[{"name":"x"}]`, "not a string"},
		"blank":            {`["Finance", "  "]`, "empty"},
		"over 64 bytes":    {`["` + long + `"]`, "64"},
		"multibyte bytes":  {`["` + multibyte + `"]`, "64"},
		"more than 20":     {`[` + strings.Join(many, ",") + `]`, "20"},
		"duplicate folded": {`["Finance", " finance"]`, "finance"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.tags))
			if err == nil {
				t.Fatalf("tags %s must be refused", tc.tags)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("refusal %q does not mention %q", err, tc.want)
			}
		})
	}
	// Exactly 64 bytes and exactly 20 entries are fine: the caps are inclusive.
	edge := make([]string, 20)
	for i := range edge {
		edge[i] = `"t` + strings.Repeat("x", i) + `"`
	}
	edge[0] = `"` + strings.Repeat("a", 64) + `"`
	if _, err := Parse([]byte(`[` + strings.Join(edge, ",") + `]`)); err != nil {
		t.Errorf("64 bytes and 20 entries must parse: %v", err)
	}
}
