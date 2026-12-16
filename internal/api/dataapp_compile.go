package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// DataAppCompileInput is POST /dataapp/compile's body: a whole app's files,
// compiled as the app DataAppID names would build them ("" for a new app in
// FeatureID), with Access and AllowedFolders over the app's own when set, and
// Pending the rows the caller's change list creates, which Access, the Folder
// list and the files name by alias. Nothing is saved.
type DataAppCompileInput struct {
	FeatureID  string              `json:"featureID"`
	DataAppID  string              `json:"dataAppID,omitempty"`
	Entrypoint string              `json:"entrypoint,omitempty"`
	Files      []DataAppSourceFile `json:"files"`
	Access     *DataAppAccess      `json:"access,omitempty"`
	// A pointer, so a list that gives no Folder is sent as [] and not read as
	// the app's own.
	AllowedFolders *[]FolderListEntry `json:"allowedFolders,omitempty"`
	Pending        []PendingName      `json:"pending,omitempty"`
}

// PendingName is a row the caller's change list creates, by the alias its
// folders name it with: a table (a metric's too), Agent or workflow, or a
// Folder by its Folder-list entry's spelling.
type PendingName struct {
	Kind  string `json:"kind"`
	Alias string `json:"alias"`
}

// DataAppSourceFile is one file of an app sent whole.
type DataAppSourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// DataAppCompileResult is the compile's verdict. An app that does not compile
// is a 200 with Compiled false, not a failed request.
type DataAppCompileResult struct {
	Compiled     bool                `json:"compiled"`
	CompileError *CompileError       `json:"compileError,omitempty"`
	Warnings     []CompileDiagnostic `json:"warnings,omitempty"`
}

// DataAppNotFoundCode is the compile route's 404 `code` for a dataAppID the
// caller cannot read. A 404 without it is a Ronja without the route.
const DataAppNotFoundCode = "data_app_not_found"

// maxCompileAnswer bounds the answer, which carries diagnostics, never files.
const maxCompileAnswer = 1 << 20

// CompileDataApp compiles an app's files without saving anything. A full
// instance answers *BusyError, carrying its Retry-After; every other non-2xx
// is an *Error.
func (c *Client) CompileDataApp(ctx context.Context, in DataAppCompileInput) (*DataAppCompileResult, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	header := http.Header{}
	header.Set("Accept", "application/json")
	header.Set("Content-Type", "application/json")
	const path = "/api/v2/dataapp/compile"
	resp, err := c.DoRaw(ctx, "POST", path, header, BytesBody(body), DefaultRawTimeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCompileAnswer))
	if err != nil {
		return nil, fmt.Errorf("read the compile answer from %s: %w", c.BaseURL+path, err)
	}
	switch {
	case resp.Status == http.StatusTooManyRequests:
		return nil, &BusyError{Message: errorFrom(resp.Status, raw).Code, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")), Body: raw}
	case resp.Status < 200 || resp.Status > 299:
		return nil, errorFrom(resp.Status, raw)
	}
	var out DataAppCompileResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode the compile answer from %s: %w", c.BaseURL+path, err)
	}
	return &out, nil
}
