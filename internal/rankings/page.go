package rankings

import (
	"context"
	"encoding/base64"
	"encoding/json"
)

// A ranked list pages in two parts: the snapshot's entries in rank_order,
// followed by everything the snapshot leaves out in the list's fallback order.
// Each part reads Postgres in chunks with the viewer's filters, so a list drops
// only what they block.
const (
	partRanked = iota
	partRest
)

// Cursor continues a ranked list. Version pins the snapshot paged while it is
// cached, so pages don't shift when a new snapshot is pushed.
type Cursor struct {
	Version string `json:"v,omitempty"`
	Part    int    `json:"ph,omitempty"`
	// Pos is the next ranked position in partRanked.
	Pos int `json:"p,omitempty"`
	// After is the rest's key of the last row read.
	After string `json:"a,omitempty"`
}

// Encode is the cursor's wire form.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads Encode's form.
func DecodeCursor(raw string) (Cursor, bool) {
	var c Cursor
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(b) > 4096 || json.Unmarshal(b, &c) != nil || c.Part < partRanked || c.Part > partRest || c.Pos < 0 {
		return Cursor{}, false
	}
	return c, true
}

// Row is one row of a list's rest: its id and the key the rest continues
// after.
type Row struct{ ID, Key string }

// Lister reads one viewer's list.
type Lister interface {
	// Admit keeps the ids the viewer's list shows, in their order.
	Admit(ctx context.Context, ids []string) ([]string, error)
	// Rest is up to n rows the viewer's list shows after key after ("" from
	// the start), in the list's fallback order.
	Rest(ctx context.Context, after string, n int) ([]Row, error)
}

// restScans bounds the rest's reads per page: a snapshot covering nearly
// everything leaves a short page and a cursor further on.
const restScans = 8

// Page is the next limit ids of r's list after cur, past the first skip
// (a numbered page's offset), and the cursor after them; nil at the end.
func Page(ctx context.Context, r *Ranking, l Lister, cur Cursor, limit, skip int) ([]string, *Cursor, error) {
	if cur.Version != r.Version {
		cur = Cursor{}
	}
	type item struct {
		id    string
		after Cursor
	}
	var items []item
	want := skip + limit + 1
	at := Cursor{Version: r.Version, Part: cur.Part, Pos: cur.Pos, After: cur.After}
	if at.Part == partRanked {
		size := max(2*limit, 50)
		for at.Pos < len(r.IDs) && len(items) < want {
			chunk := r.IDs[at.Pos:min(at.Pos+size, len(r.IDs))]
			kept, err := l.Admit(ctx, chunk)
			if err != nil {
				return nil, nil, err
			}
			for _, id := range kept {
				if p, ok := r.Position(id); ok {
					items = append(items, item{id, Cursor{Version: r.Version, Part: partRanked, Pos: p + 1}})
				}
			}
			at.Pos += len(chunk)
			size = min(2*size, 2000)
		}
		if at.Pos >= len(r.IDs) {
			at = Cursor{Version: r.Version, Part: partRest}
		}
	}
	short := false
	if at.Part == partRest && len(items) < want {
		size := max(2*limit, 50)
		for scans := 0; len(items) < want; scans++ {
			if scans == restScans {
				short = true
				break
			}
			rows, err := l.Rest(ctx, at.After, size)
			if err != nil {
				return nil, nil, err
			}
			for _, row := range rows {
				at.After = row.Key
				if _, ok := r.Position(row.ID); !ok {
					items = append(items, item{row.ID, Cursor{Version: r.Version, Part: partRest, After: row.Key}})
				}
			}
			if len(rows) < size {
				break
			}
			size = min(2*size, 2000)
		}
	}
	items = items[min(skip, len(items)):]
	ids := make([]string, 0, min(len(items), limit))
	for i := 0; i < len(items) && i < limit; i++ {
		ids = append(ids, items[i].id)
	}
	switch {
	case len(items) > limit:
		next := items[limit-1].after
		return ids, &next, nil
	case short:
		return ids, &at, nil
	}
	return ids, nil, nil
}
