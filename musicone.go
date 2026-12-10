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

// defaultMusicOneBaseURL is MusicOne's EU server. Organisations hosted on
// another region (e.g. US: https://us.api.musicone.io) must set
// musicone.base_url in config.json.
const defaultMusicOneBaseURL = "https://api.musicone.io"

// errCartNotInMusicOne is returned when MusicOne has no song with the cart ID.
var errCartNotInMusicOne = errors.New("cart not found in MusicOne")

// MusicOneClient talks to the MusicOne Cloud Sync API
// (https://us.api.musicone.io/sync/docs).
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

type moveCategoryRequest struct {
	CartID   string `json:"cartId"`
	Category string `json:"category"`
}

// StationMove is MusicOne's outcome for one station that holds the cart.
type StationMove struct {
	StationID int    `json:"stationId"`
	MediaID   int    `json:"mediaId"`
	Result    string `json:"result"` // moved, unchanged, category_not_found, error
	Message   string `json:"message"`
}

type moveCategoryResponse struct {
	CartID   string        `json:"cartId"`
	Category string        `json:"category"`
	Results  []StationMove `json:"results"`
}

// errRetryable marks failures worth trying again later.
type errRetryable struct{ err error }

func (e errRetryable) Error() string { return e.err.Error() }
func (e errRetryable) Unwrap() error { return e.err }

// SetCategory moves an existing cart into the named category on every station
// that holds it, via POST /sync/media/category, and returns each station's
// outcome. The call is idempotent (stations already moved answer "unchanged"),
// so the whole request is re-sent when any station reports a temporary error.
func (c *MusicOneClient) SetCategory(ctx context.Context, cartID, category string) ([]StationMove, error) {
	attempts := c.MaxAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for n := 1; n <= attempts; n++ {
		moves, err := c.setCategoryOnce(ctx, cartID, category)
		if err == nil {
			return moves, nil
		}
		lastErr = err
		var r errRetryable
		if !errors.As(err, &r) || n == attempts {
			break
		}
		wait := c.Backoff(n)
		if logger != nil {
			logger.Printf("MusicOne category move for cart %s failed (attempt %d/%d), retrying in %s: %v", cartID, n, attempts, wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, lastErr
}

func (c *MusicOneClient) setCategoryOnce(ctx context.Context, cartID, category string) ([]StationMove, error) {
	body, err := json.Marshal(moveCategoryRequest{CartID: cartID, Category: category})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/sync/media/category", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "now-playing-bot")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, errRetryable{fmt.Errorf("request failed: %w", err)}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	text := strings.TrimSpace(string(respBody))

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s (%s)", errCartNotInMusicOne, cartID, text)
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, fmt.Errorf("MusicOne rejected the API key (401): %s - check musicone.api_key and that musicone.base_url is your region's server", text)
	case resp.StatusCode == http.StatusBadRequest:
		return nil, fmt.Errorf("MusicOne rejected the request (400): %s", text)
	case resp.StatusCode == http.StatusConflict:
		return nil, fmt.Errorf("MusicOne refused the move (409): %s - contact MusicOne support", text)
	case resp.StatusCode >= 500:
		return nil, errRetryable{fmt.Errorf("MusicOne server error %d: %s", resp.StatusCode, text)}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("unexpected status %d from MusicOne: %s", resp.StatusCode, text)
	}

	var parsed moveCategoryResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("could not parse MusicOne response: %w (body: %s)", err, text)
	}

	for _, m := range parsed.Results {
		if m.Result == "error" && (m.Message == "station_restoring" || m.Message == "station_import_in_progress") {
			return parsed.Results, errRetryable{fmt.Errorf("MusicOne station %d temporarily unavailable for cart %s: %s", m.StationID, cartID, m.Message)}
		}
	}
	return parsed.Results, nil
}
