package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"mivport/internal/testdb"
)

func TestParseBBox(t *testing.T) {
	cases := []struct {
		in    string
		boxes int
		ok    bool
	}{
		{"10,56,11,57", 1, true},
		{"179,-10,-179,10", 2, true}, // crosses the antimeridian
		{"10,57,11,56", 0, false},    // minlat > maxlat
		{"10,56,10,57", 0, false},    // zero width
		{"10,56,11", 0, false},
		{"a,b,c,d", 0, false},
		{"-181,0,0,1", 0, false},
		{"NaN,0,1,1", 0, false},
	}
	for _, c := range cases {
		boxes, err := parseBBox(c.in)
		if (err == nil) != c.ok || len(boxes) != c.boxes {
			t.Errorf("parseBBox(%q) = %v, %v", c.in, boxes, err)
		}
	}
}

func TestParsePlaceID(t *testing.T) {
	for _, s := range []string{"osm:n1", "osm:W22", "osm:r3", "6f1c2e2a-5b8e-4a59-9a63-0f6c1b1d2e3f"} {
		if _, ok := parsePlaceID(s); !ok {
			t.Errorf("parsePlaceID(%q) rejected", s)
		}
	}
	for _, s := range []string{"", "osm:", "osm:x1", "osm:n0", "osm:n-1", "osm:nabc", "123"} {
		if _, ok := parsePlaceID(s); ok {
			t.Errorf("parsePlaceID(%q) accepted", s)
		}
	}
}

type fc struct {
	Features []struct {
		ID       string          `json:"id"`
		Geometry json.RawMessage `json:"geometry"`
		Props    struct {
			Kind      string            `json:"kind"`
			Name      string            `json:"name"`
			Source    string            `json:"source"`
			Sources   map[string]string `json:"sources"`
			DistanceM *float64          `json:"distance_m"`
			OSM       *struct {
				Type     string            `json:"type"`
				ID       int64             `json:"id"`
				Tags     map[string]string `json:"tags"`
				Attrs    map[string]any    `json:"attrs"`
				Geometry json.RawMessage   `json:"geometry"`
			} `json:"osm"`
		} `json:"properties"`
	} `json:"features"`
	Truncated   bool   `json:"truncated"`
	Attribution string `json:"attribution"`
}

func (c fc) ids() []string {
	var out []string
	for _, f := range c.Features {
		out = append(out, f.ID)
	}
	return out
}

const (
	linkedPlace  = "11111111-1111-1111-1111-111111111111"
	ownPlace     = "22222222-2222-2222-2222-222222222222"
	deletedPlace = "33333333-3333-3333-3333-333333333333"
)

func setup(t *testing.T) http.Handler {
	t.Helper()
	pool := testdb.New(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
INSERT INTO osm.feature (osm_type, osm_id, kind, class, name, tags, geom, point) VALUES
  ('N', 1, 'toilets',   'shore',  NULL,          '{"amenity":"toilets"}', 'SRID=4326;POINT(10.001 56.0)', 'SRID=4326;POINT(10.001 56.0)'),
  ('N', 2, 'marina',    'marine', 'OSM Marina',  '{"leisure":"marina","name":"OSM Marina","website":"javascript:alert(1)","contact:website":"https://osm-marina.example/","wikidata":"Q42","image":"https://img.example/m.jpg"}', 'SRID=4326;POINT(10.0 56.0)', 'SRID=4326;POINT(10.0 56.0)'),
  ('W', 3, 'harbour',   'marine', 'Linked Havn', '{"harbour":"yes","name":"Linked Havn","vhf":"16","description":"Quiet","fee":"yes"}',
     'SRID=4326;POLYGON((10.1 56.1,10.11 56.1,10.11 56.11,10.1 56.11,10.1 56.1))', 'SRID=4326;POINT(10.105 56.105)'),
  ('N', 4, 'anchorage', 'marine', 'East',        '{"seamark:type":"anchorage"}', 'SRID=4326;POINT(179.5 0)', 'SRID=4326;POINT(179.5 0)'),
  ('N', 5, 'anchorage', 'marine', 'West',        '{"seamark:type":"anchorage"}', 'SRID=4326;POINT(-179.5 0)', 'SRID=4326;POINT(-179.5 0)');

INSERT INTO core.app_user (id, username) VALUES ('00000000-0000-0000-0000-000000000001', 'tester');
INSERT INTO core.changeset (user_id) VALUES ('00000000-0000-0000-0000-000000000001');

INSERT INTO core.place (id, kind, name, geom, attrs, status, rev) VALUES
  ('`+linkedPlace+`', 'marina', NULL, NULL, '{"vhf":"12"}', 'active', 1),
  ('`+ownPlace+`', 'anchorage', 'Our Cove', 'SRID=4326;POINT(10.002 56.0)', '{}', 'active', 1),
  ('`+deletedPlace+`', 'fuel', 'Gone Fuel', 'SRID=4326;POINT(10.003 56.0)', '{}', 'deleted', 2);
INSERT INTO link.place_osm (place_id, osm_type, osm_id) VALUES ('`+linkedPlace+`', 'W', 3);
`)
	if err != nil {
		t.Fatal(err)
	}
	return New(pool, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{MediaDir: t.TempDir()}).Handler()
}

func get(t *testing.T, h http.Handler, path string, wantStatus int, out any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != wantStatus {
		t.Fatalf("GET %s: status %d, want %d: %s", path, rec.Code, wantStatus, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("GET %s: %v: %s", path, err, rec.Body)
		}
	}
}

func TestAPI(t *testing.T) {
	if os.Getenv(testdb.EnvURL) == "" {
		t.Skip(testdb.EnvURL + " not set")
	}
	h := setup(t)

	t.Run("bbox merges and orders by kind", func(t *testing.T) {
		var res fc
		get(t, h, "/v1/places?bbox=9.9,55.9,10.2,56.2", 200, &res)
		got := strings.Join(res.ids(), " ")
		// marinas first (core linked one by uuid, then osm), anchorage, toilets.
		// The OSM harbour W3 is not listed on its own: the core place links it.
		want := linkedPlace + " osm:n2 " + ownPlace + " osm:n1"
		if got != want {
			t.Fatalf("ids = %s\nwant  %s", got, want)
		}
		if !strings.Contains(res.Attribution, "OpenStreetMap") {
			t.Errorf("attribution missing: %q", res.Attribution)
		}
		linked := res.Features[0].Props
		if linked.Source != "core" || linked.Name != "Linked Havn" ||
			linked.Sources["name"] != "osm" || linked.Sources["geometry"] != "osm" {
			t.Errorf("linked place props = %+v", linked)
		}
		if linked.OSM == nil || linked.OSM.Type != "way" || linked.OSM.ID != 3 || linked.OSM.Tags["harbour"] != "yes" {
			t.Errorf("linked osm = %+v", linked.OSM)
		}
		if linked.OSM.Geometry != nil {
			t.Errorf("list should not carry full osm geometry")
		}
		// OSM tags read into our attr keys; our own vhf stays in attrs.
		if a := linked.OSM.Attrs; a["vhf"] != "16" || a["description"] != "Quiet" || a["fee"] != true || len(a) != 3 {
			t.Errorf("linked osm.attrs = %v", a)
		}
		osmOnly := res.Features[1].Props.OSM
		if a := osmOnly.Attrs; a["website"] != "https://osm-marina.example/" || a["image"] != "https://img.example/m.jpg" ||
			a["wikidata"] != "https://www.wikidata.org/wiki/Q42" || len(a) != 3 {
			t.Errorf("osm:n2 osm.attrs = %v", a)
		}
		if a := res.Features[3].Props.OSM.Attrs; a != nil {
			t.Errorf("osm:n1 has nothing to read, osm.attrs = %v", a)
		}
		own := res.Features[2].Props
		if own.Sources["name"] != "core" || own.Sources["geometry"] != "core" || own.OSM != nil {
			t.Errorf("own place props = %+v", own)
		}
	})

	t.Run("kind filter and limit", func(t *testing.T) {
		var res fc
		get(t, h, "/v1/places?bbox=9.9,55.9,10.2,56.2&kind=anchorage,toilets", 200, &res)
		if got := strings.Join(res.ids(), " "); got != ownPlace+" osm:n1" {
			t.Errorf("ids = %s", got)
		}
		get(t, h, "/v1/places?bbox=9.9,55.9,10.2,56.2&limit=2", 200, &res)
		if len(res.Features) != 2 || !res.Truncated {
			t.Errorf("limit: %d features, truncated=%v", len(res.Features), res.Truncated)
		}
	})

	t.Run("antimeridian", func(t *testing.T) {
		var res fc
		get(t, h, "/v1/places?bbox=179,-1,-179,1", 200, &res)
		if got := strings.Join(res.ids(), " "); got != "osm:n4 osm:n5" {
			t.Errorf("ids = %s", got)
		}
	})

	t.Run("near sorts by distance", func(t *testing.T) {
		var res fc
		get(t, h, "/v1/places/near?lat=56.0&lon=10.0&radius_m=500", 200, &res)
		if got := strings.Join(res.ids(), " "); got != "osm:n2 osm:n1 "+ownPlace {
			t.Errorf("ids = %s", got)
		}
		for _, f := range res.Features {
			if f.Props.DistanceM == nil {
				t.Errorf("%s has no distance_m", f.ID)
			}
		}
		if d := *res.Features[1].Props.DistanceM; d < 55 || d > 70 {
			t.Errorf("distance to osm:n1 = %v m, want ~62", d)
		}
	})

	t.Run("detail", func(t *testing.T) {
		var res struct {
			Feature struct {
				ID    string `json:"id"`
				Props struct {
					Status string `json:"status"`
					OSM    struct {
						Geometry struct {
							Type string `json:"type"`
						} `json:"geometry"`
					} `json:"osm"`
				} `json:"properties"`
			} `json:"feature"`
		}
		// Asking for the OSM element returns the core place linking it.
		get(t, h, "/v1/places/osm:w3", 200, &res)
		if res.Feature.ID != linkedPlace || res.Feature.Props.OSM.Geometry.Type != "Polygon" {
			t.Errorf("osm:w3 = %+v", res.Feature)
		}
		get(t, h, "/v1/places/osm:n2", 200, &res)
		if res.Feature.ID != "osm:n2" {
			t.Errorf("osm:n2 = %+v", res.Feature)
		}
		get(t, h, "/v1/places/"+deletedPlace, 410, &res)
		if res.Feature.Props.Status != "deleted" {
			t.Errorf("deleted place status = %q", res.Feature.Props.Status)
		}
		get(t, h, "/v1/places/osm:n999", 404, nil)
		get(t, h, "/v1/places/44444444-4444-4444-4444-444444444444", 404, nil)
		get(t, h, "/v1/places/nope", 400, nil)
	})

	t.Run("bad params", func(t *testing.T) {
		get(t, h, "/v1/places", 400, nil)
		get(t, h, "/v1/places?bbox=1,2,3,4&limit=0", 400, nil)
		get(t, h, "/v1/places/near?lat=91&lon=0", 400, nil)
		get(t, h, "/v1/places/near?lat=1&lon=0&radius_m=1e9", 400, nil)
	})

	t.Run("kinds and status", func(t *testing.T) {
		var kinds struct {
			Kinds []struct{ Name string } `json:"kinds"`
		}
		get(t, h, "/v1/kinds", 200, &kinds)
		if len(kinds.Kinds) < 10 || kinds.Kinds[0].Name != "marina" {
			t.Errorf("kinds = %+v", kinds)
		}
		var attrs struct {
			Attrs []struct {
				Key, Type string
				Sectors   []string
			}
		}
		get(t, h, "/v1/attrs", 200, &attrs)
		found := false
		for _, a := range attrs.Attrs {
			if a.Key == "protection" && a.Type == "wind_grade" && len(a.Sectors) == 8 {
				found = true
			}
		}
		if !found {
			t.Errorf("attrs = %+v", attrs)
		}
		get(t, h, "/v1/osm/status", 200, nil)
		get(t, h, "/openapi.yaml", 200, nil)
	})
}
