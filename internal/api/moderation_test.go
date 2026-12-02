package api

import (
	"strconv"
	"testing"
)

// batch posts several edits as one changeset.
func (c client) batch(edits ...map[string]any) (int64, []result) {
	c.t.Helper()
	for _, e := range edits {
		if _, ok := e["edit_id"]; !ok {
			e["edit_id"] = newID()
		}
	}
	var res struct {
		ChangesetID int64 `json:"changeset_id"`
		Results     []result
	}
	c.do("POST", "/v1/edits", map[string]any{"edits": edits}, 200, &res)
	return res.ChangesetID, res.Results
}

func TestModeration(t *testing.T) {
	h, pool := setupWrite(t)
	anna := newUser(t, h, "anna")
	vandal := newUser(t, h, "vandal")
	mod := newUser(t, h, "mod")
	trusted := newUser(t, h, "trust")
	pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'moderator' WHERE username = 'mod'")
	pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'trusted' WHERE username = 'trust'")
	anon := client{t: t, h: h}

	pier := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
		"kind": "marina", "name": "Pier", "geom": map[string]any{"lat": 56, "lon": 10}}}).PlaceID
	bay := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
		"kind": "anchorage", "name": "Bay", "geom": map[string]any{"lat": 56.1, "lon": 10.1}}}).PlaceID

	// One vandal changeset: renames both, adds a spam place.
	cs, res := vandal.batch(
		map[string]any{"op": "modify", "place_id": pier, "base_rev": 1, "made_at": at(10),
			"set": map[string]any{"name": "SPAM", "attrs": map[string]any{"description": "buy stuff"}}},
		map[string]any{"op": "modify", "place_id": bay, "base_rev": 1, "made_at": at(10),
			"set": map[string]any{"name": "SPAM"}},
		map[string]any{"op": "create", "made_at": at(10), "set": map[string]any{
			"kind": "marina", "name": "SPAM", "geom": map[string]any{"lat": 56.2, "lon": 10.2}}},
	)
	spam := res[2].PlaceID
	// Anna fixes the bay's name herself and adds vhf to the pier afterwards.
	anna.send(map[string]any{"op": "modify", "place_id": bay, "base_rev": 2, "made_at": at(20),
		"set": map[string]any{"name": "Bay (fixed)"}})
	anna.send(map[string]any{"op": "modify", "place_id": pier, "base_rev": 2, "made_at": at(20),
		"set": map[string]any{"attrs": map[string]any{"vhf": "16"}}})

	t.Run("revert changeset", func(t *testing.T) {
		vandal.do("POST", "/v1/changesets/"+strconv.FormatInt(cs, 10)+"/revert", nil, 403, nil)
		var out struct{ Results []result }
		mod.do("POST", "/v1/changesets/"+strconv.FormatInt(cs, 10)+"/revert", nil, 200, &out)
		if len(out.Results) != 3 {
			t.Fatalf("results = %+v", out.Results)
		}
		var d struct {
			Feature struct {
				Properties struct {
					Name  string
					Attrs map[string]any
				}
			}
		}
		anon.do("GET", "/v1/places/"+pier, nil, 200, &d)
		if d.Feature.Properties.Name != "Pier" || d.Feature.Properties.Attrs["description"] != nil ||
			d.Feature.Properties.Attrs["vhf"] != "16" {
			t.Errorf("pier = %+v", d.Feature.Properties)
		}
		anon.do("GET", "/v1/places/"+bay, nil, 200, &d)
		if d.Feature.Properties.Name != "Bay (fixed)" {
			t.Errorf("bay = %+v (anna's later fix must be kept)", d.Feature.Properties)
		}
		anon.do("GET", "/v1/places/"+spam, nil, 410, nil)
		var cset struct {
			Changeset struct{ User string }
			Revisions []map[string]any
		}
		anon.do("GET", "/v1/changesets/"+strconv.FormatInt(cs, 10), nil, 200, &cset)
		if cset.Changeset.User != "vandal" || len(cset.Revisions) != 3 {
			t.Errorf("changeset = %+v", cset)
		}
	})

	t.Run("revert place", func(t *testing.T) {
		anna.do("POST", "/v1/places/"+bay+"/revert", map[string]any{"to_rev": 1}, 403, nil)
		trusted.do("POST", "/v1/places/"+bay+"/revert", map[string]any{"to_rev": 99}, 400, nil)
		var r result
		trusted.do("POST", "/v1/places/"+bay+"/revert", map[string]any{"to_rev": 1}, 200, &r)
		if r.Status != "applied" {
			t.Fatalf("revert = %+v", r)
		}
		if name, _ := placeName(t, anon, bay); name != "Bay" {
			t.Errorf("name = %q", name)
		}
		var hist struct{ Revisions []map[string]any }
		anon.do("GET", "/v1/places/"+bay+"/history", nil, 200, &hist)
		if hist.Revisions[0]["reverts_rev"] != 1.0 {
			t.Errorf("latest revision = %v", hist.Revisions[0])
		}
	})

	t.Run("conflicts", func(t *testing.T) {
		_, rev := placeName(t, anon, pier)
		anna.send(map[string]any{"op": "modify", "place_id": pier, "base_rev": rev, "made_at": at(50),
			"set": map[string]any{"attrs": map[string]any{"vhf": "12"}}})
		r := vandal.send(map[string]any{"op": "modify", "place_id": pier, "base_rev": rev, "made_at": at(40),
			"set": map[string]any{"attrs": map[string]any{"vhf": "9"}}})
		if len(r.Conflicts) != 1 || r.Conflicts[0].Won {
			t.Fatalf("expected a lost conflict: %+v", r)
		}
		anna.do("GET", "/v1/conflicts", nil, 403, nil)
		var list struct {
			Conflicts []struct {
				ID    int64
				Field string
			}
		}
		mod.do("GET", "/v1/conflicts", nil, 200, &list)
		if len(list.Conflicts) != 1 || list.Conflicts[0].Field != "attrs.vhf" {
			t.Fatalf("conflicts = %+v", list)
		}
		id := strconv.FormatInt(list.Conflicts[0].ID, 10)
		mod.do("POST", "/v1/conflicts/"+id+"/resolve", map[string]any{"use": "loser"}, 200, nil)
		var d struct {
			Feature struct {
				Properties struct{ Attrs map[string]any }
			}
		}
		anon.do("GET", "/v1/places/"+pier, nil, 200, &d)
		if d.Feature.Properties.Attrs["vhf"] != "9" {
			t.Errorf("vhf = %v", d.Feature.Properties.Attrs["vhf"])
		}
		mod.do("GET", "/v1/conflicts", nil, 200, &list)
		if len(list.Conflicts) != 0 {
			t.Errorf("still open: %+v", list)
		}
		mod.do("POST", "/v1/conflicts/"+id+"/resolve", map[string]any{"use": "loser"}, 404, nil)
	})

	t.Run("block", func(t *testing.T) {
		anna.do("POST", "/v1/users/vandal/block", map[string]any{"blocked": true}, 403, nil)
		vandal.do("POST", "/v1/users/mod/block", map[string]any{"blocked": true}, 403, nil)
		mod.do("POST", "/v1/users/mod/block", map[string]any{"blocked": true}, 403, nil)
		mod.do("POST", "/v1/users/vandal/block", map[string]any{"blocked": true}, 200, nil)
		vandal.do("GET", "/v1/me", nil, 401, nil)
		anon.do("POST", "/v1/auth/token", map[string]any{"username": "vandal", "password": "correct horse battery", "client": "x"}, 401, nil)
		var cs struct{ Changesets []map[string]any }
		anon.do("GET", "/v1/users/vandal/changesets", nil, 200, &cs)
		if len(cs.Changesets) != 2 {
			t.Errorf("changesets = %v", cs.Changesets)
		}
	})

	t.Run("roles and user log", func(t *testing.T) {
		pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'admin' WHERE username = 'trust'")
		admin := trusted
		bo := newUser(t, h, "bo")
		mod2 := newUser(t, h, "mod2")
		pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'moderator' WHERE username = 'mod2'")

		anna.do("POST", "/v1/users/bo/role", map[string]any{"role": "trusted"}, 403, nil)
		mod.do("POST", "/v1/users/bo/role", map[string]any{"role": "moderator"}, 400, nil)
		admin.do("POST", "/v1/users/bo/role", map[string]any{"role": "admin"}, 400, nil)
		mod.do("POST", "/v1/users/mod2/role", map[string]any{"role": "contributor"}, 403, nil)
		admin.do("POST", "/v1/users/mod2/role", map[string]any{"role": "trusted"}, 403, nil)
		mod.do("POST", "/v1/users/mod/role", map[string]any{"role": "contributor"}, 403, nil)
		mod.do("POST", "/v1/users/bo/role", map[string]any{"role": "trusted", "reason": " good edits "}, 200, nil)
		mod.do("POST", "/v1/users/bo/role", map[string]any{"role": "trusted"}, 200, nil) // no change, not logged
		var me struct{ Role string }
		bo.do("GET", "/v1/me", nil, 200, &me)
		if me.Role != "trusted" {
			t.Errorf("bo is %q", me.Role)
		}
		admin.do("POST", "/v1/users/bo/role", map[string]any{"role": "contributor"}, 200, nil)
		mod2.do("POST", "/v1/users/bo/block", map[string]any{"blocked": true, "reason": "spam"}, 200, nil)
		mod2.do("POST", "/v1/users/bo/block", map[string]any{"blocked": true}, 200, nil) // no change
		mod.do("POST", "/v1/users/bo/block", map[string]any{"blocked": false}, 200, nil)

		anna.do("GET", "/v1/users/bo", nil, 403, nil)
		type entry struct {
			Action, By, Reason string
			OldRole            string `json:"old_role"`
			NewRole            string `json:"new_role"`
		}
		var info struct {
			Role string
			Log  []entry
		}
		mod.do("GET", "/v1/users/bo", nil, 200, &info)
		want := []entry{
			{Action: "unblock", By: "mod"},
			{Action: "block", By: "mod2", Reason: "spam"},
			{Action: "role", By: "trust", OldRole: "trusted", NewRole: "contributor"},
			{Action: "role", By: "mod", OldRole: "contributor", NewRole: "trusted", Reason: "good edits"},
		}
		if info.Role != "contributor" || len(info.Log) != len(want) {
			t.Fatalf("info = %+v", info)
		}
		for i := range want {
			if info.Log[i] != want[i] {
				t.Errorf("log[%d] = %+v, want %+v", i, info.Log[i], want[i])
			}
		}
	})
}
