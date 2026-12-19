package api

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
)

// The docs calls return the server's answer undecoded, so `ronja docs --json`
// prints every field the instance serves; the types below carry only what the
// text output reads (backend/api/v2/docs).

// DocsAnswer mirrors GET /docs/search.
type DocsAnswer struct {
	Passages    []DocsPassage `json:"passages"`
	SkillCaveat string        `json:"skillCaveat"`
	Ranking     string        `json:"ranking"`
	Release     string        `json:"release"`
	Endpoints   string        `json:"endpoints"`
	Notes       []string      `json:"notes"`
}

// DocsPassage mirrors edocsearch.Passage.
type DocsPassage struct {
	Source  string `json:"source"`
	Title   string `json:"title"`
	Page    string `json:"page"`
	Heading string `json:"heading"`
	Text    string `json:"text"`
}

// DocsPagePart mirrors GET /docs/page.
type DocsPagePart struct {
	Page       string `json:"page"`
	Content    string `json:"content"`
	NextOffset int    `json:"nextOffset"`
}

// SearchDocs is GET /docs/search?q=.
func (c *Client) SearchDocs(ctx context.Context, question string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Do(ctx, "GET", "docs/search?"+url.Values{"q": {question}}.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// ReadDocsPage is GET /docs/page?id=&offset=.
func (c *Client) ReadDocsPage(ctx context.Context, id string, offset int) (json.RawMessage, error) {
	q := url.Values{"id": {id}}
	if offset != 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	var raw json.RawMessage
	if err := c.Do(ctx, "GET", "docs/page?"+q.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}
