package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	result   []StationMove
	err      error
}

func (f *fakeSetter) SetCategory(_ context.Context, cart, category string) ([]StationMove, error) {
	f.calls++
	f.cart, f.category = cart, category
	return f.result, f.err
}

var downvote = map[string]string{"A": "B", "B": "C"}

func TestUpdateSongCategoryMovesMappedSong(t *testing.T) {
	lk := &fakeLookup{info: CartInfo{CartID: "12345", Category: "A"}}
	m1 := &fakeSetter{result: []StationMove{{StationID: 1, Result: "moved"}, {StationID: 2, Result: "unchanged"}}}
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

func TestUpdateSongCategoryStationProblems(t *testing.T) {
	lk := &fakeLookup{info: CartInfo{CartID: "1", Category: "a "}} // case/space-insensitive mapping
	for _, moves := range [][]StationMove{
		{{StationID: 1, Result: "moved"}, {StationID: 2, Result: "category_not_found"}},
		{{StationID: 1, Result: "error", Message: "ambiguous_category"}},
	} {
		m1 := &fakeSetter{result: moves}
		if err := updateSongCategory(context.Background(), "X - Y", downvote, lk, m1); err == nil {
			t.Fatalf("expected error for %+v", moves)
		}
		if m1.category != "B" {
			t.Fatalf("mapping not applied: %q", m1.category)
		}
	}
	// Cart unknown to MusicOne is logged, not an error.
	m1 := &fakeSetter{err: fmt.Errorf("%w: 1", errCartNotInMusicOne)}
	if err := updateSongCategory(context.Background(), "X - Y", downvote, lk, m1); err != nil {
		t.Fatal(err)
	}
}

func testClient(url string) *MusicOneClient {
	c := NewMusicOneClient(url, "test-key")
	c.Backoff = func(int) time.Duration { return time.Millisecond }
	return c
}

func TestSetCategoryRequestShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sync/media/category" {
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
		if body["cartId"] != "ABC1" || body["category"] != "Classic Rock" || len(body) != 2 {
			t.Errorf("unexpected body %v", body)
		}
		w.Write([]byte(`{"cartId":"ABC1","category":"Classic Rock","results":[{"stationId":1,"mediaId":45,"result":"moved"},{"stationId":2,"mediaId":46,"result":"unchanged"}]}`))
	}))
	defer srv.Close()
	moves, err := testClient(srv.URL+"/").SetCategory(context.Background(), "ABC1", "Classic Rock")
	if err != nil || len(moves) != 2 || moves[0].Result != "moved" || moves[1].MediaID != 46 {
		t.Fatalf("moves=%+v err=%v", moves, err)
	}
}

func TestSetCategoryRetriesTemporaryErrors(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt32(&n, 1) {
		case 1:
			w.Write([]byte(`{"results":[{"stationId":1,"result":"moved"},{"stationId":2,"result":"error","message":"station_restoring"}]}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":"service_unavailable"}`))
		default:
			w.Write([]byte(`{"results":[{"stationId":1,"result":"unchanged"},{"stationId":2,"result":"moved"}]}`))
		}
	}))
	defer srv.Close()
	moves, err := testClient(srv.URL).SetCategory(context.Background(), "1", "B")
	if err != nil || len(moves) != 2 || moves[1].Result != "moved" || n != 3 {
		t.Fatalf("moves=%+v err=%v calls=%d", moves, err, n)
	}
}

func TestSetCategoryPermanentFailures(t *testing.T) {
	cases := map[string]struct {
		status   int
		body     string
		notFound bool
	}{
		"unauthorized":   {401, `{"error":"unauthorized"}`, false},
		"bad request":    {400, `{"error":"invalid_payload"}`, false},
		"no owner":       {409, `{"error":"no_owner"}`, false},
		"cart not found": {404, `{"error":"cart_not_found"}`, true},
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
		if errors.Is(err, errCartNotInMusicOne) != tc.notFound {
			t.Fatalf("%s: errCartNotInMusicOne=%v", name, errors.Is(err, errCartNotInMusicOne))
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
