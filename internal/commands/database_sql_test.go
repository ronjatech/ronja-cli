package commands

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sqlLoginServer answers POST :id/sql naming answeredSecret as the login that
// ran ("" leaves the key out, as a server predating secretID does), and keeps
// every body it was sent.
func sqlLoginServer(t *testing.T, answeredSecret string) *[]map[string]any {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/database/mdb-abc/sql" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
		}
		bodies = append(bodies, body)
		resp := map[string]any{"databaseID": "mdb-abc", "result": "id\n1\n", "rowCount": 1}
		if answeredSecret != "" {
			resp["secretID"] = answeredSecret
		}
		writeJSON(w, resp)
	}))
	t.Cleanup(srv.Close)
	signInTo(t, srv.URL)
	return &bodies
}

func TestDatabaseSQLSendsTheNamedSecretTrimmed(t *testing.T) {
	bodies := sqlLoginServer(t, "sec-app")
	stdout, err := runCLI(t, t.TempDir(), "db", "sql", "--secret", "  sec-app ", "mdb-abc", "SELECT 1")
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if len(*bodies) != 1 || (*bodies)[0]["secretID"] != "sec-app" {
		t.Errorf("bodies = %v, want one with secretID \"sec-app\"", *bodies)
	}
	if stdout != "id\n1\n" {
		t.Errorf("stdout = %q, want the CSV", stdout)
	}
}

func TestDatabaseSQLWithoutSecretSendsNoSecretID(t *testing.T) {
	bodies := sqlLoginServer(t, "sec-write")
	if _, err := runCLI(t, t.TempDir(), "db", "sql", "mdb-abc", "SELECT 1"); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("sent %d bodies, want 1", len(*bodies))
	}
	if got, present := (*bodies)[0]["secretID"]; present {
		t.Errorf("body carries secretID %v with no --secret", got)
	}
}

// An older server ignores secretID and runs the statement as its write login,
// so a --secret call must not exit zero on a statement another login ran.
func TestDatabaseSQLFailsWhenAnotherLoginRan(t *testing.T) {
	for _, tc := range []struct{ name, answered, want string }{
		{"no secretID in the response", "",
			"the statement ran, as the database's write login, not as --secret sec-app: the server predates --secret; it already took effect, so check its effect before running it again"},
		{"a different secretID", "sec-write",
			"the statement ran, as sec-write, not as --secret sec-app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlLoginServer(t, tc.answered)
			out := filepath.Join(t.TempDir(), "rows.csv")
			stdout, err := runCLI(t, t.TempDir(), "db", "sql", "--secret", "sec-app", "--out", out, "mdb-abc", "SELECT 1")
			if err == nil {
				t.Fatal("exited zero; it must fail")
			}
			if err.Error() != tc.want {
				t.Errorf("error = %q, want %q", err.Error(), tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Errorf("--out was written (%v); a result from another login must not land there", statErr)
			}
		})
	}
}

func TestDatabaseSQLJSONEnvelopeNamesTheLogin(t *testing.T) {
	sqlLoginServer(t, "sec-write")
	stdout, err := runCLI(t, t.TempDir(), "--json", "db", "sql", "mdb-abc", "SELECT 1")
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("stdout %q: %v", stdout, err)
	}
	if envelope["secretID"] != "sec-write" {
		t.Errorf("envelope secretID = %v, want the login that ran: %s", envelope["secretID"], stdout)
	}
}

// `--secret "$UNSET"` must refuse before the call, never run as the write login.
func TestDatabaseSQLRefusesAnEmptySecret(t *testing.T) {
	bodies := sqlLoginServer(t, "sec-write")
	_, err := runCLI(t, t.TempDir(), "db", "sql", "--secret", "  ", "mdb-abc", "SELECT 1")
	if err == nil || !strings.Contains(err.Error(), "--secret is empty") {
		t.Fatalf("err = %v, want the empty --secret refused", err)
	}
	if len(*bodies) != 0 {
		t.Errorf("sent %d bodies; an empty --secret must not reach the server", len(*bodies))
	}
}
