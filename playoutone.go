package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// defaultLookupQuery finds a song's cart ID and current category name in the
// PlayoutONE_Standard database. It must return exactly two columns, in order:
//  1. the cart ID (PlayoutONE's Audio.UID, which MusicOne matches as cartId)
//  2. the song's current category NAME (as used in category_mapping)
//
// and take two parameters: title, then artist.
//
// Schema follows the playoutone-mcp project: Audio.Category is an integer ID
// into the Category table, whose Category column holds the name.
// Override with playoutone.lookup_query if needed.
const defaultLookupQuery = `SELECT TOP 1 a.UID, c.Category
FROM Audio a
LEFT JOIN Category c ON a.Category = c.ID
WHERE a.Title = ? AND a.Artist = ?
ORDER BY a.ID DESC`

var errCartNotFound = errors.New("song not found in PlayoutONE")

type CartInfo struct {
	CartID   string
	Category string
}

// cartLookup resolves "Artist - Title" to a cart and its current category.
type cartLookup interface {
	Lookup(ctx context.Context, artist, title string) (CartInfo, error)
}

// PlayoutOneDB looks songs up in PlayoutONE's SQL Server database over ODBC.
type PlayoutOneDB struct {
	ConnectionString string
	Query            string
}

func (p *PlayoutOneDB) Lookup(ctx context.Context, artist, title string) (CartInfo, error) {
	query := p.Query
	if strings.TrimSpace(query) == "" {
		query = defaultLookupQuery
	}

	db, err := sql.Open("odbc", p.ConnectionString)
	if err != nil {
		return CartInfo{}, fmt.Errorf("failed to open PlayoutONE database: %w", err)
	}
	defer db.Close()

	var cart, category sql.NullString
	err = db.QueryRowContext(ctx, query, title, artist).Scan(&cart, &category)
	if errors.Is(err, sql.ErrNoRows) {
		return CartInfo{}, errCartNotFound
	}
	if err != nil {
		return CartInfo{}, fmt.Errorf("PlayoutONE lookup query failed: %w", err)
	}
	if !cart.Valid || strings.TrimSpace(cart.String) == "" {
		return CartInfo{}, errCartNotFound
	}
	return CartInfo{
		CartID:   strings.TrimSpace(cart.String),
		Category: strings.TrimSpace(category.String),
	}, nil
}
