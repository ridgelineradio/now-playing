package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const defaultMusicOneBaseURL = "https://api.musicone.io"

// MusicOneClient talks to the MusicOne Cloud Sync API
// (https://api.musicone.io/sync/docs).
//
// It deliberately does NOT send the X-App-Version / X-Platform header pair:
// that pair identifies MusicOne's own CloudSync app, and once CloudSync is
// paired the organisation API key is refused on requests carrying it.
type MusicOneClient struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client

	// MaxAttempts bounds retries for temporary failures (network errors,
	// 5xx, station_restoring, station_import_in_progress).
	MaxAttempts int
	// Backoff returns how long to wait before retry number n (1-based).
	Backoff func(n int) time.Duration
}

func NewMusicOneClient(baseURL, apiKey string) *MusicOneClient {
	if baseURL == "" {
		baseURL = defaultMusicOneBaseURL
	}
	return &MusicOneClient{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      apiKey,
		HTTP:        &http.Client{Timeout: 30 * time.Second},
		MaxAttempts: 5,
		Backoff: func(n int) time.Duration {
			// 30s, 1m, 2m, 4m — station restores usually end within minutes.
			return time.Duration(30<<(n-1)) * time.Second
		},
	}
}

type syncMediaItem struct {
	CartID   string `json:"cartId"`
	Category string `json:"category"`
}

type syncMediaRequest struct {
	ImportMode bool            `json:"importMode"`
	Items      []syncMediaItem `json:"items"`
}

type syncMediaResult struct {
	CartID   string `json:"cartId"`
	Result   string `json:"result"`
	MediaIDs []int  `json:"mediaIds"`
	Message  string `json:"message"`
}

type syncMediaResponse struct {
	Results      []syncMediaResult `json:"results"`
	PendingDrain bool              `json:"pendingDrain"`
}

// errRetryable marks failures worth trying again later.
type errRetryable struct{ err error }

func (e errRetryable) Error() string { return e.err.Error() }
func (e errRetryable) Unwrap() error { return e.err }

// SetCategory pushes a new category name for a cart to MusicOne via
// POST /sync/media and returns the per-item result ("updated", "created", ...).
func (c *MusicOneClient) SetCategory(ctx context.Context, cartID, category string) (string, error) {
	attempts := c.MaxAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for n := 1; n <= attempts; n++ {
		result, err := c.setCategoryOnce(ctx, cartID, category)
		if err == nil {
			return result, nil
		}
		lastErr = err
		var r errRetryable
		if !errors.As(err, &r) || n == attempts {
			break
		}
		wait := c.Backoff(n)
		if logger != nil {
			logger.Printf("MusicOne sync for cart %s failed (attempt %d/%d), retrying in %s: %v", cartID, n, attempts, wait, err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
	return "", lastErr
}

func (c *MusicOneClient) setCategoryOnce(ctx context.Context, cartID, category string) (string, error) {
	body, err := json.Marshal(syncMediaRequest{
		ImportMode: false,
		Items:      []syncMediaItem{{CartID: cartID, Category: category}},
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/sync/media", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Api-Key", c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "now-playing-bot")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", errRetryable{fmt.Errorf("request failed: %w", err)}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return "", fmt.Errorf("MusicOne rejected the API key (401): %s", strings.TrimSpace(string(respBody)))
	case resp.StatusCode == http.StatusBadRequest:
		return "", fmt.Errorf("MusicOne rejected the request (400): %s", strings.TrimSpace(string(respBody)))
	case resp.StatusCode >= 500:
		return "", errRetryable{fmt.Errorf("MusicOne server error %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return "", fmt.Errorf("unexpected status %d from MusicOne: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed syncMediaResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", fmt.Errorf("could not parse MusicOne response: %w (body: %s)", err, strings.TrimSpace(string(respBody)))
	}

	for _, r := range parsed.Results {
		if !strings.EqualFold(r.CartID, cartID) {
			continue
		}
		if r.Result == "error" {
			if r.Message == "station_restoring" || r.Message == "station_import_in_progress" {
				return "", errRetryable{fmt.Errorf("MusicOne temporarily unavailable for cart %s: %s", cartID, r.Message)}
			}
			// Per the docs, any "error" item should be sent again on a later cycle.
			return "", errRetryable{fmt.Errorf("MusicOne error for cart %s: %s", cartID, r.Message)}
		}
		return r.Result, nil
	}

	// The docs: an item failing validation is left out of results entirely.
	return "", fmt.Errorf("cart %s missing from MusicOne results (failed validation); body: %s", cartID, strings.TrimSpace(string(respBody)))
}
