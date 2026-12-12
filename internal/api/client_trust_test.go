package api

import (
	"strings"
	"testing"
)

// The way through a person-only refusal is the field an agent acts on, so it
// rides the error every command prints, not just the raw body.
func TestAPersonOnlyRefusalCarriesTheTrustHint(t *testing.T) {
	err := errorFrom(403, []byte(`{"error":"this action can only be taken by a person","code":"human_required","trust":"run: ronja trust --for 1h"}`))
	if !strings.Contains(err.Error(), "run: ronja trust --for 1h") {
		t.Errorf("error %q does not carry the trust hint", err.Error())
	}
	plain := errorFrom(403, []byte(`{"error":"this action can only be taken by a person","code":"human_required"}`))
	if strings.Contains(plain.Error(), "ronja trust") {
		t.Errorf("error %q offers ronja trust without the server saying so", plain.Error())
	}
}
