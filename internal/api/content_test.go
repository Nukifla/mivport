package api

import (
	"bytes"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

// photoFiles is an upload of a 1600x800 photo, as a client makes it.
func photoFiles(t *testing.T) map[string][]byte {
	files := map[string][]byte{}
	for size, r := range map[string]image.Rectangle{
		"view": image.Rect(0, 0, 1600, 800), "thumb": image.Rect(0, 0, 320, 160),
	} {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, image.NewGray(r), nil); err != nil {
			t.Fatal(err)
		}
		files[size] = buf.Bytes()
	}
	return files
}

func (c client) upload(path string, files map[string][]byte, caption string, wantStatus int, out any, fields ...string) {
	c.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for size, data := range files {
		fw, _ := mw.CreateFormFile(size, size+".jpg")
		fw.Write(data)
	}
	mw.WriteField("caption", caption)
	for i := 0; i+1 < len(fields); i += 2 {
		mw.WriteField(fields[i], fields[i+1])
	}
	mw.Close()
	req := httptest.NewRequest("POST", path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	if rec.Code != wantStatus {
		c.t.Fatalf("upload: status %d, want %d: %s", rec.Code, wantStatus, rec.Body)
	}
	if out != nil {
		jsonUnmarshal(c.t, rec.Body.Bytes(), out)
	}
}

func TestContent(t *testing.T) {
	h, pool := setupWrite(t)
	anna := newUser(t, h, "anna")
	bo := newUser(t, h, "bo")
	mod := newUser(t, h, "mod")
	pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'moderator' WHERE username = 'mod'")
	admin := newUser(t, h, "admin")
	pool.Exec(t.Context(), "UPDATE core.app_user SET role = 'admin' WHERE username = 'admin'")
	anon := client{t: t, h: h}

	t.Run("review on an unlinked OSM element links it", func(t *testing.T) {
		var list struct{ Reviews []map[string]any }
		anon.do("GET", "/v1/places/osm:w3/reviews", nil, 200, &list)
		if len(list.Reviews) != 0 {
			t.Fatalf("reviews = %v", list.Reviews)
		}
		anna.do("PUT", "/v1/places/osm:w3/review", map[string]any{"stars": 4, "body": "Nice", "visited_on": "2026-07-01"}, 200, nil)
		anna.do("PUT", "/v1/places/osm:w3/review", map[string]any{"stars": 5, "body": "Even nicer"}, 200, nil)
		anon.do("GET", "/v1/places/osm:w3/reviews", nil, 200, &list)
		if len(list.Reviews) != 1 || list.Reviews[0]["stars"] != 5.0 || list.Reviews[0]["user"] != "anna" {
			t.Fatalf("reviews = %v", list.Reviews)
		}
		var detail struct {
			Feature struct{ Properties struct{ Source string } }
		}
		anon.do("GET", "/v1/places/osm:w3", nil, 200, &detail)
		if detail.Feature.Properties.Source != "core" {
			t.Errorf("osm:w3 not linked to a core place")
		}
		anna.do("PUT", "/v1/places/osm:w3/review", map[string]any{"stars": 6}, 400, nil)
		anna.do("PUT", "/v1/places/osm:n12345/review", map[string]any{"stars": 3}, 404, nil)
	})

	t.Run("removal: own, others, moderator", func(t *testing.T) {
		var list struct{ Reviews []struct{ ID string } }
		anon.do("GET", "/v1/places/osm:w3/reviews", nil, 200, &list)
		rid := list.Reviews[0].ID
		bo.do("DELETE", "/v1/reviews/"+rid, nil, 404, nil) // not his
		var req struct{ ID int64 }
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "review", "target_id": rid, "reason": "spam"}, 201, &req)
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "review", "target_id": rid, "reason": "spam"}, 409, nil)
		bo.do("GET", "/v1/removal-requests", nil, 403, nil)
		var open struct{ Requests []map[string]any }
		mod.do("GET", "/v1/removal-requests", nil, 200, &open)
		if len(open.Requests) != 1 {
			t.Fatalf("open = %v", open)
		}
		mod.do("POST", "/v1/removal-requests/"+itoa(req.ID)+"/decision", map[string]any{"accept": true}, 200, nil)
		anon.do("GET", "/v1/places/osm:w3/reviews", nil, 200, &list)
		if len(list.Reviews) != 0 {
			t.Errorf("review not removed")
		}
		// Anna can write a new one; and remove it herself.
		var rv struct{ ID string }
		anna.do("PUT", "/v1/places/osm:w3/review", map[string]any{"stars": 2}, 200, &rv)
		anna.do("DELETE", "/v1/reviews/"+rv.ID, nil, 204, nil)
		// A moderator removing a review directly closes the requests for it.
		anna.do("PUT", "/v1/places/osm:w3/review", map[string]any{"stars": 1}, 200, &rv)
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "review", "target_id": rv.ID, "reason": "rude"}, 201, nil)
		mod.do("DELETE", "/v1/reviews/"+rv.ID, nil, 204, nil)
		mod.do("GET", "/v1/removal-requests", nil, 200, &open)
		if len(open.Requests) != 0 {
			t.Errorf("still open after removing the review: %v", open.Requests)
		}
	})

	t.Run("photos", func(t *testing.T) {
		photo := photoFiles(t)
		var p struct {
			ID      string
			PlaceID string `json:"place_id"`
			License string
			Width   int
			URLs    map[string]string
			TakenAt string `json:"taken_at"`
			Geom    struct{ Lat, Lon float64 }
		}
		bo.upload("/v1/places/osm:w3/photos", photo, "From the pier", 201, &p,
			"taken_at", "2026-07-01T12:00:00Z", "lat", "56.1", "lon", "10.1")
		if p.License != "CC-BY-SA-4.0" || p.Width != 1600 || p.Geom.Lat != 56.1 || p.TakenAt[:10] != "2026-07-01" || p.URLs["thumb"] != "/media/photos/"+p.ID+"/thumb.jpg" {
			t.Fatalf("photo = %+v", p)
		}
		bo.upload("/v1/places/osm:w3/photos", photo, "", 409, nil)

		// Any photo of the place can be its banner; no other id.
		var place struct {
			Feature struct{ Properties struct{ Rev int } }
		}
		anon.do("GET", "/v1/places/"+p.PlaceID, nil, 200, &place)
		banner := func(id string) result {
			return anna.send(map[string]any{"op": "modify", "place_id": p.PlaceID, "made_at": at(5),
				"base_rev": place.Feature.Properties.Rev, "set": map[string]any{"attrs": map[string]any{"banner_photo": id}}})
		}
		if r := banner(newID()); r.Status != "rejected" {
			t.Errorf("banner of a photo not on the place: %+v", r)
		}
		if r := banner("x"); r.Status != "rejected" {
			t.Errorf("banner of a non-id: %+v", r)
		}
		if r := banner(p.ID); r.Status != "applied" {
			t.Errorf("banner: %+v", r)
		}
		bo.upload("/v1/places/osm:w3/photos", photo, "", 400, nil, "license", "CC0-1.0") // no choice
		anon.do("GET", p.URLs["thumb"], nil, 200, nil)
		anon.do("GET", "/media/photos/", nil, 404, nil)
		bo.upload("/v1/places/osm:w3/photos", map[string][]byte{"view": []byte("nope")}, "", 400, nil)
		bo.upload("/v1/places/osm:w3/photos", photoFiles(t), "", 400, nil, "lat", "56") // lat without lon
		var list struct {
			Photos  []map[string]any
			License *string
		}
		anon.do("GET", "/v1/places/osm:w3/photos", nil, 200, &list)
		if len(list.Photos) != 1 || list.License != nil {
			t.Fatalf("photos = %v, list license %v", list.Photos, list.License)
		}
		if ph := list.Photos[0]; ph["attribution"] != "© bo, CC BY-SA 4.0" ||
			ph["license_url"] != "https://creativecommons.org/licenses/by-sa/4.0/" {
			t.Errorf("photo credit = %v / %v", ph["attribution"], ph["license_url"])
		}
		anna.do("DELETE", "/v1/photos/"+p.ID, nil, 404, nil)
		mod.do("DELETE", "/v1/photos/"+p.ID, nil, 404, nil) // moderators cannot
		bo.do("DELETE", "/v1/photos/"+p.ID, nil, 204, nil)
		anon.do("GET", p.URLs["thumb"], nil, 404, nil) // files are gone
		anon.do("GET", "/v1/places/osm:w3/photos", nil, 200, &list)
		if len(list.Photos) != 0 {
			t.Errorf("photos after delete = %v", list.Photos)
		}
		var purge int
		pool.QueryRow(t.Context(), "SELECT count(*) FROM core.photo_purge").Scan(&purge)
		if purge != 0 {
			t.Errorf("photo_purge left %d rows", purge)
		}
		bo.do("DELETE", "/v1/photos/"+p.ID, nil, 404, nil)

		// The same photo can be uploaded again; a removal request is
		// accepted only by an admin, which deletes it for good.
		bo.upload("/v1/places/osm:w3/photos", photo, "", 201, &p)
		var req struct{ ID int64 }
		anna.do("POST", "/v1/removal-requests", map[string]any{"target_type": "photo", "target_id": p.ID, "reason": "not this place"}, 201, &req)
		mod.do("POST", "/v1/removal-requests/"+itoa(req.ID)+"/decision", map[string]any{"accept": true}, 403, nil)
		admin.do("POST", "/v1/removal-requests/"+itoa(req.ID)+"/decision", map[string]any{"accept": true}, 200, nil)
		anon.do("GET", p.URLs["thumb"], nil, 404, nil)
		admin.do("DELETE", "/v1/photos/"+p.ID, nil, 404, nil)
		anna.do("POST", "/v1/removal-requests", map[string]any{"target_type": "photo", "target_id": p.ID, "reason": "x"}, 404, nil)

		// An admin may delete anyone's photo directly.
		bo.upload("/v1/places/osm:w3/photos", photo, "", 201, &p)
		admin.do("DELETE", "/v1/photos/"+p.ID, nil, 204, nil)
		anon.do("GET", p.URLs["thumb"], nil, 404, nil)
	})

	t.Run("place removal", func(t *testing.T) {
		place := anna.send(map[string]any{"op": "create", "made_at": at(0), "set": map[string]any{
			"kind": "anchorage", "name": "Not here", "geom": map[string]any{"lat": 56, "lon": 10}}}).PlaceID
		ask := func(c client, status int) int64 {
			var req struct{ ID int64 }
			c.do("POST", "/v1/removal-requests", map[string]any{"target_type": "place", "target_id": place, "reason": "does not exist"}, status, &req)
			return req.ID
		}
		r1 := ask(bo, 201)
		mod.do("POST", "/v1/removal-requests/"+itoa(r1)+"/decision", map[string]any{"accept": false}, 200, nil)
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "place", "target_id": place, "reason": " "}, 400, nil)
		var noReason struct{ ID int64 }
		mod.do("POST", "/v1/removal-requests", map[string]any{"target_type": "place", "target_id": place}, 201, &noReason)
		mod.do("POST", "/v1/removal-requests/"+itoa(noReason.ID)+"/decision", map[string]any{"accept": false}, 200, nil)
		r2 := ask(bo, 201) // a rejected request does not block a new one
		ask(admin, 201)
		mod.do("POST", "/v1/removal-requests/"+itoa(r2)+"/decision", map[string]any{"accept": true}, 200, nil)

		var detail struct {
			Feature struct{ Properties struct{ Status string } }
		}
		anon.do("GET", "/v1/places/"+place, nil, 410, &detail)
		if detail.Feature.Properties.Status != "deleted" {
			t.Errorf("status = %q", detail.Feature.Properties.Status)
		}
		var hist struct{ Revisions []map[string]any }
		anon.do("GET", "/v1/places/"+place+"/history", nil, 200, &hist)
		if len(hist.Revisions) != 2 {
			t.Errorf("history = %v", hist.Revisions)
		}
		var open struct{ Requests []map[string]any }
		mod.do("GET", "/v1/removal-requests", nil, 200, &open)
		if len(open.Requests) != 0 {
			t.Errorf("still open: %v", open.Requests)
		}
		ask(anna, 404) // a deleted place cannot be asked for again
	})

	t.Run("OSM place removal hides the OSM element", func(t *testing.T) {
		var req struct {
			ID       int64
			TargetID string `json:"target_id"`
		}
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "place", "target_id": "osm:n7", "reason": "closed"}, 201, &req)
		bo.do("POST", "/v1/removal-requests", map[string]any{"target_type": "place", "target_id": "osm:n99", "reason": "x"}, 404, nil)
		mod.do("POST", "/v1/removal-requests/"+itoa(req.ID)+"/decision", map[string]any{"accept": true}, 200, nil)

		anon.do("GET", "/v1/places/osm:n7", nil, 410, nil)
		anon.do("GET", "/v1/places/"+req.TargetID, nil, 410, nil)
		var near struct{ Features []struct{ ID string } }
		anon.do("GET", "/v1/places/near?lat=56.4&lon=10.4&radius_m=1000", nil, 200, &near)
		if len(near.Features) != 0 {
			t.Errorf("still listed: %v", near.Features)
		}
	})
}
