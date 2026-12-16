package api

// The WRITE half of the workflow surface: validation, file sync, and the four
// lifecycle verbs a dev loop needs (checkout, commit, publish, discard).
//
// Split from workflow.go — which mirrors the rows the CLI READS — because these
// are the calls that change something, and every one of them is a place where a
// wrong json tag is silently destructive rather than merely blank. Same
// hand-mirror rule as everywhere else in this package: every tag below is
// copied from the server struct named in its comment, and the fixture tests are
// what hold them in step.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SeverityError is mirrored from rworkflow's SeverityError. The CLI branches on
// it by exact string — an error finding is what makes `wf push` refuse — so it
// is a wire contract.
//
// The server's finding CODES (invalid_path, unresolved_ref, …) are deliberately
// not mirrored WHOLESALE. The CLI prints Message and Path, so an unknown code is
// displayed as faithfully as a known one, and a mirrored list would only be one
// more thing to keep in step with
// backend/resource/rworkflow/validate_files.go.
//
// ONE is mirrored, and only because a decision hangs on it — see
// FindingSecretDropped.
const SeverityError = "error"

// SeverityInfo is mirrored for the same reason: the summary a person reads
// counts it as a NOTE rather than a warning. Every other tier — `warning`, an
// empty one, one this build has never heard of — is counted as a warning, so a
// new tier is reported as something to read, never hidden behind "Clean".
const SeverityInfo = "info"

// FindingSecretDropped is the code the server reports for a binding its save
// will FILTER OUT rather than refuse: a `{{ secret }}` marker naming a secret
// the author cannot reach. The workflow saves, the binding is silently dropped,
// and every run that touches the marker fails.
//
// Mirrored because `wf push`'s EXIT CODE turns on it, which nothing else here
// does — see droppedBindings. Branching on the code and not the prose is the
// whole point: the codes are a declared wire contract ("may be added to but
// never renamed"), and a CLI matching on the sentence would start passing green
// the day somebody reworded it.
const FindingSecretDropped = "secret_dropped"

// ValidateFile is one candidate file, mirroring rworkflow.ValidateFile. A
// `.jar` goes as Binary with an empty Content: its bytes are never posted.
type ValidateFile struct {
	Path    string              `json:"path"`
	Content string              `json:"content"`
	Binary  *WorkflowFileBinary `json:"binary,omitempty"`
}

// ValidateInput mirrors rworkflow.ValidateFilesInput — a whole candidate
// workflow. The endpoint persists nothing and needs nothing to exist, which is
// what makes "iterate an existing script to green before the first push"
// possible; a WorkflowID only says which live workflow the files are for.
//
// Parameters and PipPackages go up as the push's PUT sends them: nil is left
// out, which the server reads as the live workflow's list, and an empty list
// goes up as [], which says none (MarshalJSON). Validate judges a retired
// runtime's package or parameter change on that difference.
//
// RuntimeVersion is omitempty for a third reason: the server reads an absent
// value as 1, so a v1 candidate's request bytes stay exactly what they were
// before durable workflows existed.
type ValidateInput struct {
	FeatureID string `json:"featureID"`
	// WorkflowID names the workflow the files are for, so each folder target
	// resolves through the addresses its publish stored and FolderRoles is
	// what publishing them gives beside it. Empty for a create.
	WorkflowID  string              `json:"workflowID,omitempty"`
	Entrypoint  string              `json:"entrypoint"`
	Parameters  []WorkflowParameter `json:"parameters,omitempty"`
	Files       []ValidateFile      `json:"files"`
	PipPackages []string            `json:"pipPackages,omitempty"`
	// RuntimeVersion is the runtime the candidate is checked against.
	//
	// ⚠️ 0 is NOT the create default here: this endpoint reads it as "run no
	// runtime-scoped rules". So a rehearsal of a CREATE has to NAME the runtime
	// the create will be made on, or it rehearses a different save (see
	// createRuntimeFor in internal/commands).
	RuntimeVersion int `json:"runtimeVersion,omitempty"`
	// Language is sent only for a js candidate, so a python request's bytes stay
	// what every instance has always read.
	Language string `json:"language,omitempty"`
}

// MarshalJSON sends a non-nil empty Parameters or PipPackages as [] rather than
// dropping it with the nil one.
func (in ValidateInput) MarshalJSON() ([]byte, error) {
	type wire ValidateInput
	out := struct {
		wire
		Parameters  *[]WorkflowParameter `json:"parameters,omitempty"`
		PipPackages *[]string            `json:"pipPackages,omitempty"`
	}{wire: wire(in)}
	if in.Parameters != nil {
		out.Parameters = &in.Parameters
	}
	if in.PipPackages != nil {
		out.PipPackages = &in.PipPackages
	}
	return json.Marshal(out)
}

// ValidateFinding mirrors rworkflow.ValidateFinding: one problem, attributed to
// the source that caused it.
//
// Path is a file path, or a synthetic source ("parameters[0].optionsQuery",
// "pipPackages", "inputTableIDs") when the problem does not belong to a file —
// so a client grouping by Path gets a sensible bucket either way.
type ValidateFinding struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Path     string `json:"path"`
	// Marker is the canonical marker form for the offending binding, when the
	// finding is about one. A hint for locating the problem, not necessarily
	// the literal text in the file.
	Marker string `json:"marker,omitempty"`
}

// IsError reports whether a finding would block a save.
func (f ValidateFinding) IsError() bool { return f.Severity == SeverityError }

// ValidateBindings mirrors rworkflow.ValidateBindings — what the candidate
// WOULD bind to if saved as-is. Every slice is always present on the wire (no
// omitempty server-side), so unlike Workflow's binding columns these need no
// normalization.
type ValidateBindings struct {
	InputTableIDs  []string `json:"inputTableIDs"`
	OutputTableIDs []string `json:"outputTableIDs"`
	SecretIDs      []string `json:"secretIDs"`
	QuerySecretIDs []string `json:"querySecretIDs"`
	AgentIDs       []string `json:"agentIDs"`
	CodexIDs       []string `json:"codexIDs"`
	// WorkflowIDs is every saved workflow the posted code would RUN
	// (`{{ workflow() }}`), resolved with the caller's bind-time reach
	// (rworkflow.ValidateBindings.WorkflowIDs). With AgentIDs it is the run
	// edges the write gate checks: the server's own resolution, so
	// the CLI keeps no scanner of its own for what a workflow runs.
	WorkflowIDs []string `json:"workflowIDs"`
}

// ValidateResult mirrors rworkflow.ValidateResult.
type ValidateResult struct {
	Findings []ValidateFinding `json:"findings"`
	Resolved ValidateBindings  `json:"resolved"`
	// WriteTargets is every write position in the POSTED files, located and
	// resolved (rworkflow.ValidateWriteTarget,
	// backend/resource/rworkflow/validate_write_targets.go). The server
	// always sends the key — `[]` for a candidate that writes nothing — so a
	// NIL slice here is an instance too old to report write targets at all,
	// which the write gate must not read as "writes nothing".
	WriteTargets []ValidateWriteTarget `json:"writeTargets"`
	// FolderRoles is each Folder role publishing the posted files gives that
	// the workflow ValidateInput.WorkflowID names does not already hold
	// (rworkflow.ValidateFolderRole). The server always sends the key, so a
	// NIL slice is an instance too old to say, never "gives none".
	FolderRoles []ValidateFolderRole `json:"folderRoles"`
}

// ValidateFolderRole mirrors rworkflow.ValidateFolderRole: one Folder role a
// publish gives, on the Folder its grant lands on.
type ValidateFolderRole struct {
	// Folder is that Folder as the reader names it: by its name in the
	// feature, else its address, else its id; a literal naming no Folder as
	// written.
	Folder string `json:"folder"`
	// FolderID is empty for a literal that names no Folder.
	FolderID string `json:"folderID,omitempty"`
	// Feature is set where Folder is a name read in it.
	Feature string `json:"feature,omitempty"`
	// Role is "read" or "add".
	Role string `json:"role"`
	// Literal is the code's literal where it names the Folder otherwise.
	Literal string `json:"literal,omitempty"`
}

// The write positions and target kinds of a ValidateWriteTarget, spelled as
// the server spells them (validate_write_targets.go:18-46): values may be
// added server-side, never renamed.
const (
	WritePositionMarker        = "write_marker"
	WritePositionOutputLiteral = "output_literal"
	WritePositionCodexMarker   = "codex_marker"
	WritePositionFileMarker    = "file_marker"
	WritePositionFolderLiteral = "folder_literal"

	WriteTargetTable  = "table"
	WriteTargetCodex  = "codex"
	WriteTargetFolder = "folder"
)

// ValidateWriteTarget is one place the posted code WRITES: a table (a
// `{{ write() }}` marker or a tools.replaceTable-style output literal), a codex
// it binds (a run may upsert and delete in it), or a folder write scope.
//
// Readable is the caller's BIND reach; an unreadable table or codex keeps its
// position and id and nothing else, and a folder is never readable — it is a
// path, owned by no feature. TargetFeatureID, TargetName, TargetTableKind,
// OwnerWorkflowID and LogicalName are set only when Readable.
type ValidateWriteTarget struct {
	Position        string `json:"position"`
	TargetKind      string `json:"targetKind"`
	Direction       string `json:"direction"`
	Path            string `json:"path"`
	Line            int    `json:"line"`
	Call            string `json:"call,omitempty"`
	Arg             string `json:"arg"`
	TargetID        string `json:"targetID,omitempty"`
	TargetPath      string `json:"targetPath,omitempty"`
	NameForm        bool   `json:"nameForm,omitempty"`
	Readable        bool   `json:"readable"`
	TargetFeatureID string `json:"targetFeatureID,omitempty"`
	TargetName      string `json:"targetName,omitempty"`
	TargetTableKind string `json:"targetTableKind,omitempty"`
	OwnerWorkflowID string `json:"ownerWorkflowID,omitempty"`
	LogicalName     string `json:"logicalName,omitempty"`
	// Refusal is why the publish would refuse a folder target: the server's
	// words.
	Refusal string `json:"refusal,omitempty"`
	// Missing marks a refused folder target whose path names by its name no
	// Folder of the workflow's feature, which creating that Folder answers.
	Missing bool `json:"missing,omitempty"`
}

// Errors returns the blocking findings, in the order the server reported them.
func (r *ValidateResult) Errors() []ValidateFinding {
	var out []ValidateFinding
	for _, f := range r.Findings {
		if f.IsError() {
			out = append(out, f)
		}
	}
	return out
}

// OK reports whether the candidate would save cleanly. Warnings do not make it
// false — a save succeeds through them, and so does a push.
func (r *ValidateResult) OK() bool { return len(r.Errors()) == 0 }

// FileSaveResponse mirrors the workflow handler's FileSaveResponse: the saved
// file at the response root, plus soft save-time notices.
//
// Warnings is the SOFT tier of the save path — an unreachable secret is
// filtered out of the binding rather than refused — and it is the only place
// those notices exist, so the CLI passes them through verbatim rather than
// paraphrasing.
type FileSaveResponse struct {
	WorkflowFile
	Warnings []string `json:"warnings,omitempty"`
}

// FileDeleteResponse mirrors the handler's FileDeleteResponse. Deleting the
// last file that referenced a secret drops that binding, which is exactly the
// kind of change nobody asked for that a warning exists to surface.
type FileDeleteResponse struct {
	Warnings []string `json:"warnings,omitempty"`
}

// CreateWorkflowInput is the body of POST /workflow.
//
// The server's input type is the whole rdb.Workflow, and this deliberately is
// not: everything else on that row is either derived (the binding columns are
// stamped from the code at file save), stamped by the server (drafter
// attribution is scrubbed from HTTP input on purpose), or not the CLI's to set.
// Sending three fields makes it obvious that a first push creates an EMPTY
// workflow whose bindings then come from its files.
type CreateWorkflowInput struct {
	FeatureID  string `json:"featureID"`
	Title      string `json:"title"`
	Entrypoint string `json:"entrypoint"`
	// Parameters is the declared parameter set, when the folder manages one.
	// omitempty because a folder that does not manage parameters must create a
	// workflow with none rather than assert an empty declaration.
	Parameters []WorkflowParameter `json:"parameters,omitempty"`
	// PipPackages is omitempty because a create with none and a create with []
	// make the same row.
	PipPackages []string `json:"pipPackages,omitempty"`
	// RuntimeVersion is stamped at CREATE here, and the server creates a new
	// workflow on runtime 3 only (1 and 2 are retired and refused). An existing
	// runtime-1/2 workflow is raisable to 3 through WorkflowPatch — never
	// lowered, and never moved to 2.
	//
	// omitempty, so a folder that declares no runtime sends no key and the SERVER
	// chooses. Its default is no longer 1, so the answer is read back off the
	// created row rather than assumed — see resolvePushTarget.
	RuntimeVersion int `json:"runtimeVersion,omitempty"`
	// ReportingTimezone is the declared execution calendar, when the folder
	// manages one. A plain string with omitempty rather than the patch's pointer,
	// because the three-state distinction does not exist here: the CREATE
	// endpoint REFUSES an explicit empty string (reportingtz.ParseDeclared
	// rejects it) and stamps the organization's default when the key is absent,
	// which is exactly what an unmanaged folder wants. A folder declaring the
	// reset value sends the literal "UTC" instead — see effectiveDeclaredZone.
	ReportingTimezone string `json:"reportingTimezone,omitempty"`
	// Managed is the repository address this create claims, in the create's own
	// transaction (backend resource/rmanaged). Nil — no key — for a folder that
	// has no folder id, which is every create a legacy folder makes.
	Managed *ManagedClaimInput `json:"managed,omitempty"`
	// Language is fixed at create and sent only for js: an absent key is python
	// on every instance, including one that predates the field.
	Language string `json:"language,omitempty"`
	// Description and UseDedicatedCompute are omitempty because a create with
	// neither makes the row the server's defaults make.
	Description         string `json:"description,omitempty"`
	UseDedicatedCompute bool   `json:"useDedicatedCompute,omitempty"`
}

// WorkflowPatch is the body of PUT /workflow/:id, mirroring the subset of
// rworkflow.Patch the CLI writes.
//
// Two fields, both omitempty: every field of the server's Patch is an
// optional.V, so an absent key means "unchanged" while an explicit empty string
// would CLEAR the value. A folder whose manifest has lost its title must not be
// able to blank the workflow's.
//
// Entrypoint is here because the manifest owns it: without this the row keeps
// running whatever file it was created with, and an entrypoint RENAME is
// impossible — the server refuses to delete the file the row still names.
// Ordering matters and belongs to the caller: rworkflow's Update refuses an
// entrypoint the workflow has no file for, so the new file must be written
// BEFORE this patch, and the old one deleted after it.
// Parameters is a POINTER for the reason the string fields are omitempty: the
// server's Patch.Parameters is an optional slice, so an absent key leaves the
// declaration alone while an explicit [] CLEARS it. Both are things a folder
// legitimately means — "I don't manage parameters" and "I declare none" — and a
// plain slice with omitempty collapses them into the first, making it impossible
// to remove the last parameter from a workflow.
// ReportingTimezone is a POINTER for the same reason Parameters is one, and the
// server's rule is what forces it: an absent key leaves the declared execution
// zone alone, while an explicit "" RESETS it to the literal "UTC"
// (rworkflow.resolveDeclaredZonePatch). Both are things a folder legitimately
// means — "I don't manage the zone" and "I declare UTC" — and a plain string
// with omitempty collapses them into the first, making the reset unexpressible.
// PipPackages is a pointer for the reason Parameters is: an explicit [] clears
// the row's list, an absent key leaves it alone.
// Description and UseDedicatedCompute are pointers for the reason Parameters
// is: an explicit "" or false is a value, an absent key leaves the row's alone.
// RuntimeVersion is a plain int with omitempty, and the third state the
// pointers carry has nothing to describe here: the field moves ONE WAY (to 3, as
// runtime 1 and 2 are retired), so "the folder does not manage it" and "the
// folder declares the runtime the row already has" both mean "send nothing". The
// server refuses a lowering and a move to 2 outright; the CLI refuses a lowering
// earlier, before it has written anything.
type WorkflowPatch struct {
	Title               string               `json:"title,omitempty"`
	Entrypoint          string               `json:"entrypoint,omitempty"`
	Parameters          *[]WorkflowParameter `json:"parameters,omitempty"`
	ReportingTimezone   *string              `json:"reportingTimezone,omitempty"`
	PipPackages         *[]string            `json:"pipPackages,omitempty"`
	Description         *string              `json:"description,omitempty"`
	UseDedicatedCompute *bool                `json:"useDedicatedCompute,omitempty"`
	RuntimeVersion      int                  `json:"runtimeVersion,omitempty"`
}

// Empty reports a patch that would change nothing, so the caller can skip the
// round trip rather than send `{}`.
func (p WorkflowPatch) Empty() bool {
	return p.Title == "" && p.Entrypoint == "" && p.Parameters == nil &&
		p.ReportingTimezone == nil && p.PipPackages == nil && p.Description == nil &&
		p.UseDedicatedCompute == nil && p.RuntimeVersion == 0
}

// ValidateWorkflowFiles dry-runs a candidate workflow. Findings are data: a
// candidate full of errors still comes back as a successful call, and only a
// malformed request (no featureID, a feature the caller cannot read) is an
// error here.
//
// One of the two SLOW calls: the whole folder goes up in one body and every
// marker in it is resolved against the caller's access, so this is doing real
// work rather than reading a row.
func (c *Client) ValidateWorkflowFiles(ctx context.Context, in ValidateInput) (*ValidateResult, error) {
	var out ValidateResult
	if err := c.doSlow(ctx, "POST", "workflow/validate", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateWorkflow creates a workflow inside a feature. The row it returns is a
// parentless DRAFT — hidden until published — which is why the first push
// needs no separate checkout.
func (c *Client) CreateWorkflow(ctx context.Context, in CreateWorkflowInput) (*Workflow, error) {
	var out Workflow
	if err := c.Do(ctx, "POST", "workflow", in, &out); err != nil {
		return nil, err
	}
	out.Normalize()
	return &out, nil
}

// UpdateWorkflow patches a workflow's metadata and returns the response's
// `warnings` — soft save-time notices such as a draft's non-member approvers,
// or an entrypoint moved onto a file that carries a main guard, which no file
// save reports because that file was saved while it was still a helper.
//
// The response is the GET view of the updated row, but its `warnings` are
// these plain-text save notices, not the structured `warnings` of
// `GET /workflow/:id`, so it must not be decoded as a Workflow read.
func (c *Client) UpdateWorkflow(ctx context.Context, id string, patch WorkflowPatch) ([]string, error) {
	var out struct {
		Warnings []string `json:"warnings"`
	}
	if err := c.Do(ctx, "PUT", "workflow/"+url.PathEscape(id), patch, &out); err != nil {
		return nil, err
	}
	return out.Warnings, nil
}

// CheckoutWorkflow gets-or-creates the caller's own draft of a live workflow.
// Idempotent: calling it twice returns the same draft.
func (c *Client) CheckoutWorkflow(ctx context.Context, id string) (*Workflow, error) {
	var out Workflow
	if err := c.Do(ctx, "POST", "workflow/"+url.PathEscape(id)+"/checkout", nil, &out); err != nil {
		return nil, err
	}
	out.Normalize()
	return &out, nil
}

// StatusConflict is the status both optimistic-concurrency refusals answer
// with — a file whose stored content is not what the write asserted, and a
// commit whose parent has moved since the draft was seeded.
//
// An alias for net/http's constant rather than a second spelling of 409: named
// because the CLI branches on it in two commands and the branch is load-bearing
// — a 409 must never be routed into `wf publish`'s needs-review fallback, which
// is keyed on 400 — but the VALUE has one definition.
const StatusConflict = http.StatusConflict

// putWorkflowFileInput is the body of PUT /workflow/:id/files/*path, mirroring
// the anonymous input struct on that route in
// backend/api/v2/workflow/handler.go.
//
// BaseSha256 is a POINTER for the reason the server's is: the field has THREE
// meanings and a plain string carries two.
//
//	nil          no precondition — the write always applies (previous behaviour)
//	Ptr("")      assert the file does NOT exist yet (a create that must not clobber)
//	Ptr(<64 hex>) assert the stored content hashes to exactly this
//
// The digest is sha256 over the raw bytes, lowercase hex — the same function
// wfdir.Hash computes, which is what lets the CLI send its local sync
// baseline's hashes as preconditions. The server's rworkflow.ContentSHA256
// names wfdir.Hash in its own doc comment as the thing it must match; changing
// either without the other turns every push into a 409 storm.
//
// omitempty keeps the wire bytes of an unconditional write byte-identical to
// what the CLI sent before preconditions existed.
type putWorkflowFileInput struct {
	Content    string  `json:"content"`
	BaseSha256 *string `json:"baseSha256,omitempty"`
}

// deleteWorkflowFileInput is the OPTIONAL body of DELETE
// /workflow/:id/files/*path — same three-state pointer as the PUT above.
//
// The route accepted no body at all until preconditions existed, and gt decodes
// an empty body to the zero value, so a bodyless DELETE still means "no
// precondition". DeleteWorkflowFile therefore sends no body rather than `{}`
// when it has nothing to assert.
type deleteWorkflowFileInput struct {
	BaseSha256 *string `json:"baseSha256,omitempty"`
}

// PutWorkflowFile creates or replaces one file.
//
// This is the hard-validating path: unreachable `{{ ref }}` / `{{ write }}` /
// `{{ agent }}` / `{{ codex }}` markers roll the write back with a 400, and the
// file keeps its previous content. Secrets are the soft tier and come back as
// Warnings instead.
//
// baseSha256 is the optional compare-and-swap precondition described on
// putWorkflowFileInput. A failed precondition is a 409, and the write is rolled
// back — the file certainly keeps its previous content, exactly like a 400.
//
// The other SLOW call: every save re-derives the workflow's binding columns in
// the same transaction, so a file write is a row write with marker resolution
// attached — not something to hold to a read's deadline.
func (c *Client) PutWorkflowFile(ctx context.Context, id, path, content string, baseSha256 *string) (*FileSaveResponse, error) {
	var out FileSaveResponse
	body := putWorkflowFileInput{Content: content, BaseSha256: baseSha256}
	if err := c.doSlow(ctx, "PUT", workflowFilePath(id, path), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetWorkflowFile reads one file back by path, answering 404 when the row holds
// none.
//
// It lives on the write side because it exists for the write side: a PUT that
// died on a TIMEOUT may still have committed, and the only way to find out
// which is to ask. Nothing else reads a single file — the rest of the CLI wants
// the whole set — so this is a repair tool, not a read API.
func (c *Client) GetWorkflowFile(ctx context.Context, id, path string) (*WorkflowFile, error) {
	var out WorkflowFile
	if err := c.Do(ctx, "GET", workflowFilePath(id, path), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteWorkflowFile removes one file from a draft. The server refuses to
// delete the entrypoint; its message is passed through rather than second-
// guessed, because the remedy (change the entrypoint first) is its to state.
//
// baseSha256 asserts what is being deleted, and nil sends NO BODY AT ALL rather
// than `{}` — the route took none before preconditions existed, and an
// unconditional delete has no reason to start sending one.
func (c *Client) DeleteWorkflowFile(ctx context.Context, id, path string, baseSha256 *string) (*FileDeleteResponse, error) {
	var out FileDeleteResponse
	var body any
	if baseSha256 != nil {
		body = deleteWorkflowFileInput{BaseSha256: baseSha256}
	}
	if err := c.Do(ctx, "DELETE", workflowFilePath(id, path), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CommitDraftInput is the OPTIONAL body of POST /workflow/:id/commit, mirroring
// rworkflow.CommitDraftInput (backend/resource/rworkflow/model.go).
//
// An empty body is the normal case and means "no override": the commit then
// requires the parent to still be at the version this draft was seeded from,
// and is refused with a 409 when it is not.
//
// ConfirmHeadVersionID acknowledges the specific committed version this commit
// will OVERWRITE. It must equal the head AT COMMIT TIME, not merely be
// non-empty — a caller who learns the head, deliberates, and commits while a
// third version lands gets another 409. That re-refusal is the feature, which
// is why nothing here retries.
type CommitDraftInput struct {
	ConfirmHeadVersionID string `json:"confirmHeadVersionID,omitempty"`
	// IfDraftVersion is the draft's updatedAt as the caller read it: the server
	// refuses the publish with a 409 coded DraftChangedCode when the draft has
	// changed since. Empty checks nothing.
	IfDraftVersion string `json:"ifDraftVersion,omitempty"`
}

// DraftChangedCode is the `code` on the 409 a publish answers when its
// IfDraftVersion is no longer the draft's.
const DraftChangedCode = "draft_changed"

// DraftVersionEcho is what a publish answers about the IfDraftVersion it was
// sent. DraftVersionChecked is false from a Ronja that ignores the field.
type DraftVersionEcho struct {
	DraftVersionChecked bool `json:"draftVersionChecked"`
	// Cascade is a table commit's: "deferred" when its readers are held.
	Cascade string `json:"cascade,omitempty"`
}

// DraftVersion is a draft's updatedAt as IfDraftVersion carries it.
func DraftVersion(updatedAt time.Time) string {
	return updatedAt.Format(time.RFC3339Nano)
}

// CommitWorkflowDraft applies a draft onto its parent. Takes the DRAFT id.
//
// confirmHeadVersionID is empty for an ordinary commit, which sends no body at
// all — the shape this route took before the CAS existed. Supply it only after
// a 409 has named the version being overwritten, and only on a deliberate
// override (`wf publish --overwrite-remote`).
func (c *Client) CommitWorkflowDraft(ctx context.Context, draftID, confirmHeadVersionID, ifDraftVersion string) (DraftVersionEcho, error) {
	var body any
	if confirmHeadVersionID != "" || ifDraftVersion != "" {
		body = CommitDraftInput{ConfirmHeadVersionID: confirmHeadVersionID, IfDraftVersion: ifDraftVersion}
	}
	var out DraftVersionEcho
	err := c.Do(ctx, "POST", "workflow/"+url.PathEscape(draftID)+"/commit", body, &out)
	return out, err
}

// ListWorkflowVersions reads a workflow's committed version history, newest
// first — the server orders it (committed_at DESC, id DESC), which is the SAME
// total order rworkflow.resolveHeadVersionID resolves the head by, so element 0
// is the head rather than merely a recent version.
//
// It lives on the write side, like GetWorkflowFile, because it exists for the
// write side: the only caller is the commit CAS override, which needs the id of
// the version it is about to overwrite. The route answers a bare JSON array of
// rows and stamps no `url` on them (it is a LIST route), so treat these as
// identity and timing only.
func (c *Client) ListWorkflowVersions(ctx context.Context, parentID string) ([]Workflow, error) {
	var out []Workflow
	if err := c.Do(ctx, "GET", "workflow/"+url.PathEscape(parentID)+"/versions", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// HeadVersionID resolves the CAS anchor for a live workflow: the id of its most
// recently committed version, or — when it has never been versioned — the
// workflow's OWN id.
//
// The parent-id fallback is not a guess. It mirrors
// rworkflow.resolveHeadVersionID exactly: an unversioned workflow's drafts are
// seeded from the live row itself, so the live row IS the anchor, and sending
// anything else as confirmHeadVersionID would be refused.
//
// Deliberately NOT parsed out of the 409 message. The HTTP error body is the
// flat app-wide `{"error": "<prose>"}` shape with no structured payload, and a
// client that regexes an id out of prose starts silently overwriting the wrong
// version the day somebody rewords it.
func (c *Client) HeadVersionID(ctx context.Context, parentID string) (string, error) {
	versions, err := c.ListWorkflowVersions(ctx, parentID)
	if err != nil {
		return "", err
	}
	if len(versions) == 0 {
		return parentID, nil
	}
	return versions[0].ID, nil
}

// PublishWorkflowDraft takes a PARENTLESS draft live. Takes the draft's own id,
// which for a parentless draft is also the workflow's stable identity.
func (c *Client) PublishWorkflowDraft(ctx context.Context, draftID, ifDraftVersion string) (DraftVersionEcho, error) {
	var body any
	if ifDraftVersion != "" {
		body = CommitDraftInput{IfDraftVersion: ifDraftVersion}
	}
	var out DraftVersionEcho
	err := c.Do(ctx, "POST", "workflow/"+url.PathEscape(draftID)+"/publish", body, &out)
	return out, err
}

// DiscardWorkflowDraft deletes a draft, throwing its uncommitted changes away.
// The parent live workflow is untouched.
func (c *Client) DiscardWorkflowDraft(ctx context.Context, draftID string) error {
	return c.Do(ctx, "POST", "workflow/"+url.PathEscape(draftID)+"/discard", nil, nil)
}

// DeleteWorkflow soft-deletes a workflow — the row survives a 30-day TTL before
// the janitor purges it. Unlike DiscardWorkflowDraft this removes the WORKFLOW,
// so it is only ever reached through an explicit opt-in.
//
// The one case the CLI needs it for is a parentless draft — a workflow created
// by a first push and then abandoned. Discard cannot express it (there is no
// parent for the row to fall back to), and without this the only remaining
// answer is the web UI, which is no answer at all for a caller that has nothing
// but a terminal.
func (c *Client) DeleteWorkflow(ctx context.Context, id string) error {
	return c.Do(ctx, "DELETE", "workflow/"+url.PathEscape(id), nil, nil)
}

// RequestWorkflowReview submits the caller's own edit draft for admin review.
//
// NOTE the different prefix: this route lives on the GOVERNANCE handler, whose
// group is scoped `admin` rather than the core workflow handler's `automation`.
// The CLI's full-access PAT covers both; a scoped token would half-work, which
// is why the failure is reported as-is rather than swallowed.
func (c *Client) RequestWorkflowReview(ctx context.Context, draftID string) error {
	return c.Do(ctx, "POST", "workflow/draft/"+url.PathEscape(draftID)+"/request-review", nil, nil)
}

// workflowFilePath builds a file route, escaping each segment but keeping the
// separators — the route is a gin wildcard, so the path's own slashes are part
// of it rather than something to encode away.
func workflowFilePath(id, path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return "workflow/" + url.PathEscape(id) + "/files/" + strings.Join(segments, "/")
}
