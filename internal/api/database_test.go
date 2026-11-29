package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func databaseServer(t *testing.T, status int, body string) (*Client, *http.Request, *[]byte) {
	t.Helper()
	var seen http.Request
	var payload []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = *r
		payload, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "token"), &seen, &payload
}

// A request names exactly the database it runs on: no ?environment= rides
// along, so nothing about it depends on a server-side redirect.
func TestDatabaseSQLSendsNoEnvironment(t *testing.T) {
	client, seen, _ := databaseServer(t, 200, `{"databaseID":"mdb-abc","result":"id\n1\n","rowCount":1}`)
	out, err := client.DatabaseSQL(context.Background(), "mdb-abc",
		DatabaseSQLInput{SQL: "SELECT 1"}, time.Minute)
	if err != nil {
		t.Fatalf("DatabaseSQL: %v", err)
	}
	if seen.URL.Path != "/api/v2/database/mdb-abc/sql" {
		t.Errorf("path = %s", seen.URL.Path)
	}
	if seen.URL.RawQuery != "" {
		t.Errorf("query string = %q, want none", seen.URL.RawQuery)
	}
	if out.DatabaseID != "mdb-abc" || out.RowCount != 1 {
		t.Errorf("decoded %+v", out)
	}
}

func TestApplyMigrationsSendsTheSetVerbatim(t *testing.T) {
	client, seen, payload := databaseServer(t, 200, `{
		"databaseID": "mdb-abc",
		"dryRun": false,
		"results": [{"name": "0001_leads", "outcome": "applied", "seq": 1}]
	}`)
	out, err := client.ApplyMigrations(context.Background(), "mdb-abc", MigrationSetInput{
		Migrations: []Migration{{Name: "0001_leads", SQL: "CREATE TABLE leads (id int);\n"}},
	}, time.Minute)
	if err != nil {
		t.Fatalf("ApplyMigrations: %v", err)
	}
	if seen.URL.Path != "/api/v2/database/mdb-abc/migrations" {
		t.Errorf("path = %s", seen.URL.Path)
	}
	if seen.URL.RawQuery != "" {
		t.Errorf("query string = %q, want none", seen.URL.RawQuery)
	}
	if len(out.Results) != 1 || out.Results[0].Outcome != MigrationApplied {
		t.Errorf("decoded %+v", out)
	}

	var body map[string]any
	if err := json.Unmarshal(*payload, &body); err != nil {
		t.Fatal(err)
	}

	// The SQL must arrive verbatim — the ledger hash covers these bytes.
	sent := body["migrations"].([]any)[0].(map[string]any)["sql"]
	if sent != "CREATE TABLE leads (id int);\n" {
		t.Errorf("sql = %q, want the bytes unchanged", sent)
	}
}

// An older server must see the body it always saw: secretID rides along only
// when a login was named.
func TestDatabaseSQLSendsSecretIDOnlyWhenNamed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret string
		want   any
	}{
		{"named", "sec-1", "sec-1"},
		{"unnamed", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _, payload := databaseServer(t, 200, `{"databaseID":"mdb-abc","secretID":"sec-1"}`)
			out, err := client.DatabaseSQL(context.Background(), "mdb-abc",
				DatabaseSQLInput{SQL: "SELECT 1", SecretID: tc.secret}, time.Minute)
			if err != nil {
				t.Fatalf("DatabaseSQL: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(*payload, &body); err != nil {
				t.Fatalf("body %s: %v", *payload, err)
			}
			got, present := body["secretID"]
			if tc.want == nil && present {
				t.Errorf("body carries secretID %v with none named: %s", got, *payload)
			}
			if tc.want != nil && got != tc.want {
				t.Errorf("body secretID = %v, want %v: %s", got, tc.want, *payload)
			}
			if out.SecretID != "sec-1" {
				t.Errorf("decoded secretID = %q, want the login the server named", out.SecretID)
			}
		})
	}
}
