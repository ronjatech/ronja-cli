package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTagNamesFromTheServerPrintEscaped: a tag name is anybody's text, so the
// human report escapes its control bytes rather than letting them drive the
// terminal.
func TestTagNamesFromTheServerPrintEscaped(t *testing.T) {
	const evil = "Fin\x1b[2Kance"
	print := map[string]func(out *os.File){
		"status": func(out *os.File) {
			printTagStatus(out, "", &tagStatus{State: tagStateDrifted, Drifted: []string{evil}, Add: []string{evil},
				Renamed: []string{"Sales → " + evil}}, "workflow")
		},
		"push": func(out *os.File) {
			printTagResult(out, &tagResult{Outcome: tagOutcomeApplied, Added: []string{evil}, Removed: []string{evil},
				AlreadyGone: []string{evil}, Renamed: []string{"Sales → " + evil}, noun: "workflow"})
		},
		"notes": func(out *os.File) {
			notes := tagNotes(&tagResult{Outcome: tagOutcomeApplied, Added: []string{evil}, Renamed: []string{"Sales → " + evil}})
			out.WriteString(strings.Join(notes, "\n"))
		},
	}
	for name, print := range print {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out")
			out, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			print(out)
			out.Close()
			body, _ := os.ReadFile(path)
			if strings.Contains(string(body), "\x1b") || !strings.Contains(string(body), `Fin\x1b[2Kance`) {
				t.Fatalf("a tag name printed raw:\n%q", body)
			}
		})
	}
}
