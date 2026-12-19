package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ronjatech/ronja-cli/internal/api"
	"github.com/ronjatech/ronja-cli/internal/wfdir"
)

// The Agent command harness, a separate fake by the repo's convention. What
// it models is what the Agent folder is about:
//
//  1. THE SERVER REWRITES THE PROMPT. A bare id is wrapped in `{{…}}` on every
//     save (normalizePrompt, pinned to the server's regex), so a CLI that
//     compared the prompt it sent with the one stored would report drift for
//     ever.
//  2. AN OUTPUT SCHEMA GAINS `"type": "object"` on save.
//  3. A MAINTAINER'S PUT FORKS A DRAFT (mode draft_created), which a commit
//     takes live or the self-approval policy refuses — and a refused draft is
//     still open until it is discarded.
//  4. `updatedAt` IS THE DRIFT ANCHOR, moved by every write.
//  5. A MANAGED CREATE BY A CALLER WHO MAY NOT WRITE THE FEATURE is the coded
//     403 managed_create_needs_feature_write.
//  6. SCALARS ARE TRIMMED UNEVENLY (ragent): a create trims description, icon,
//     modelTier and effort; a PUT trims effort only, stores description and
//     icon raw, and refuses a modelTier outside the set untrimmed.
type fakeAgentInstance struct {
	managed *fakeManaged

	t  *testing.T
	mu sync.Mutex

	rows map[string]*api.Agent
	// workflows are workflow rows another folder manages, id → feature: what a
	// claim on them reads, never served whole.
	workflows map[string]string
	// maintainer makes every PUT fork a draft; refuseCommit refuses its commit
	// as the self-approval policy does.
	maintainer   bool
	refuseCommit bool
	// commitStatus answers a commit with that status instead, after taking
	// the draft live when commitLands; discardStatus answers a discard with
	// that status and leaves the draft open.
	commitStatus  int
	commitLands   bool
	discardStatus int
	// decide is what a live Agent's canDecideChange answers; nil leaves it out.
	decide *bool
	// folders are the Folders of the feature, name → id: a list entry names
	// one by either, and a read gives both.
	folders map[string]string
	drafts  map[string]*api.Agent // draft id → the forked row
	forked  map[string]string     // draft id → the live Agent it forked

	created   []api.AgentCreateInput
	updates   []map[string]json.RawMessage
	committed []string
	discarded []string
	nextID    int
	Requests  []string

	server *httptest.Server
	hook   routeHook
}

func newFakeAgentInstance(t *testing.T) *fakeAgentInstance {
	t.Helper()
	f := &fakeAgentInstance{t: t, rows: map[string]*api.Agent{}, drafts: map[string]*api.Agent{}, forked: map[string]string{}}
	f.managed = newFakeManaged(t, f.probeRow)
	f.managed.setRowFeature = func(_, id, feature string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.rows[id].FeatureID = feature
	}
	f.server = httptest.NewServer(f.hook.wrap(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAgentInstance) probeRow(kind, id string) fakeRowFacts {
	if row := f.rows[id]; kind == "agent" && row != nil {
		return fakeRowFacts{Exists: true, FeatureID: row.FeatureID, Root: true, Name: row.Name, Lifecycle: "live"}
	}
	if feature, ok := f.workflows[id]; kind == "workflow" && ok {
		return fakeRowFacts{Exists: true, FeatureID: feature, Root: true, Name: id, Lifecycle: "live"}
	}
	return fakeRowFacts{}
}

func (f *fakeAgentInstance) URL() string { return f.server.URL }

// AddAgent registers a live row as the server stores it.
func (f *fakeAgentInstance) AddAgent(row *api.Agent) *api.Agent {
	f.t.Helper()
	if row.FeatureID == "" {
		row.FeatureID = "collection-1"
	}
	if row.UpdatedAt.IsZero() {
		row.UpdatedAt = baseTime
	}
	row.Lifecycle = api.AgentLifecycleLive
	row.Prompt = normalizePrompt(row.Prompt)
	f.rows[row.ID] = row
	return row
}

// RowOf reads one row back, for assertions.
func (f *fakeAgentInstance) RowOf(id string) *api.Agent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[id]
}

// EditInRonja changes a row the way the web app does: the prompt, and the
// anchor with it.
func (f *fakeAgentInstance) EditInRonja(id, prompt string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := f.rows[id]
	row.Prompt = normalizePrompt(prompt)
	row.UpdatedAt = row.UpdatedAt.Add(24 * time.Hour)
}

func (f *fakeAgentInstance) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.Requests {
		if !strings.HasPrefix(r, "GET ") && !strings.Contains(r, "/api/v2/managed") {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAgentInstance) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.Requests = append(f.Requests, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	echoSpace(w, r)
	if f.managed.serve(w, r) {
		return
	}
	if r.URL.Path == "/api/v2/authentication/me" {
		writeJSON(w, map[string]any{
			"user":   map[string]any{"id": "usr-1", "email": "dev@example.com"},
			"role":   map[string]any{"name": "user", "privilegeLevel": 50},
			"tenant": map[string]any{"id": testTenantID, "name": "Test Org"},
		})
		return
	}
	f.serveAgentRoute(w, r)
}

// holds reports a request for this fake's Agent routes: a create, a draft, or
// an Agent it holds.
func (f *fakeAgentInstance) holds(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v2/agent")
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return false
	}
	rest = strings.TrimPrefix(rest, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	return rest == "" || strings.HasPrefix(rest, "draft/") || f.rows[rest] != nil
}

func (f *fakeAgentInstance) serveAgentRoute(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v2/agent")
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rest = strings.TrimPrefix(rest, "/")
	if draft, ok := strings.CutPrefix(rest, "draft/"); ok && r.Method == http.MethodPost {
		id, verb, _ := strings.Cut(draft, "/")
		f.serveDraft(w, id, verb)
		return
	}
	switch {
	case rest == "" && r.Method == http.MethodPost:
		f.serveCreate(w, r)
	case rest != "" && r.Method == http.MethodGet:
		row := f.rows[rest]
		if row == nil {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		view := f.view(row)
		view.ManagedBy = f.managed.managedBy("agent", row.ID, "")
		writeJSON(w, view)
	case rest != "" && r.Method == http.MethodPut:
		f.serveUpdate(w, r, rest)
	default:
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}
}

func (f *fakeAgentInstance) view(row *api.Agent) *api.Agent {
	out := *row
	out.References = append([]api.AgentReference{}, row.References...)
	out.CanDecideChange = f.decide
	return &out
}

func (f *fakeAgentInstance) serveCreate(w http.ResponseWriter, r *http.Request) {
	var in api.AgentCreateInput
	decodeBody(f.t, r, &in)
	if in.Managed != nil && f.managed.readOnlyFeatures[in.FeatureID] {
		writeCoded(w, http.StatusForbidden, api.ManagedCodeCreateNeedsFeatureWrite,
			fmt.Sprintf("a new Agent in %q from a repository goes live only when an Admin or a maintainer of %q deploys it with their own `ronja sync apply` or `ronja propose`; nothing was created", in.FeatureID, in.FeatureID), nil)
		return
	}
	f.created = append(f.created, in)
	f.nextID++
	row := &api.Agent{
		ID: fmt.Sprintf("agent-%020d", f.nextID), FeatureID: in.FeatureID, Lifecycle: api.AgentLifecycleLive,
		Name: in.Name, Prompt: normalizePrompt(in.Prompt), References: in.References,
		ApprovedTools: in.ApprovedTools, ApprovedToolGroups: in.ApprovedToolGroups, InputKinds: in.InputKinds,
		OutputSchema:   fakeStoredSchema(in.OutputSchema),
		AllowedFolders: f.storedFolders(in.AllowedFolders),
		UpdatedAt:      time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC),
	}
	for _, s := range []struct {
		dst *string
		src *string
	}{{&row.Description, in.Description}, {&row.Icon, in.Icon}, {&row.ModelTier, in.ModelTier}, {&row.Effort, in.Effort}, {&row.Concurrency, in.Concurrency}} {
		if s.src != nil {
			*s.dst = *s.src
		}
	}
	for _, v := range []*string{&row.Description, &row.Icon, &row.ModelTier, &row.Effort} {
		*v = strings.TrimSpace(*v)
	}
	f.rows[row.ID] = row
	if status, body := f.managed.createClaim("agent", in.FeatureID, row.ID, in.Managed); status != 0 {
		delete(f.rows, row.ID)
		writeCreateRefusal(w, status, body)
		return
	}
	writeJSON(w, f.view(row))
}

// storedFolders resolves a written Folder list as the server does, by name or
// id, into what a read gives back: both.
func (f *fakeAgentInstance) storedFolders(list []api.FolderListEntry) []api.FolderListEntry {
	out := []api.FolderListEntry{}
	for _, e := range list {
		for name, id := range f.folders {
			if e.Folder == name || e.Folder == id || e.FolderID == id {
				out = append(out, api.FolderListEntry{Folder: name, FolderID: id, Role: e.Role})
			}
		}
	}
	return out
}

// fakeStoredSchema is the server's output-contract default.
func fakeStoredSchema(raw json.RawMessage) json.RawMessage {
	if canonicalOutputSchema(raw) == "" {
		return nil
	}
	return json.RawMessage(canonicalOutputSchema(raw))
}

func (f *fakeAgentInstance) serveUpdate(w http.ResponseWriter, r *http.Request, id string) {
	row := f.rows[id]
	if row == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	var raw map[string]json.RawMessage
	decodeBody(f.t, r, &raw)
	f.updates = append(f.updates, raw)
	if v, ok := raw["modelTier"]; ok {
		var tier string
		_ = json.Unmarshal(v, &tier)
		if !slices.Contains([]string{"fast", "standard", "mega"}, tier) {
			http.Error(w, fmt.Sprintf(`{"error":"invalid model tier %q"}`, tier), http.StatusBadRequest)
			return
		}
	}
	target := row
	if f.maintainer {
		draft := *row
		draft.ID = fmt.Sprintf("agentdraft-%d", len(f.updates))
		target = &draft
	}
	str := func(key string, dst *string) {
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, dst)
		}
	}
	str("name", &target.Name)
	str("description", &target.Description)
	str("icon", &target.Icon)
	str("modelTier", &target.ModelTier)
	str("effort", &target.Effort)
	target.Effort = strings.TrimSpace(target.Effort)
	str("concurrency", &target.Concurrency)
	if v, ok := raw["prompt"]; ok {
		var p string
		_ = json.Unmarshal(v, &p)
		target.Prompt = normalizePrompt(p)
	}
	for key, dst := range map[string]*[]string{"approvedTools": &target.ApprovedTools, "approvedToolGroups": &target.ApprovedToolGroups, "inputKinds": &target.InputKinds} {
		if v, ok := raw[key]; ok {
			_ = json.Unmarshal(v, dst)
		}
	}
	if v, ok := raw["references"]; ok {
		_ = json.Unmarshal(v, &target.References)
	}
	if v, ok := raw["allowedFolders"]; ok {
		var list []api.FolderListEntry
		_ = json.Unmarshal(v, &list)
		target.AllowedFolders = f.storedFolders(list)
	}
	if v, ok := raw["outputSchema"]; ok {
		target.OutputSchema = fakeStoredSchema(v)
	}
	if f.maintainer {
		f.drafts[target.ID], f.forked[target.ID] = target, id
		writeJSON(w, map[string]any{"mode": api.AgentModeDraftCreated, "agent": f.view(target), "draftID": target.ID})
		return
	}
	row.UpdatedAt = row.UpdatedAt.Add(time.Hour)
	writeJSON(w, map[string]any{"mode": "live", "agent": f.view(row)})
}

func (f *fakeAgentInstance) serveDraft(w http.ResponseWriter, id, verb string) {
	draft := f.drafts[id]
	if draft == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	switch verb {
	case "commit":
		if f.refuseCommit {
			writeCoded(w, http.StatusForbidden, "self_approval_disabled", "your organization does not allow approving your own change", nil)
			return
		}
		if f.commitStatus != 0 && !f.commitLands {
			http.Error(w, `{"error":"unavailable"}`, f.commitStatus)
			return
		}
		f.committed = append(f.committed, id)
		live := f.rows[f.forked[id]]
		updated := *draft
		updated.ID, updated.UpdatedAt = live.ID, live.UpdatedAt.Add(time.Hour)
		f.rows[live.ID] = &updated
		if f.commitStatus != 0 {
			delete(f.drafts, id)
			http.Error(w, `{"error":"unavailable"}`, f.commitStatus)
			return
		}
	case "discard":
		if f.discardStatus != 0 {
			http.Error(w, `{"error":"unavailable"}`, f.discardStatus)
			return
		}
		f.discarded = append(f.discarded, id)
	default:
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	delete(f.drafts, id)
	writeJSON(w, map[string]any{"ok": true})
}

// agentFolder lays an adopted Agent folder down, bound to stack prod in
// collection-1: files maps a path to its content (a .json and its .md), bound
// a path to its Agent, seen a path to its anchor.
func agentFolder(t *testing.T, f *fakeAgentInstance, files, bound, seen map[string]string, deps map[string]wfdir.Dependency, bind map[string]string) string {
	t.Helper()
	tree := t.TempDir()
	root := tree + "/agents"
	id, err := wfdir.NewFolderID()
	if err != nil {
		t.Fatal(err)
	}
	manifest := &wfdir.Manifest{
		ID: id, Kind: wfdir.KindAgent, Title: "Agents", Dependencies: deps,
		Stacks: map[string]wfdir.Stack{"prod": {URL: f.URL(), TenantID: testTenantID, FeatureID: "collection-1", Bind: bind}},
	}
	lock := &wfdir.Lock{}
	if len(bound) > 0 {
		lock.SetBinding("prod", wfdir.Binding{Agents: bound})
		for p, agentID := range bound {
			lock.SetAgentSeen("prod", p, agentID, seen[p])
		}
	}
	if err := wfdir.SaveFolder(root, manifest, lock); err != nil {
		t.Fatalf("write folder: %v", err)
	}
	for p, content := range files {
		if err := wfdir.WriteFile(root, p, content); err != nil {
			t.Fatal(err)
		}
	}
	for p, agentID := range bound {
		f.managed.stage("collection-1", id, p, "agent", agentID, "")
	}
	return root
}

func signInAgent(t *testing.T, f *fakeAgentInstance) { t.Helper(); signInTo(t, f.URL()) }

// runAgentCLI is runCLI with stderr captured too.
func runAgentCLI(t *testing.T, workdir string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	stderr = captureStderr(t, func() {
		stdout, err = runCLI(t, workdir, args...)
	})
	return stdout, stderr, err
}
