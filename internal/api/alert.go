package api

import (
	"context"
	"encoding/json"
	"net/url"
	"time"
)

// The alert calls return the server's answer undecoded, so `ronja alerts
// --json` prints every field the instance serves; the types below carry only
// what the human output reads (backend/resource/ralert/model.go, watched.go).

// AlertList mirrors GET /alerts.
type AlertList struct {
	Alerts    []Alert `json:"alerts"`
	Truncated bool    `json:"truncated"`
}

// Alert mirrors ralert.AlertView.
type Alert struct {
	ID             string          `json:"id"`
	Source         string          `json:"source"`
	Title          string          `json:"title"`
	Detail         string          `json:"detail"`
	ResourceID     string          `json:"resourceId"`
	FeatureID      string          `json:"featureId"`
	State          string          `json:"state"`
	BrokenSince    time.Time       `json:"brokenSince"`
	LastFailureAt  *time.Time      `json:"lastFailureAt"`
	Failures       int             `json:"failures"`
	EndedAt        *time.Time      `json:"endedAt"`
	AcknowledgedBy string          `json:"acknowledgedBy"`
	AcknowledgedAt *time.Time      `json:"acknowledgedAt"`
	Quiet          bool            `json:"quiet"`
	FeatureWatched bool            `json:"featureWatched"`
	Reason         *AlertReason    `json:"reason"`
	Deliveries     []AlertDelivery `json:"deliveries"`
	LatestRunID    string          `json:"latestRunId"`
}

// AlertReason is why an alert tells people: who asked Ronja to watch its
// feature, and when.
type AlertReason struct {
	AskedBy     string    `json:"askedBy"`
	AskedAt     time.Time `json:"askedAt"`
	FeatureName string    `json:"featureName"`
}

// AlertDelivery is one person or address an alert's step reached.
type AlertDelivery struct {
	Address string `json:"address"`
	Status  string `json:"status"`
}

// FeatureAlerts mirrors GET /alerts/feature/{id}: whether the feature is
// watched and a replay of its last 30 days.
type FeatureAlerts struct {
	FeatureID   string           `json:"featureId"`
	FeatureName string           `json:"featureName"`
	Watched     bool             `json:"watched"`
	AskedBy     string           `json:"askedBy"`
	AskedAt     *time.Time       `json:"askedAt"`
	MayChange   bool             `json:"mayChange"`
	Waiting     int              `json:"waiting"`
	Candidates  []AlertCandidate `json:"candidates"`
}

// AlertCandidate is one thing in the feature that could alert.
type AlertCandidate struct {
	Source      string     `json:"source"`
	Key         string     `json:"key"`
	Name        string     `json:"name"`
	BrokenNow   bool       `json:"brokenNow"`
	Alerts30d   int        `json:"alerts30d"`
	Failures30d int        `json:"failures30d"`
	Since       *time.Time `json:"since"`
}

// Alerts is GET /alerts with q's filters (state, feature, source, key,
// since), passed through for the server to check.
func (c *Client) Alerts(ctx context.Context, q url.Values) (json.RawMessage, error) {
	path := "alerts"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var raw json.RawMessage
	if err := c.Do(ctx, "GET", path, nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// FeatureAlertSetup is GET /alerts/feature/{id}.
func (c *Client) FeatureAlertSetup(ctx context.Context, featureID string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Do(ctx, "GET", "alerts/feature/"+url.PathEscape(featureID), nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// WatchFeature is PUT /alerts/feature/{id}.
func (c *Client) WatchFeature(ctx context.Context, featureID string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Do(ctx, "PUT", "alerts/feature/"+url.PathEscape(featureID), nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// StopWatchingFeature is DELETE /alerts/feature/{id}.
func (c *Client) StopWatchingFeature(ctx context.Context, featureID string) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := c.Do(ctx, "DELETE", "alerts/feature/"+url.PathEscape(featureID), nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}
