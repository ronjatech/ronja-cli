package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"
)

// AgentLifecycleLive is the lifecycle of an Agent a folder deployed (backend
// ragent.Lifecycle*).
const AgentLifecycleLive = "live"

// AgentModeDraftCreated is the update mode of a PUT that forked a draft
// (api/v2/agent PatchAgentOutput.Mode).
const AgentModeDraftCreated = "draft_created"

// AgentReference is one entry of an Agent's reference set, in the server's
// vocabulary (a table is "model").
type AgentReference struct {
	ResourceID   string `json:"resourceID"`
	ResourceKind string `json:"resourceKind"`
}

// Agent is GET /agent/:id: the Agent view plus its references and the
// managed/decision fields a folder reads.
type Agent struct {
	ID                 string           `json:"id"`
	FeatureID          string           `json:"featureID"`
	Lifecycle          string           `json:"lifecycle"`
	Name               string           `json:"name"`
	Description        string           `json:"description"`
	Icon               string           `json:"icon"`
	Concurrency        string           `json:"concurrency"`
	Prompt             string           `json:"prompt"`
	ModelTier          string           `json:"modelTier"`
	Effort             string           `json:"effort"`
	ApprovedTools      []string         `json:"approvedTools"`
	ApprovedToolGroups []string         `json:"approvedToolGroups"`
	InputKinds         []string         `json:"inputKinds"`
	OutputSchema       json.RawMessage  `json:"outputSchema"`
	References         []AgentReference `json:"references"`
	// AllowedFolders is the Agent's Folder list; GET names each Folder the
	// reader may open, as an automation's read does.
	AllowedFolders []FolderListEntry `json:"allowedFolders"`
	UpdatedAt      time.Time         `json:"updatedAt"`
	ManagedBy      *ManagedBy        `json:"managedBy,omitempty"`
	// CanDecideChange is nil when the server could not tell (or is older):
	// the CLI reads that as "cannot tell", never as either answer.
	CanDecideChange *bool `json:"canDecideChange,omitempty"`
}

// Stamp is the drift anchor's one spelling, for Automation.Stamp's reason.
func (a *Agent) Stamp() string {
	if a == nil || a.UpdatedAt.IsZero() {
		return ""
	}
	return a.UpdatedAt.UTC().Format(time.RFC3339Nano)
}

// AgentCreateInput is POST /agent's body. Fields the folder does not declare
// are left out, so the server's defaults apply.
type AgentCreateInput struct {
	FeatureID          string             `json:"featureID"`
	Name               string             `json:"name"`
	Description        *string            `json:"description,omitempty"`
	Icon               *string            `json:"icon,omitempty"`
	Prompt             string             `json:"prompt"`
	ModelTier          *string            `json:"modelTier,omitempty"`
	Effort             *string            `json:"effort,omitempty"`
	ApprovedTools      []string           `json:"approvedTools,omitempty"`
	ApprovedToolGroups []string           `json:"approvedToolGroups,omitempty"`
	InputKinds         []string           `json:"inputKinds,omitempty"`
	OutputSchema       json.RawMessage    `json:"outputSchema,omitempty"`
	References         []AgentReference   `json:"references,omitempty"`
	Concurrency        *string            `json:"concurrency,omitempty"`
	AllowedFolders     []FolderListEntry  `json:"allowedFolders,omitempty"`
	Managed            *ManagedClaimInput `json:"managed,omitempty"`
}

// AgentPatch is PUT /agent/:id's body: only the fields set are sent.
// OutputSchema is sent when SetOutputSchema is true — JSON null clears it.
type AgentPatch struct {
	Name               *string
	Description        *string
	Icon               *string
	Prompt             *string
	ModelTier          *string
	Effort             *string
	ApprovedTools      *[]string
	ApprovedToolGroups *[]string
	InputKinds         *[]string
	References         *[]AgentReference
	Concurrency        *string
	// AllowedFolders replaces the Folder list whole; nil keeps it.
	AllowedFolders  *[]FolderListEntry
	SetOutputSchema bool
	OutputSchema    json.RawMessage
}

// Empty reports a patch that would send nothing.
func (p AgentPatch) Empty() bool {
	return p.Name == nil && p.Description == nil && p.Icon == nil && p.Prompt == nil &&
		p.ModelTier == nil && p.Effort == nil && p.ApprovedTools == nil &&
		p.ApprovedToolGroups == nil && p.InputKinds == nil && p.References == nil &&
		p.Concurrency == nil && p.AllowedFolders == nil && !p.SetOutputSchema
}

func (p AgentPatch) MarshalJSON() ([]byte, error) {
	body := map[string]any{}
	set := func(key string, v any, ok bool) {
		if ok {
			body[key] = v
		}
	}
	set("name", p.Name, p.Name != nil)
	set("description", p.Description, p.Description != nil)
	set("icon", p.Icon, p.Icon != nil)
	set("prompt", p.Prompt, p.Prompt != nil)
	set("modelTier", p.ModelTier, p.ModelTier != nil)
	set("effort", p.Effort, p.Effort != nil)
	set("approvedTools", p.ApprovedTools, p.ApprovedTools != nil)
	set("approvedToolGroups", p.ApprovedToolGroups, p.ApprovedToolGroups != nil)
	set("inputKinds", p.InputKinds, p.InputKinds != nil)
	set("references", p.References, p.References != nil)
	set("concurrency", p.Concurrency, p.Concurrency != nil)
	set("allowedFolders", p.AllowedFolders, p.AllowedFolders != nil)
	if p.SetOutputSchema {
		if len(p.OutputSchema) == 0 {
			body["outputSchema"] = nil
		} else {
			body["outputSchema"] = p.OutputSchema
		}
	}
	return json.Marshal(body)
}

// AgentUpdate is PUT /agent/:id's answer: the row written to (the live Agent,
// or the draft the PUT forked) and the mode that says which.
type AgentUpdate struct {
	Mode    string `json:"mode"`
	Agent   *Agent `json:"agent"`
	DraftID string `json:"draftID"`
}

func agentPath(id string) string { return "agent/" + url.PathEscape(id) }

// GetAgent reads one Agent with its references. Scope: agents:read.
//
// An Agent that exists but is not yours, and an id matching nothing, both mean
// "not available to you": a current backend answers 404 for both, an older one
// `400 {"error":"no rows"}` for the second, and the edge verifier treats every
// one of them alike.
func (c *Client) GetAgent(ctx context.Context, id string) (*Agent, error) {
	var out Agent
	if err := c.Do(ctx, "GET", agentPath(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateAgent creates an Agent. A shared feature answers lifecycle "proposed"
// for a caller who may not write it live (only without a claim: with one the
// server refuses, ManagedCodeCreateNeedsFeatureWrite).
func (c *Client) CreateAgent(ctx context.Context, in AgentCreateInput) (*Agent, error) {
	var out Agent
	if err := c.Do(ctx, "POST", "agent", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateAgent patches an Agent: in place for an admin or a private owner, as
// a forked draft (AgentModeDraftCreated) for anyone else.
func (c *Client) UpdateAgent(ctx context.Context, id string, patch AgentPatch) (*AgentUpdate, error) {
	var out AgentUpdate
	if err := c.Do(ctx, "PUT", agentPath(id), patch, &out); err != nil {
		return nil, err
	}
	if out.Agent == nil {
		return nil, fmt.Errorf("PUT /agent/%s answered no agent", id)
	}
	return &out, nil
}

// CommitAgentDraft takes a draft live.
func (c *Client) CommitAgentDraft(ctx context.Context, draftID string) error {
	return c.Do(ctx, "POST", "agent/draft/"+url.PathEscape(draftID)+"/commit", nil, nil)
}

// DiscardAgentDraft drops a draft without touching its live Agent.
func (c *Client) DiscardAgentDraft(ctx context.Context, draftID string) error {
	return c.Do(ctx, "POST", "agent/draft/"+url.PathEscape(draftID)+"/discard", nil, nil)
}
