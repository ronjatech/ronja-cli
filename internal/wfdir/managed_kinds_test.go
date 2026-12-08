package wfdir

import (
	"strings"
	"testing"
)

// managedSampleAddresses reaches every arm ManagedKindAt has: the single-row
// address, a table, a metric and an automation file.
var managedSampleAddresses = []string{"", "orders.sql", "metrics/revenue.json", "nightly.json"}

// TestManagedHelpersHaveAnArmForEveryKind: the managed-kind helpers panic on a
// folder kind with no arm, so a kind added to the registry without them fails
// here rather than on someone's first deploy.
func TestManagedHelpersHaveAnArmForEveryKind(t *testing.T) {
	for _, kind := range AllKinds() {
		t.Run(kind.Name, func(t *testing.T) {
			lock := &Lock{}
			held := 0
			for _, address := range managedSampleAddresses {
				managed := ManagedKindAt(kind, address)
				if managed == "" {
					continue
				}
				held++
				if len(AnchorKeys(managed)) == 0 {
					t.Errorf("AnchorKeys(%q) is empty", managed)
				}
				if err := lock.SetManaged("main", kind, address, "row-1", nil); err != nil {
					t.Errorf("SetManaged(%q): %v", address, err)
				}
				_ = lock.Anchor("main", kind, address)
			}
			if held == 0 {
				t.Errorf("a %s folder holds no address of %q", kind.Name, managedSampleAddresses)
			}
			if got := lock.ManagedAddresses("main", kind); len(got) != held {
				t.Errorf("ManagedAddresses = %+v, want %d rows", got, held)
			}
			for _, address := range managedSampleAddresses {
				lock.DropManaged("main", kind, address)
			}
			if got := lock.ManagedAddresses("main", kind); len(got) != 0 {
				t.Errorf("after DropManaged, ManagedAddresses = %+v", got)
			}
		})
	}
}

func TestManagedHelpersRefuseAnUnknownKind(t *testing.T) {
	unknown := Kind{Name: "not-a-kind", Label: "not-a-kind"}
	lock := &Lock{Stacks: map[string]LockStack{"main": {}}}
	for name, call := range map[string]func(){
		"ManagedKindAt":    func() { ManagedKindAt(unknown, "") },
		"ManagedAddresses": func() { lock.ManagedAddresses("main", unknown) },
		"Anchor":           func() { lock.Anchor("main", unknown, "") },
		"DropManaged":      func() { lock.DropManaged("main", unknown, "x.json") },
		"AnchorKeys":       func() { AnchorKeys("not-a-kind") },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("%s accepted folder kind %q", name, unknown.Name)
				}
				if msg, _ := r.(string); !strings.Contains(msg, `"not-a-kind"`) {
					t.Errorf("%s panicked with %v, which does not name the kind", name, r)
				}
			}()
			call()
		})
	}
}
