package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/spf13/cobra"
)

// Earns a verb as ronja query does: cli/README.md → "Transport is not a wrapper".
func newScriptCmd() *cobra.Command {
	var (
		params  []string
		pip     []string
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "script <file.py|->",
		Short: "Run a Python script once inside Ronja, as you, with stored secrets",
		Long: `Run a Python script once inside Ronja, as you, with stored secrets — the key
stays stored in Ronja, never in your shell or the script's file. The script
comes from a file, or from standard input with -:

  ronja script probe.py
  ronja script probe.py --param month=2026-10 --pip tabulate==0.9.0
  cat probe.py | ronja script -

A secret is named in the code with {{ secret('<secret id>', '<field>') }}; tables
with {{ ref('<table id>') }}. Write a secret's marker as a bare expression, never
inside a string or f-string, on a line of its own:

  key = {{ secret('<secret id>', '<field>') }}
  headers = {'Authorization': 'Bearer ' + key}

--param values are strings, read in the script with tools.getVariable(name).

The run's id is printed on stderr the moment it starts, with the command that
reads its status. stdout carries only the script's answer (its last line, a
bare variable name); what it printed, warnings, the files it saved (each with
the command that downloads it) and the tables it wrote go to stderr. --json
prints the whole response instead of the answer.

A script that fails exits 1 with its error. The wait has no limit of its own:
Ronja stops a run at one hour, and --timeout bounds the wait. A wait cut short
never re-sends the script — its table writes would run twice — and says what
is known about the run instead.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if timeout < 0 {
				return fmt.Errorf("--timeout cannot be negative (got %s) — pass 0 to wait for as long as the run takes", timeout)
			}
			code, err := scriptCode(args[0])
			if err != nil {
				return err
			}
			inputs, err := parseScriptParams(params)
			if err != nil {
				return err
			}
			body, err := json.Marshal(struct {
				Code        string            `json:"code"`
				PipPackages []string          `json:"pipPackages,omitempty"`
				Inputs      map[string]string `json:"inputs,omitempty"`
			}{code, pip, inputs})
			if err != nil {
				return fmt.Errorf("encode the request: %w", err)
			}
			resolved, err := resolveInstance()
			if err != nil {
				return err
			}
			return runScript(cmd.Context(), api.New(resolved.URL, resolved.Token), body, timeout)
		},
	}
	cmd.Flags().StringArrayVar(&params, "param", nil,
		"a value the script reads with tools.getVariable, as key=value (repeatable)")
	cmd.Flags().StringArrayVar(&pip, "pip", nil,
		"a pinned PyPI package to install first, as pkg==version (repeatable)")
	durationFlag(cmd, &timeout, "timeout", 0,
		"how long to wait for the run (0 waits as long as it takes; Ronja stops a run at one hour)")
	return cmd
}

const scriptRunPath = "/api/v2/script/run"

func scriptCode(arg string) (string, error) {
	if arg == "-" {
		body, err := readStdin("ronja script -")
		return string(body), err
	}
	body, err := os.ReadFile(arg)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", arg, err)
	}
	return string(body), nil
}

// parseScriptParams splits on the first = only, so a value may hold one.
func parseScriptParams(specs []string) (map[string]string, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(specs))
	for _, spec := range specs {
		name, value, ok := strings.Cut(spec, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("--param takes key=value, got %q", spec)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("--param %s was given more than once", name)
		}
		out[name] = value
	}
	return out, nil
}

// scriptRunResult holds only what the command prints; --json passes the body
// verbatim but for the leading spaces.
type scriptRunResult struct {
	Status    string   `json:"status"`
	ExecRunID string   `json:"execRunID"`
	Result    string   `json:"result"`
	Log       string   `json:"log"`
	Error     string   `json:"error"`
	Warnings  []string `json:"warnings"`
	Files     []struct {
		FileID       string `json:"fileID"`
		Name         string `json:"name"`
		DownloadPath string `json:"downloadPath"`
	} `json:"files"`
	UnsavedFiles []struct {
		Name   string `json:"name"`
		Format string `json:"format"`
	} `json:"unsavedFiles"`
	Tables []struct {
		TableID   string `json:"tableID"`
		TableName string `json:"tableName"`
	} `json:"tables"`
}

// runScript sends the script once and never again: a run that started may
// have written tables, so every way the wait can end short says what is known
// about the run instead of retrying.
func runScript(ctx context.Context, client *api.Client, body []byte, timeout time.Duration) error {
	started := time.Now()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	// A run starts only once Ronja holds the whole body, so a request never
	// fully written ran nothing.
	var written atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		// On HTTP/2 this fires after the last flush, so a cut between the two
		// reads as "nothing ran" for a body Ronja received: a window accepted
		// as negligible.
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				written.Store(true)
			}
		},
	})
	resp, err := client.DoRaw(ctx, http.MethodPost, scriptRunPath, nil, api.BytesBody(body), 0)
	switch {
	case err == nil:
	case written.Load():
		return scriptCutBeforeNamed(err)
	case timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("--timeout %s ran out before the script reached Ronja: nothing ran, so raise --timeout and run it again", timeout)
	default:
		return fmt.Errorf("the script never reached Ronja (%v): nothing ran, so it is safe to run again", err)
	}
	defer resp.Body.Close()
	runID := resp.Header.Get("Ronja-Exec-Run")
	switch {
	case resp.Status >= 500:
		// A load balancer's 5xx can stand in front of a run that started.
		_ = apiOutput{}.emitStreaming(resp, http.MethodPost, scriptRunPath)
		if runID == "" {
			return scriptCutBeforeNamed(fmt.Errorf("HTTP %d", resp.Status))
		}
		return fmt.Errorf("Ronja answered HTTP %d for run %s, which started: read its status before running it again: %s",
			resp.Status, runID, scriptStatusCommand(runID))
	case resp.Status >= 400:
		return apiOutput{}.emitStreaming(resp, http.MethodPost, scriptRunPath)
	}

	if runID != "" {
		fmt.Fprintf(os.Stderr, "Running %s — if you stop waiting, it carries on: %s\n", runID, scriptStatusCommand(runID))
	}
	raw, readErr := io.ReadAll(resp.Body)
	var res scriptRunResult
	if readErr == nil {
		if err := json.Unmarshal(raw, &res); err != nil {
			if runID == "" {
				return fmt.Errorf("not an answer Ronja sends (HTTP %d with no run id, not JSON: %v). It may have reached Ronja: before running it again, have an Admin look for it in the audit log: %s",
					resp.Status, err, scriptAuditCommand)
			}
			readErr = err
		}
	}
	if readErr != nil {
		switch {
		case runID == "":
			return scriptCutBeforeNamed(readErr)
		case ctx.Err() != nil:
			return fmt.Errorf("stopped waiting after %s: run %s carries on in Ronja; its files and table writes land, its answer is lost. Status: %s. Don't run it again: its table writes would run twice.",
				time.Since(started).Round(100*time.Millisecond), runID, scriptStatusCommand(runID))
		default:
			return fmt.Errorf("the answer was cut short (a server restart or a dropped connection): run %s may still finish or be failed as interrupted. Read its status before anything else: %s",
				runID, scriptStatusCommand(runID))
		}
	}

	printScriptReport(os.Stderr, res)
	if flagJSON {
		// The keep-alive spaces are dropped, so stdout is one JSON document.
		if _, err := os.Stdout.Write(bytes.TrimLeft(raw, " ")); err != nil {
			return fmt.Errorf("write response: %w", err)
		}
	} else if res.Result != "" {
		fmt.Print(res.Result)
		if !strings.HasSuffix(res.Result, "\n") {
			fmt.Println()
		}
	}
	if res.Status != "done" {
		if msg := strings.TrimSpace(res.Error); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("the script run ended with status %q", res.Status)
	}
	return nil
}

func scriptStatusCommand(runID string) string {
	return "ronja api /api/v2/exec-run/" + runID
}

const scriptAuditCommand = "ronja api '/api/v2/audit?targetType=script'"

func scriptCutBeforeNamed(cause error) error {
	return fmt.Errorf("stopped before Ronja named the run (%v): it may have started. Before running it again, have an Admin look for it in the audit log once it finishes: %s", cause, scriptAuditCommand)
}

func printScriptReport(w io.Writer, res scriptRunResult) {
	if res.Log != "" {
		fmt.Fprint(w, res.Log)
		if !strings.HasSuffix(res.Log, "\n") {
			fmt.Fprintln(w)
		}
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
	for _, f := range res.Files {
		name := f.Name
		if name == "" {
			name = f.FileID
		}
		fmt.Fprintf(w, "Saved %s — ronja api %s -o %s\n", name, f.DownloadPath, shellWord(name))
	}
	for _, f := range res.UnsavedFiles {
		fmt.Fprintf(w, "Not saved: %s (%s)\n", f.Name, f.Format)
	}
	for _, t := range res.Tables {
		fmt.Fprintf(w, "Wrote table %s (%s)\n", t.TableName, t.TableID)
	}
}
