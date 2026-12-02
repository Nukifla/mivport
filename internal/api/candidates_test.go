package api

import (
	"strconv"
	"testing"
)

func TestLinkCandidates(t *testing.T) {
	h, pool := setupWrite(t)
	anna := newUser(t, h, "anna")
	trusted := newUser(t, h, "trust")
	pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'trusted' WHERE username = 'trust'")
	anon := client{t: t, h: h}

	// Our marina ~110 m from OSM harbour w3 (harbour kinds match each other),
	// our fuel ~110 m from OSM fuel n7 (fuel matches within 100 m only),
	// our anchorage far from anything.
	marina := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
		"kind": "marina", "name": "Our Havn", "geom": map[string]any{"lat": 56.101, "lon": 10.1}}}).PlaceID
	anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
		"kind": "fuel", "geom": map[string]any{"lat": 56.401, "lon": 10.4}}})
	anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
		"kind": "anchorage", "geom": map[string]any{"lat": 57, "lon": 11}}})
	// OSM later gets a second element right on top of the marina: a cafe
	// (no match, other kind) and a marina node.
	if _, err := pool.Exec(t.Context(), `
INSERT INTO osm.feature (osm_type, osm_id, kind, class, name, tags, geom, point) VALUES
  ('N', 20, 'cafe', 'shore', NULL, '{}', 'SRID=4326;POINT(10.1 56.101)', 'SRID=4326;POINT(10.1 56.101)'),
  ('N', 21, 'marina', 'marine', 'Havn', '{}', 'SRID=4326;POINT(10.1001 56.101)', 'SRID=4326;POINT(10.1001 56.101)')`); err != nil {
		t.Fatal(err)
	}

	find := func() int {
		var n int
		if err := pool.QueryRow(t.Context(), "SELECT link.find_candidates()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	type cand struct {
		ID         int64
		Status     string
		DistanceM  float64 `json:"distance_m"`
		Place, OSM struct{ ID, Kind string }
	}
	list := func(status string) []cand {
		var out struct{ Candidates []cand }
		anon.do("GET", "/v1/link-candidates?status="+status, nil, 200, &out)
		return out.Candidates
	}

	if n := find(); n != 2 {
		t.Fatalf("open candidates = %d, want 2 (marina with w3 and n21)", n)
	}
	open := list("open")
	byOSM := map[string]cand{}
	for _, c := range open {
		if c.Place.ID != marina {
			t.Errorf("candidate for the wrong place: %+v", c)
		}
		byOSM[c.OSM.ID] = c
	}
	if c := byOSM["osm:w3"]; c.DistanceM < 100 || c.DistanceM > 120 {
		t.Errorf("w3 candidate = %+v, want ~111 m", c)
	}
	if find() != 2 {
		t.Error("a second run must not add the same pairs again")
	}

	path := func(c cand) string { return "/v1/link-candidates/" + strconv.FormatInt(c.ID, 10) + "/decision" }
	t.Run("dismiss", func(t *testing.T) {
		anna.do("POST", path(byOSM["osm:w3"]), map[string]any{"link": false}, 403, nil)
		trusted.do("POST", path(byOSM["osm:w3"]), map[string]any{}, 400, nil)
		trusted.do("POST", path(byOSM["osm:w3"]), map[string]any{"link": false}, 200, nil)
		trusted.do("POST", path(byOSM["osm:w3"]), map[string]any{"link": false}, 404, nil)
		if find() != 1 || len(list("dismissed")) != 1 {
			t.Error("a dismissed pair must stay dismissed")
		}
	})

	t.Run("link", func(t *testing.T) {
		trusted.do("POST", path(byOSM["osm:n21"]), map[string]any{"link": true}, 200, nil)
		var near struct {
			Features []struct{ ID string }
		}
		anon.do("GET", "/v1/places/near?lat=56.101&lon=10.1&radius_m=50", nil, 200, &near)
		for _, f := range near.Features {
			if f.ID == "osm:n21" {
				t.Error("the linked OSM marina must be hidden behind our place")
			}
		}
		var hist struct {
			Revisions []struct {
				Rev int
				OSM *struct{ Type string } `json:"osm"`
			}
		}
		anon.do("GET", "/v1/places/"+marina+"/history", nil, 200, &hist)
		last := hist.Revisions[0] // newest first
		if last.OSM == nil || last.OSM.Type != "node" {
			t.Errorf("history = %+v, want a revision with the link", hist.Revisions)
		}
		if len(list("open")) != 0 || find() != 0 {
			t.Error("nothing is open once the place is linked")
		}
	})

	t.Run("stale", func(t *testing.T) {
		// A pair whose place someone linked by hand meanwhile.
		bay := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "fuel", "geom": map[string]any{"lat": 56.4003, "lon": 10.4}}}).PlaceID
		find()
		open := list("open")
		if len(open) != 1 || open[0].Place.ID != bay {
			t.Fatalf("open = %+v", open)
		}
		var res struct {
			Feature struct{ Properties struct{ Rev int } }
		}
		anon.do("GET", "/v1/places/"+bay, nil, 200, &res)
		anna.send(map[string]any{"op": "modify", "place_id": bay, "base_rev": res.Feature.Properties.Rev,
			"made_at": at(5), "set": map[string]any{"osm": map[string]any{"type": "node", "id": 7}}})
		if len(list("open")) != 0 {
			t.Error("a pair linked by hand must not be listed")
		}
		trusted.do("POST", path(open[0]), map[string]any{"link": true}, 409, nil)
	})
}
