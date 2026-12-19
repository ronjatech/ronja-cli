package commands

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const scriptRunID = "exec-1"

// scriptServer answers POST /api/v2/script/run with handle, records the decoded
// request body, and signs the CLI in to it.
func scriptServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *map[string]any {
	t.Helper()
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != scriptRunPath {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	signInTo(t, server.URL)
	return &got
}

// startRun sends what the route sends the moment a run starts: the 200 and the
// header naming the run.
func startRun(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Ronja-Exec-Run", scriptRunID)
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
}

func answerRun(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		startRun(w)
		_, _ = io.WriteString(w, body)
	}
}

func writeScript(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "probe.py")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}

const statusCommand = "ronja api /api/v2/exec-run/" + scriptRunID

func TestScriptSendsFileAsCode(t *testing.T) {
	got := scriptServer(t, answerRun(`{"status":"done","execRunID":"exec-1"}`))
	code := "import json\nprint(\"a \\\"quoted\\\" line\")\nresult = {'n': 1}\nresult\n"
	path := writeScript(t, code)

	exit, stderr, _ := runQuiet(t, "script", path, "--param", "month=2026-10", "--param", "q=a=b", "--pip", "tabulate==0.9.0")
	if exit != 0 {
		t.Fatalf("exit %d, stderr %q", exit, stderr)
	}
	if (*got)["code"] != code {
		t.Errorf("code = %q, want the file byte for byte", (*got)["code"])
	}
	inputs, _ := (*got)["inputs"].(map[string]any)
	if inputs["month"] != "2026-10" || inputs["q"] != "a=b" || len(inputs) != 2 {
		t.Errorf("inputs = %v", (*got)["inputs"])
	}
	pip, _ := (*got)["pipPackages"].([]any)
	if len(pip) != 1 || pip[0] != "tabulate==0.9.0" {
		t.Errorf("pipPackages = %v", (*got)["pipPackages"])
	}

	withStdin(t, "print('piped')\n")
	if exit, stderr, _ := runQuiet(t, "script", "-"); exit != 0 {
		t.Fatalf("stdin: exit %d, stderr %q", exit, stderr)
	}
	if (*got)["code"] != "print('piped')\n" {
		t.Errorf("stdin code = %q", (*got)["code"])
	}

	exit, stderr, _ = runQuiet(t, "script", path, "--param", "month")
	if exit != 1 || !strings.Contains(stderr, `--param takes key=value, got "month"`) {
		t.Errorf("a --param without = : exit %d, stderr %q", exit, stderr)
	}

	exit, stderr, _ = runQuiet(t, "script", path, "--param", "month=10", "--param", "month=11")
	if exit != 1 || !strings.Contains(stderr, "--param month was given more than once") {
		t.Errorf("a duplicate --param: exit %d, stderr %q", exit, stderr)
	}
}

func TestScriptRefusesNegativeTimeout(t *testing.T) {
	got := scriptServer(t, answerRun(`{"status":"done","execRunID":"exec-1"}`))
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"), "--timeout", "-5")
	if exit != 1 || !strings.Contains(stderr, "--timeout cannot be negative") {
		t.Errorf("exit %d, stderr %q", exit, stderr)
	}
	if *got != nil {
		t.Errorf("a request went out anyway: %v", *got)
	}
}

// The header is flushed and the body held until the CLI's stderr names the run,
// so the run is named while it is still running.
func TestScriptPrintsResultAndRunID(t *testing.T) {
	stderrFile, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	namedEarly := false
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		startRun(w)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			seen, _ := os.ReadFile(stderrFile.Name())
			if strings.Contains(string(seen), "Running "+scriptRunID) {
				namedEarly = true
				break
			}
		}
		_, _ = io.WriteString(w, `{"status":"done","execRunID":"exec-1","result":"100","log":"counting\n"}`)
	})

	saved := os.Stderr
	os.Stderr = stderrFile
	out, read := captureStdout(t)
	exit := run([]string{"script", writeScript(t, "100\n")})
	stdout := read(out)
	os.Stderr = saved
	stderrBytes, _ := os.ReadFile(stderrFile.Name())
	stderr := string(stderrBytes)

	if exit != 0 {
		t.Fatalf("exit %d, stderr %q", exit, stderr)
	}
	if !namedEarly {
		t.Errorf("stderr did not name the run before the body ended:\n%s", stderr)
	}
	if stdout != "100\n" {
		t.Errorf("stdout = %q, want the result alone", stdout)
	}
	if !strings.Contains(stderr, "Running exec-1 — if you stop waiting, it carries on: "+statusCommand+"\n") {
		t.Errorf("stderr does not name the run and its status command:\n%s", stderr)
	}
	if !strings.Contains(stderr, "counting\n") {
		t.Errorf("the script's log is not on stderr:\n%s", stderr)
	}
}

func TestScriptReadsPastKeepAliveSpaces(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		startRun(w)
		for range 3 {
			_, _ = io.WriteString(w, " ")
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, `{"status":"done","execRunID":"exec-1","result":"ok"}`)
	})
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 0 || stdout != "ok\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}
}

func TestScriptFailedScriptExitsNonZero(t *testing.T) {
	scriptServer(t, answerRun(`{"status":"error","execRunID":"exec-1","error":"ZeroDivisionError: division by zero","log":"before\n"}`))
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "1/0"))
	if exit != 1 {
		t.Errorf("exit %d, want 1", exit)
	}
	if !strings.Contains(stderr, "error: ZeroDivisionError: division by zero\n") || !strings.Contains(stderr, "before\n") {
		t.Errorf("stderr = %q", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing", stdout)
	}
}

func TestScriptUnknownStatusFails(t *testing.T) {
	scriptServer(t, answerRun(`{"status":"cancelled","execRunID":"exec-1"}`))
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 || !strings.Contains(stderr, `error: the script run ended with status "cancelled"`) {
		t.Errorf("exit %d, stderr %q", exit, stderr)
	}
}

func TestScriptRefusalPrintsBody(t *testing.T) {
	refusal := `{"status":403,"error":"you cannot use secret secret-1"}`
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, refusal)
	})
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 || stdout != refusal || stderr != "HTTP 403 POST /api/v2/script/run\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}
}

// A gateway's 5xx comes from in front of Ronja, which may have started the run
// behind it.
func TestScriptGateway5xxMayHaveStarted(t *testing.T) {
	page := "<html>504 Gateway Time-out</html>"
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = io.WriteString(w, page)
	})
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 || stdout != page {
		t.Errorf("exit %d, stdout %q", exit, stdout)
	}
	for _, want := range []string{
		"HTTP 504 POST /api/v2/script/run\n",
		"error: stopped before Ronja named the run (HTTP 504): it may have started. Before running it again, have an Admin look for it in the audit log",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestScript5xxNamingTheRunSaysItStarted(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Ronja-Exec-Run", scriptRunID)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"status":500,"error":"Internal server error"}`)
	})
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"))
	want := "error: Ronja answered HTTP 500 for run exec-1, which started: read its status before running it again: " + statusCommand
	if exit != 1 || !strings.Contains(stderr, want) {
		t.Errorf("exit %d, stderr lacks %q:\n%s", exit, want, stderr)
	}
}

// holdUntilGone keeps the request open until the client leaves, bounded so a
// broken client cannot hang the test.
func holdUntilGone(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func TestScriptStoppedByCallerNamesRun(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		startRun(w)
		holdUntilGone(r)
	})
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"), "--timeout", "300ms")
	if exit != 1 {
		t.Errorf("exit %d, want 1", exit)
	}
	if strings.Contains(stderr, "stopped waiting after 0s") {
		t.Errorf("a 300ms wait reads as none:\n%s", stderr)
	}
	for _, want := range []string{
		"error: stopped waiting after ",
		"run exec-1 carries on in Ronja; its files and table writes land, its answer is lost.",
		"Status: " + statusCommand + ".",
		"Don't run it again: its table writes would run twice.",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestScriptAnswerEndedEarlyNamesRun(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		startRun(w)
		_, _ = io.WriteString(w, "   ")
	})
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 {
		t.Errorf("exit %d, want 1", exit)
	}
	for _, want := range []string{
		"run exec-1 may still finish or be failed as interrupted.",
		"Read its status before anything else: " + statusCommand,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestScriptCutBeforeRunNamed(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		holdUntilGone(r)
	})
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"), "--timeout", "300ms")
	if exit != 1 {
		t.Errorf("exit %d, want 1", exit)
	}
	for _, want := range []string{
		"error: stopped before Ronja named the run (",
		"it may have started. Before running it again, have an Admin look for it in the audit log once it finishes: ronja api '/api/v2/audit?targetType=script'",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "exec-") {
		t.Errorf("a run id was invented:\n%s", stderr)
	}
}

func TestScriptNeverSentSaysNothingRan(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	signInTo(t, closed.URL)
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 || !strings.Contains(stderr, "error: the script never reached Ronja (") ||
		!strings.Contains(stderr, "): nothing ran, so it is safe to run again") || strings.Contains(stderr, "may have started") {
		t.Errorf("refused connection: exit %d, stderr %q", exit, stderr)
	}

	// A TLS handshake nobody answers holds the request unwritten until the
	// --timeout runs out.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	signInTo(t, "https://"+ln.Addr().String())
	exit, stderr, _ = runQuiet(t, "script", writeScript(t, "x"), "--timeout", "300ms")
	if exit != 1 || !strings.Contains(stderr, "error: --timeout 300ms ran out before the script reached Ronja: nothing ran, so raise --timeout and run it again") ||
		strings.Contains(stderr, "may have started") {
		t.Errorf("timeout before the write: exit %d, stderr %q", exit, stderr)
	}
}

func TestScriptNonJSONWithoutRunIDIsNotRonjas(t *testing.T) {
	scriptServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>Sign in to the guest network</html>")
	})
	exit, stderr, _ := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 1 || !strings.Contains(stderr, "error: not an answer Ronja sends (HTTP 200 with no run id, not JSON: ") ||
		!strings.Contains(stderr, "). It may have reached Ronja: before running it again, have an Admin look for it in the audit log: ronja api '/api/v2/audit?targetType=script'") ||
		strings.Contains(stderr, "named the run") {
		t.Errorf("exit %d, stderr %q", exit, stderr)
	}
}

func TestScriptJSONPrintsEnvelope(t *testing.T) {
	envelope := `{"status":"error","execRunID":"exec-1","result":"","error":"boom","futureField":1}`
	scriptServer(t, answerRun("  "+envelope))
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "x"), "--json")
	if stdout != envelope {
		t.Errorf("stdout = %q, want the envelope verbatim", stdout)
	}
	if exit != 1 || !strings.Contains(stderr, "error: boom") {
		t.Errorf("a failed script under --json: exit %d, stderr %q", exit, stderr)
	}
}

func TestScriptListsFilesAndTables(t *testing.T) {
	scriptServer(t, answerRun(`{"status":"done","execRunID":"exec-1","result":"done",
		"warnings":["the result was cut at 8 KB"],
		"files":[{"fileID":"file-1","name":"rows.csv","format":"csv","downloadPath":"/api/v2/file/file-1/download"},
		         {"fileID":"file-2","name":"q3 report.xlsx","format":"xlsx","downloadPath":"/api/v2/file/file-2/download"}],
		"unsavedFiles":[{"name":"huge.parquet","format":"parquet"}],
		"tables":[{"tableID":"table-9","tableName":"orders"}]}`))
	exit, stderr, stdout := runQuiet(t, "script", writeScript(t, "x"))
	if exit != 0 || stdout != "done\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}
	for _, want := range []string{
		"warning: the result was cut at 8 KB\n",
		"Saved rows.csv — ronja api /api/v2/file/file-1/download -o rows.csv\n",
		"Saved q3 report.xlsx — ronja api /api/v2/file/file-2/download -o 'q3 report.xlsx'\n",
		"Not saved: huge.parquet (parquet)\n",
		"Wrote table orders (table-9)\n",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestRootHelpNamesScript(t *testing.T) {
	long := newRootCmd().Long
	for _, want := range []string{
		"three\ncommands that carry the credential",
		"ronja script         run a Python script once inside Ronja, as you, with",
	} {
		if !strings.Contains(long, want) {
			t.Errorf("ronja --help lacks %q:\n%s", want, long)
		}
	}
}
