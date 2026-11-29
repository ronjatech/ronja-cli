package api

import "context"

// Folder is the subset of POST /api/v2/filesystem/folders' answer (rdb.Folder)
// a deploy reads back.
type Folder struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	FeatureID string `json:"featureID,omitempty"`
}

// CreateFeatureFolder creates the Folder name in featureID, in an organization
// whose files are in Folders (backend/api/v2/filesystem/handler.go, POST
// /filesystem/folders with featureID and no parentID). It takes what creating
// a table in the feature takes, and a name the feature already holds,
// case-insensitively, is a 409.
func (c *Client) CreateFeatureFolder(ctx context.Context, featureID, name string) (*Folder, error) {
	var out Folder
	body := map[string]string{"featureID": featureID, "name": name}
	if err := c.Do(ctx, "POST", "filesystem/folders", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
