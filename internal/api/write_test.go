package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"mivport/internal/testdb"
)

type client struct {
	t     *testing.T
	h     http.Handler
	token string
}

func (c client) do(method, path string, body any, wantStatus int, out any) {
	c.t.Helper()
	var buf io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		buf = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, buf)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, wantStatus, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			c.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

func newUser(t *testing.T, h http.Handler, name string) client {
	t.Helper()
	c := client{t: t, h: h}
	c.do("POST", "/v1/auth/register", map[string]any{"username": name, "password": "correct horse battery"}, 201, nil)
	var tok struct{ Token string }
	c.do("POST", "/v1/auth/token", map[string]any{"username": name, "password": "correct horse battery", "client": "test"}, 200, &tok)
	c.token = tok.Token
	return c
}

type result struct {
	Status    string
	PlaceID   string `json:"place_id"`
	Rev       int
	Error     string
	Conflicts []struct {
		Field string
		Won   bool
	}
}

// send posts one edit and returns its result.
func (c client) send(e map[string]any) result {
	c.t.Helper()
	if _, ok := e["edit_id"]; !ok {
		e["edit_id"] = uuid.NewString()
	}
	var res struct{ Results []result }
	c.do("POST", "/v1/edits", map[string]any{"client": "test", "edits": []any{e}}, 200, &res)
	return res.Results[0]
}

func at(minutes int) string {
	return time.Date(2026, 6, 1, 12, minutes, 0, 0, time.UTC).Format(time.RFC3339)
}

func placeName(t *testing.T, c client, id string) (string, int) {
	t.Helper()
	var res struct {
		Feature struct {
			Properties struct {
				Name string
				Rev  int
			}
		}
	}
	c.do("GET", "/v1/places/"+id, nil, 200, &res)
	return res.Feature.Properties.Name, res.Feature.Properties.Rev
}

func setupWrite(t *testing.T) (http.Handler, *pgxpool.Pool) {
	pool := testdb.New(t)
	_, err := pool.Exec(context.Background(), `
INSERT INTO osm.feature (osm_type, osm_id, kind, class, name, tags, geom, point) VALUES
  ('W', 3, 'harbour', 'marine', 'OSM Havn', '{"harbour":"yes"}',
   'SRID=4326;POINT(10.1 56.1)', 'SRID=4326;POINT(10.1 56.1)'),
  ('N', 7, 'fuel', 'marine', 'OSM Fuel', '{"waterway":"fuel"}',
   'SRID=4326;POINT(10.4 56.4)', 'SRID=4326;POINT(10.4 56.4)')`)
	if err != nil {
		t.Fatal(err)
	}
	return New(pool, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{MediaDir: t.TempDir()}).Handler(), pool
}

func TestEdits(t *testing.T) {
	h, pool := setupWrite(t)
	anna := newUser(t, h, "anna")
	bo := newUser(t, h, "bo")
	anon := client{t: t, h: h}

	t.Run("auth", func(t *testing.T) {
		anon.do("POST", "/v1/edits", map[string]any{"edits": []any{}}, 401, nil)
		anon.do("POST", "/v1/auth/token", map[string]any{"username": "anna", "password": "wrong password!", "client": "x"}, 401, nil)
		anon.do("POST", "/v1/auth/register", map[string]any{"username": "anna", "password": "correct horse battery"}, 409, nil)
		var me struct{ Username, Role string }
		anna.do("GET", "/v1/me", nil, 200, &me)
		if me.Username != "anna" || me.Role != "contributor" {
			t.Errorf("me = %+v", me)
		}
	})

	var cove string
	t.Run("create and modify", func(t *testing.T) {
		r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "anchorage", "name": "Cove", "geom": map[string]any{"lat": 56.2, "lon": 10.2},
			"attrs": map[string]any{"protection": map[string]any{"N": "good", "SW": "poor"}, "bottom": []string{"sand", "weed"}},
		}})
		if r.Status != "applied" || r.Rev != 1 {
			t.Fatalf("create = %+v", r)
		}
		cove = r.PlaceID
		r = anna.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": 1, "made_at": at(1),
			"set": map[string]any{"name": "Quiet Cove"}})
		if r.Status != "applied" || r.Rev != 2 {
			t.Fatalf("modify = %+v", r)
		}
		// Same values again: nothing to do.
		r = anna.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": 2, "made_at": at(2),
			"set": map[string]any{"name": "Quiet Cove"}})
		if r.Status != "unchanged" {
			t.Fatalf("no-op modify = %+v", r)
		}
	})

	t.Run("offline conflicts: newest made_at wins per field", func(t *testing.T) {
		// Both based on rev 2. Bo's edit was made later but arrives first.
		r := bo.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": 2, "made_at": at(30),
			"set": map[string]any{"name": "Bo's Cove"}})
		if r.Status != "applied" || len(r.Conflicts) != 0 {
			t.Fatalf("bo = %+v", r)
		}
		// Anna's older edit of the same field loses; her other field applies.
		r = anna.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": 2, "made_at": at(20),
			"set": map[string]any{"name": "Anna's Cove", "attrs": map[string]any{"holding": "good"}}})
		if r.Status != "applied" || len(r.Conflicts) != 1 || r.Conflicts[0].Field != "name" || r.Conflicts[0].Won {
			t.Fatalf("anna = %+v", r)
		}
		if name, _ := placeName(t, anon, cove); name != "Bo's Cove" {
			t.Errorf("name = %q", name)
		}
		// A newer offline edit of the same field wins.
		r = anna.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": 2, "made_at": at(40),
			"set": map[string]any{"name": "Anna's Cove"}})
		if len(r.Conflicts) != 1 || !r.Conflicts[0].Won {
			t.Fatalf("anna newer = %+v", r)
		}
		if name, _ := placeName(t, anon, cove); name != "Anna's Cove" {
			t.Errorf("name = %q", name)
		}
		var n int
		pool.QueryRow(context.Background(), "SELECT count(*) FROM core.edit_conflict WHERE place_id = $1", cove).Scan(&n)
		if n != 2 {
			t.Errorf("recorded conflicts = %d, want 2", n)
		}
	})

	t.Run("resending an edit is safe", func(t *testing.T) {
		e := map[string]any{"edit_id": uuid.NewString(), "op": "modify", "place_id": cove, "base_rev": 5,
			"made_at": at(41), "set": map[string]any{"attrs": map[string]any{"fee": true}}}
		first := anna.send(e)
		again := anna.send(e)
		if first.Status != "applied" || again.Rev != first.Rev || again.Status != first.Status {
			t.Fatalf("first %+v, again %+v", first, again)
		}
		if _, rev := placeName(t, anon, cove); rev != first.Rev {
			t.Errorf("rev = %d, want %d", rev, first.Rev)
		}
		if r := bo.send(e); r.Status != "rejected" {
			t.Errorf("other user reusing edit_id = %+v", r)
		}
	})

	t.Run("validation", func(t *testing.T) {
		bad := []map[string]any{
			{"kind": "anchorage", "name": "No position"},
			{"kind": "nope", "geom": map[string]any{"lat": 1, "lon": 1}},
			{"kind": "toilets", "geom": map[string]any{"lat": 1, "lon": 1}, "attrs": map[string]any{"bottom": []string{"sand"}}},
			{"kind": "anchorage", "geom": map[string]any{"lat": 1, "lon": 1}, "attrs": map[string]any{"protection": map[string]any{"NNE": "good"}}},
			{"kind": "anchorage", "geom": map[string]any{"lat": 1, "lon": 1}, "attrs": map[string]any{"made_up": 1}},
			{"kind": "anchorage", "geom": map[string]any{"lat": 91, "lon": 1}},
			{"kind": "harbour", "osm": map[string]any{"type": "node", "id": 999}},
		}
		for i, set := range bad {
			if r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": set}); r.Status != "rejected" {
				t.Errorf("case %d accepted: %+v", i, r)
			}
		}
	})

	t.Run("osm link and children", func(t *testing.T) {
		r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "harbour", "osm": map[string]any{"type": "way", "id": 3}, "attrs": map[string]any{"vhf": "12"}}})
		if r.Status != "applied" {
			t.Fatalf("linked create = %+v", r)
		}
		havn := r.PlaceID
		if name, _ := placeName(t, anon, "osm:w3"); name != "OSM Havn" {
			t.Errorf("name via osm = %q", name)
		}
		if r := bo.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "harbour", "osm": map[string]any{"type": "way", "id": 3}}}); r.Status != "rejected" {
			t.Errorf("second link to same OSM element = %+v", r)
		}
		// Offline client: chooses the id itself so the child can refer to it.
		toilets := uuid.NewString()
		r = bo.send(map[string]any{"op": "create", "place_id": toilets, "made_at": at(0), "set": map[string]any{
			"kind": "toilets", "parent_id": havn, "geom": map[string]any{"lat": 56.1001, "lon": 10.1},
			"attrs": map[string]any{"description": "Nicer than the ones by the fuel dock", "fee": false}}})
		if r.Status != "applied" || r.PlaceID != toilets {
			t.Fatalf("child = %+v", r)
		}
		r = anna.send(map[string]any{"op": "modify", "place_id": havn, "base_rev": 1, "made_at": at(1),
			"set": map[string]any{"parent_id": toilets}})
		if r.Status != "rejected" {
			t.Errorf("parent loop accepted: %+v", r)
		}
	})

	t.Run("delete and restore", func(t *testing.T) {
		_, rev := placeName(t, anon, cove)
		if r := bo.send(map[string]any{"op": "delete", "place_id": cove, "base_rev": rev, "made_at": at(50)}); r.Status != "rejected" {
			t.Errorf("non-creator delete = %+v", r)
		}
		// The creator may delete; based on the current rev, so no conflict.
		r := anna.send(map[string]any{"op": "delete", "place_id": cove, "base_rev": rev, "made_at": at(50)})
		if r.Status != "applied" {
			t.Fatalf("delete = %+v", r)
		}
		anon.do("GET", "/v1/places/"+cove, nil, 410, nil)
		var list fc
		anon.do("GET", "/v1/places?bbox=10,56,10.5,56.5&kind=anchorage", nil, 200, &list)
		if len(list.Features) != 0 {
			t.Errorf("deleted place listed: %v", list.ids())
		}
		// An offline edit made before the delete (and based on a pre-delete rev) loses.
		r = bo.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": rev, "made_at": at(45),
			"set": map[string]any{"attrs": map[string]any{"depth_min_m": 5}}})
		if r.Status != "rejected" {
			t.Errorf("older edit vs delete = %+v", r)
		}
		// One made after the delete brings the place back.
		r = bo.send(map[string]any{"op": "modify", "place_id": cove, "base_rev": rev, "made_at": at(55),
			"set": map[string]any{"attrs": map[string]any{"depth_min_m": 5}}})
		if r.Status != "applied" {
			t.Fatalf("newer edit vs delete = %+v", r)
		}
		anon.do("GET", "/v1/places/"+cove, nil, 200, nil)
	})

	t.Run("delete loses to a later improvement", func(t *testing.T) {
		r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "fuel", "geom": map[string]any{"lat": 56.3, "lon": 10.3}}})
		fuel := r.PlaceID
		// Bo improves it (made at 20), Anna deleted offline at 10 based on rev 1.
		bo.send(map[string]any{"op": "modify", "place_id": fuel, "base_rev": 1, "made_at": at(20),
			"set": map[string]any{"attrs": map[string]any{"diesel": true}}})
		r = anna.send(map[string]any{"op": "delete", "place_id": fuel, "base_rev": 1, "made_at": at(10)})
		if r.Status != "rejected" {
			t.Errorf("stale delete = %+v", r)
		}
	})

	t.Run("fuel prices say when they were set", func(t *testing.T) {
		r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "fuel", "geom": map[string]any{"lat": 56.31, "lon": 10.31},
			"attrs": map[string]any{"diesel": true, "diesel_price": 18.45, "currency": "NOK"}}})
		pump := r.PlaceID
		bo.send(map[string]any{"op": "modify", "place_id": pump, "base_rev": 1, "made_at": at(30),
			"set": map[string]any{"attrs": map[string]any{"petrol_price": 21.1}}})
		var res struct {
			Feature struct {
				Properties struct {
					AttrsSetAt map[string]time.Time `json:"attrs_set_at"`
				}
			}
		}
		anon.do("GET", "/v1/places/"+pump, nil, 200, &res)
		got := res.Feature.Properties.AttrsSetAt
		if len(got) != 2 || got["diesel_price"].Format(time.RFC3339) != at(0) || got["petrol_price"].Format(time.RFC3339) != at(30) {
			t.Errorf("attrs_set_at = %v", got)
		}
		// A removed price has no date either.
		anna.send(map[string]any{"op": "modify", "place_id": pump, "base_rev": 2, "made_at": at(40),
			"set": map[string]any{"attrs": map[string]any{"diesel_price": nil}}})
		res.Feature.Properties.AttrsSetAt = nil
		anon.do("GET", "/v1/places/"+pump, nil, 200, &res)
		if got := res.Feature.Properties.AttrsSetAt; len(got) != 1 || got["petrol_price"].IsZero() {
			t.Errorf("after removing diesel_price: attrs_set_at = %v", got)
		}
	})

	t.Run("history and change feed", func(t *testing.T) {
		var hist struct {
			Revisions []struct {
				Rev       int
				Changed   []string
				Changeset struct{ User string }
			}
		}
		anon.do("GET", "/v1/places/"+cove+"/history", nil, 200, &hist)
		if len(hist.Revisions) < 5 || hist.Revisions[0].Changeset.User != "bo" {
			t.Fatalf("history = %+v", hist)
		}
		var feed struct {
			Revisions []struct{ Seq int64 }
			NextSince int64 `json:"next_since"`
			More      bool
		}
		anon.do("GET", "/v1/changes?since=0&limit=3", nil, 200, &feed)
		if len(feed.Revisions) != 3 || !feed.More || feed.NextSince != feed.Revisions[2].Seq {
			t.Fatalf("feed page 1 = %+v", feed)
		}
		total := 3
		for feed.More {
			since := feed.NextSince
			anon.do("GET", fmt.Sprintf("/v1/changes?since=%d&limit=3", since), nil, 200, &feed)
			for _, r := range feed.Revisions {
				if r.Seq <= since {
					t.Fatalf("seq %d not after %d", r.Seq, since)
				}
			}
			total += len(feed.Revisions)
		}
		var want int
		pool.QueryRow(context.Background(), "SELECT count(*) FROM core.place_revision").Scan(&want)
		if total != want {
			t.Errorf("feed returned %d revisions, table has %d", total, want)
		}
	})

	t.Run("change feed has search records", func(t *testing.T) {
		var since int64
		pool.QueryRow(context.Background(), "SELECT max(seq) FROM core.place_revision").Scan(&since)
		// Takes over OSM node 7, with no name or position of its own ...
		r := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "fuel", "osm": map[string]any{"type": "node", "id": 7}}})
		pump := r.PlaceID
		// ... then lets go of it and gets its own position.
		anna.send(map[string]any{"op": "modify", "place_id": pump, "base_rev": 1, "made_at": at(1),
			"set": map[string]any{"osm": nil, "geom": map[string]any{"lat": 56.41, "lon": 10.41}}})
		type rec struct {
			ID, Name, Kind, Source, Status string
			OsmID                          string `json:"osm_id"`
			Lon, Lat                       float64
		}
		var feed struct {
			Revisions []struct {
				Rev      int
				Search   rec
				Released *rec
			}
		}
		anon.do("GET", fmt.Sprintf("/v1/changes?since=%d", since), nil, 200, &feed)
		if len(feed.Revisions) != 2 {
			t.Fatalf("feed = %+v", feed)
		}
		first, second := feed.Revisions[0], feed.Revisions[1]
		if s := first.Search; s.ID != pump || s.Name != "OSM Fuel" || s.Kind != "fuel" || s.Lat != 56.4 ||
			s.Lon != 10.4 || s.Source != "core" || s.Status != "active" || s.OsmID != "osm:n7" || first.Released != nil {
			t.Errorf("linked revision = %+v, released %+v", s, first.Released)
		}
		if s := second.Search; s.Name != "" || s.Lat != 56.41 || s.OsmID != "" {
			t.Errorf("unlinked revision = %+v", s)
		}
		if rel := second.Released; rel == nil || rel.ID != "osm:n7" || rel.Name != "OSM Fuel" || rel.Source != "osm" || rel.Lat != 56.4 {
			t.Errorf("released = %+v", second.Released)
		}
	})
}

func itoa(n int64) string { return fmt.Sprint(n) }

func jsonUnmarshal(t *testing.T, b []byte, out any) {
	t.Helper()
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
}

func newID() string { return uuid.NewString() }
