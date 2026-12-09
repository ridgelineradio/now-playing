package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func init() { logger = log.New(io.Discard, "", 0) }

type fakeLookup struct {
	info      CartInfo
	err       error
	gotArtist string
	gotTitle  string
}

func (f *fakeLookup) Lookup(_ context.Context, artist, title string) (CartInfo, error) {
	f.gotArtist, f.gotTitle = artist, title
	return f.info, f.err
}

type fakeSetter struct {
	calls    int
	cart     string
	category string
	result   string
	err      error
}

func (f *fakeSetter) SetCategory(_ context.Context, cart, category string) (string, error) {
	f.calls++
	f.cart, f.category = cart, category
	return f.result, f.err
}

var downvote = map[string]string{"A": "B", "B": "C"}

func TestUpdateSongCategoryMovesMappedSong(t *testing.T) {
	lk := &fakeLookup{info: CartInfo{CartID: "12345", Category: "A"}}
	m1 := &fakeSetter{result: "updated"}
	if err := updateSongCategory(context.Background(), "Fleetwood Mac - Gypsy", downvote, lk, m1); err != nil {
		t.Fatal(err)
	}
	if lk.gotArtist != "Fleetwood Mac" || lk.gotTitle != "Gypsy" {
		t.Fatalf("lookup got %q / %q", lk.gotArtist, lk.gotTitle)
	}
	if m1.calls != 1 || m1.cart != "12345" || m1.category != "B" {
		t.Fatalf("setter got %+v", m1)
	}
}

func TestUpdateSongCategorySkips(t *testing.T) {
	cases := map[string]*fakeLookup{
		"unmapped category": {info: CartInfo{CartID: "1", Category: "C"}},
		"not in playoutone": {err: errCartNotFound},
	}
	for name, lk := range cases {
		m1 := &fakeSetter{}
		if err := updateSongCategory(context.Background(), "X - Y", downvote, lk, m1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if m1.calls != 0 {
			t.Fatalf("%s: should not call MusicOne", name)
		}
	}
}

func TestUpdateSongCategoryErrors(t *testing.T) {
	if err := updateSongCategory(context.Background(), "no dash here", downvote, &fakeLookup{}, &fakeSetter{}); err == nil {
		t.Fatal("expected parse error")
	}
	lk := &fakeLookup{err: errors.New("db down")}
	if err := updateSongCategory(context.Background(), "X - Y", downvote, lk, &fakeSetter{}); err == nil {
		t.Fatal("expected lookup error")
	}
	m1 := &fakeSetter{err: errors.New("boom")}
	if err := updateSongCategory(context.Background(), "X - Y", downvote, &fakeLookup{info: CartInfo{CartID: "1", Category: "A"}}, m1); err == nil {
		t.Fatal("expected sync error")
	}
}

func testClient(url string) *MusicOneClient {
	c := NewMusicOneClient(url, "test-key")
	c.Backoff = func(int) time.Duration { return time.Millisecond }
	return c
}

func TestSetCategoryRequestShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sync/media" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Api-Key") != "test-key" {
			t.Errorf("missing api key")
		}
		if r.Header.Get("X-App-Version") != "" || r.Header.Get("X-Platform") != "" {
			t.Errorf("must not send CloudSync headers")
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		items := body["items"].([]any)
		item := items[0].(map[string]any)
		if body["importMode"] != false || len(items) != 1 || item["cartId"] != "ABC1" || item["category"] != "B" || len(item) != 2 {
			t.Errorf("unexpected body %v", body)
		}
		w.Write([]byte(`{"results":[{"cartId":"abc1","result":"updated","mediaIds":[45]}],"pendingDrain":true}`))
	}))
	defer srv.Close()
	res, err := testClient(srv.URL).SetCategory(context.Background(), "ABC1", "B")
	if err != nil || res != "updated" {
		t.Fatalf("res=%q err=%v", res, err)
	}
}

func TestSetCategoryRetriesTemporaryErrors(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt32(&n, 1) {
		case 1:
			w.Write([]byte(`{"results":[{"cartId":"1","result":"error","message":"station_restoring"}]}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"service_unavailable"}`))
		default:
			w.Write([]byte(`{"results":[{"cartId":"1","result":"updated"}]}`))
		}
	}))
	defer srv.Close()
	res, err := testClient(srv.URL).SetCategory(context.Background(), "1", "B")
	if err != nil || res != "updated" || n != 3 {
		t.Fatalf("res=%q err=%v calls=%d", res, err, n)
	}
}

func TestSetCategoryPermanentFailures(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"unauthorized":      {401, `{"error":"unauthorized"}`},
		"bad request":       {400, `{"error":[{"path":"items.0","message":"bad"}]}`},
		"missing from list": {200, `{"results":[],"pendingDrain":false}`},
	}
	for name, tc := range cases {
		var n int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&n, 1)
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		_, err := testClient(srv.URL).SetCategory(context.Background(), "1", "B")
		srv.Close()
		if err == nil || n != 1 {
			t.Fatalf("%s: err=%v calls=%d (want error, no retry)", name, err, n)
		}
	}
}

func TestDescribeJSONErrorSingleBackslash(t *testing.T) {
	data := []byte("{\n  \"playoutone\": {\n    \"connection_string\": \"Server=localhost\\p1sqlexpress;\"\n  }\n}")
	var c Config
	msg := describeJSONError(data, json.Unmarshal(data, &c))
	if !strings.Contains(msg, "line 3") || !strings.Contains(msg, "backslashes") {
		t.Fatalf("unhelpful message: %s", msg)
	}
	t.Log(msg)
}
