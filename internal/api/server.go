// Package api is the HTTP API.
package api

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mivport/internal/edit"
	"mivport/internal/media"
)

const (
	Attribution = "© OpenStreetMap contributors (ODbL 1.0); © mivport contributors (ODbL 1.0)"
	License     = "ODbL-1.0"

	defaultLimit = 500
	maxLimit     = 5000
	maxRadiusM   = 100_000
)

//go:embed openapi.yaml
var openapiSpec []byte

type Server struct {
	db        *pgxpool.Pool
	log       *slog.Logger
	authLimit *ipLimiter
	mediaDir  string
	mediaURL  string
	exportDir string
	store     media.Store
}

type Options struct {
	MediaDir  string // photos are stored here and served at /media/
	MediaURL  string // public base URL of MediaDir in API responses
	ExportDir string // offline exports, served at /exports/
	// TrustProxy: the API runs behind a reverse proxy that sets
	// X-Forwarded-For; use its last entry as the client address.
	TrustProxy bool
}

func New(db *pgxpool.Pool, log *slog.Logger, opt Options) *Server {
	if opt.MediaURL == "" {
		opt.MediaURL = "/media"
	}
	return &Server{
		db: db, log: log,
		authLimit: newIPLimiter(20, 10*time.Minute, opt.TrustProxy),
		mediaDir:  opt.MediaDir,
		mediaURL:  opt.MediaURL,
		exportDir: opt.ExportDir,
		store:     media.FS{Dir: opt.MediaDir},
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", s.health)
	mux.HandleFunc("GET /v1/kinds", s.kinds)
	mux.HandleFunc("GET /v1/attrs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		writeJSON(w, http.StatusOK, map[string]any{"attrs": edit.Attrs()})
	})
	mux.HandleFunc("GET /v1/places", s.placesBBox)
	mux.HandleFunc("GET /v1/places/near", s.placesNear)
	mux.HandleFunc("GET /v1/places/{id}", s.place)
	mux.HandleFunc("GET /v1/places/{id}/history", s.history)
	mux.HandleFunc("GET /v1/changes", s.changes)
	mux.HandleFunc("GET /v1/osm/status", s.osmStatus)

	mux.HandleFunc("POST /v1/auth/register", s.register)
	mux.HandleFunc("POST /v1/auth/token", s.login)
	mux.HandleFunc("DELETE /v1/auth/token", s.requireUser(s.logout))
	mux.HandleFunc("GET /v1/me", s.requireUser(s.me))
	mux.HandleFunc("GET /v1/auth/tokens", s.requireUser(s.listTokens))
	mux.HandleFunc("POST /v1/auth/tokens", s.requireUser(s.createToken))
	mux.HandleFunc("DELETE /v1/auth/tokens/{id}", s.requireUser(s.revokeToken))
	mux.HandleFunc("POST /v1/auth/device", s.deviceStart)
	mux.HandleFunc("POST /v1/auth/device/token", s.deviceToken)
	mux.HandleFunc("GET /device", s.devicePageGet)
	mux.HandleFunc("POST /device", s.devicePagePost)
	mux.HandleFunc("POST /v1/edits", s.requireUser(s.edits))

	mux.HandleFunc("POST /v1/places/{id}/revert", s.requireUser(s.revertPlace))
	mux.HandleFunc("GET /v1/changesets/{id}", s.changeset)
	mux.HandleFunc("POST /v1/changesets/{id}/revert", s.requireUser(s.revertChangeset))
	mux.HandleFunc("GET /v1/users/{username}/changesets", s.userChangesets)
	mux.HandleFunc("POST /v1/users/{username}/block", s.requireUser(s.blockUser))
	mux.HandleFunc("POST /v1/users/{username}/role", s.requireUser(s.setUserRole))
	mux.HandleFunc("GET /v1/users/{username}", s.requireUser(s.userInfo))
	mux.HandleFunc("GET /v1/conflicts", s.requireUser(s.conflicts))
	mux.HandleFunc("POST /v1/conflicts/{id}/resolve", s.requireUser(s.resolveConflict))
	mux.HandleFunc("GET /v1/link-candidates", s.linkCandidates)
	mux.HandleFunc("POST /v1/link-candidates/{id}/decision", s.requireUser(s.decideCandidate))

	mux.HandleFunc("GET /v1/places/{id}/reviews", s.reviews)
	mux.HandleFunc("PUT /v1/places/{id}/review", s.requireUser(s.putReview))
	mux.HandleFunc("DELETE /v1/reviews/{id}", s.requireUser(s.removeOwn("review")))
	mux.HandleFunc("GET /v1/places/{id}/photos", s.photos)
	mux.HandleFunc("POST /v1/places/{id}/photos", s.requireUser(s.uploadPhoto))
	mux.HandleFunc("DELETE /v1/photos/{id}", s.requireUser(s.removePhoto))
	mux.HandleFunc("POST /v1/removal-requests", s.requireUser(s.requestRemoval))
	mux.HandleFunc("GET /v1/removal-requests", s.requireUser(s.removalRequests))
	mux.HandleFunc("POST /v1/removal-requests/{id}/decision", s.requireUser(s.decideRemoval))

	// Photos are immutable: a new upload gets a new id. Exports are
	// rebuilt in place; clients check manifest.json. In production a
	// reverse proxy or object storage can serve both instead.
	if s.mediaDir != "" {
		mux.Handle("GET /media/", staticFiles("/media/", s.mediaDir, func(string) string {
			return "public, max-age=31536000, immutable"
		}))
	}
	if s.exportDir != "" {
		mux.Handle("GET /exports/", staticFiles("/exports/", s.exportDir, func(path string) string {
			if strings.HasSuffix(path, "manifest.json") {
				return "no-cache"
			}
			return "public, max-age=300"
		}))
	}
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(openapiSpec)
	})
	return s.middleware(mux)
}

// staticFiles serves a directory without listings. Hidden files (the
// exporter's .build-* directory) are not served.
func staticFiles(prefix, dir string, cache func(path string) string) http.Handler {
	files := http.StripPrefix(prefix, http.FileServer(http.Dir(dir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") || strings.Contains(r.URL.Path, "/.") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", cache(r.URL.Path))
		files.ServeHTTP(w, r)
	})
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: 200}
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "err", v, "path", r.URL.Path)
				if !rw.wrote {
					writeError(rw, http.StatusInternalServerError, "internal error")
				}
			}
			s.log.Info("request", "method", r.Method, "path", r.URL.Path,
				"status", rw.status, "ms", time.Since(start).Milliseconds())
		}()
		// Open data: any web page may use the API. Tokens travel in the
		// Authorization header, never cookies, so this is safe.
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		next.ServeHTTP(rw, r.WithContext(ctx))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	w.status, w.wrote = code, true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type apiError struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{msg})
}

func (s *Server) dbError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		writeError(w, http.StatusServiceUnavailable, "query timed out")
		return
	}
	s.log.Error("db", "err", err, "path", r.URL.Path)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.db.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type kind struct {
	Name  string `json:"name"`
	Group string `json:"group"`
	Label string `json:"label"`
}

func (s *Server) kinds(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), "SELECT name, grp, label FROM core.kind ORDER BY sort")
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	ks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (kind, error) {
		var k kind
		err := row.Scan(&k.Name, &k.Group, &k.Label)
		return k, err
	})
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, http.StatusOK, map[string]any{"kinds": ks})
}

type osmStatus struct {
	ImportedAt    *time.Time      `json:"imported_at"`
	DataTimestamp *time.Time      `json:"data_timestamp"`
	Regions       *string         `json:"regions"`
	ShoreRadiiM   json.RawMessage `json:"shore_radii_m"` // kind -> metres
	FeatureCount  int             `json:"feature_count"`
}

func (s *Server) osmStatus(w http.ResponseWriter, r *http.Request) {
	var st osmStatus
	err := s.db.QueryRow(r.Context(), `SELECT imported_at, data_timestamp, regions, shore_radii_m, feature_count
		FROM osm.meta ORDER BY imported_at DESC LIMIT 1`).
		Scan(&st.ImportedAt, &st.DataTimestamp, &st.Regions, &st.ShoreRadiiM, &st.FeatureCount)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// featureCollection writes rows of jsonb Features as a FeatureCollection.
// The query must return limit+1 rows at most; the extra row only signals
// that the result was cut off.
func (s *Server) featureCollection(w http.ResponseWriter, r *http.Request, sql string, limit int, args ...any) {
	rows, err := s.db.Query(r.Context(), sql, args...)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	features, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (json.RawMessage, error) {
		var b []byte
		err := row.Scan(&b)
		return json.RawMessage(b), err
	})
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	truncated := len(features) > limit
	if truncated {
		features = features[:limit]
	}
	if features == nil {
		features = []json.RawMessage{}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"type":        "FeatureCollection",
		"features":    features,
		"truncated":   truncated,
		"attribution": Attribution,
		"license":     License,
	})
}

func (s *Server) placesBBox(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	boxes, err := parseBBox(q.Get("bbox"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kinds, limit, err := parseCommon(q)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Up to two boxes when the bbox crosses the antimeridian; with one box
	// the second is a copy of the first.
	if len(boxes) == 1 {
		boxes = append(boxes, boxes[0])
	}
	where := func(col string) string {
		return "(" + col + " && ST_MakeEnvelope($2, $3, $4, $5, 4326) OR " +
			col + " && ST_MakeEnvelope($6, $7, $8, $9, 4326))"
	}
	sql := listSQL(where, "", "h_sort, h_pid, h_otype, h_oid", limit+1)
	a, b := boxes[0], boxes[1]
	s.featureCollection(w, r, sql, limit, kinds, a[0], a[1], a[2], a[3], b[0], b[1], b[2], b[3])
}

func (s *Server) placesNear(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lat, err1 := strconv.ParseFloat(q.Get("lat"), 64)
	lon, err2 := strconv.ParseFloat(q.Get("lon"), 64)
	if err1 != nil || err2 != nil || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		writeError(w, http.StatusBadRequest, "lat and lon are required, in degrees")
		return
	}
	radius := 5000.0
	if v := q.Get("radius_m"); v != "" {
		radius, err1 = strconv.ParseFloat(v, 64)
		if err1 != nil || radius <= 0 || radius > maxRadiusM {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("radius_m must be between 0 and %d", maxRadiusM))
			return
		}
	}
	kinds, limit, err := parseCommon(q)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Box around the point (cheap, indexed), then the exact distance.
	dy := radius / 111320.0
	dx := radius / (111320.0 * math.Max(math.Cos(lat*math.Pi/180), 0.01))
	const pt = "ST_SetSRID(ST_MakePoint($2::float8, $3::float8), 4326)"
	where := func(col string) string {
		return fmt.Sprintf("%s && ST_Expand(%s, $5::float8, $6::float8) "+
			"AND ST_DWithin(%s::geography, %s::geography, $4::float8)", col, pt, col, pt)
	}
	dist := "ST_Distance({pt}::geography, " + pt + "::geography)"
	sql := listSQL(where, dist, "h_dist, h_sort", limit+1)
	s.featureCollection(w, r, sql, limit, kinds, lon, lat, radius, dx, dy)
}

func (s *Server) place(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePlaceID(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusBadRequest, "id must be a uuid or osm:n123 / osm:w123 / osm:r123")
		return
	}
	var b []byte
	var err error
	if id.core != nil {
		err = s.db.QueryRow(r.Context(), detailCoreSQL(), *id.core).Scan(&b)
	} else {
		err = s.db.QueryRow(r.Context(), detailOSMSQL(), id.osmType, id.osmID).Scan(&b)
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && b == nil) {
		writeError(w, http.StatusNotFound, "place not found")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	var f struct {
		Properties struct {
			Status string `json:"status"`
		} `json:"properties"`
	}
	json.Unmarshal(b, &f)
	status := http.StatusOK
	if f.Properties.Status == "deleted" {
		status = http.StatusGone
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, status, map[string]any{
		"feature":     json.RawMessage(b),
		"attribution": Attribution,
		"license":     License,
	})
}

// parseBBox parses "minlon,minlat,maxlon,maxlat". When minlon > maxlon the
// box crosses the antimeridian and is split in two.
func parseBBox(s string) ([][4]float64, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return nil, errors.New("bbox is required: minlon,minlat,maxlon,maxlat")
	}
	var v [4]float64
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, errors.New("bbox values must be numbers")
		}
		v[i] = f
	}
	minLon, minLat, maxLon, maxLat := v[0], v[1], v[2], v[3]
	if minLon < -180 || maxLon > 180 || minLon > 180 || maxLon < -180 {
		return nil, errors.New("bbox longitudes must be within -180..180")
	}
	if minLat < -90 || maxLat > 90 || minLat >= maxLat {
		return nil, errors.New("bbox latitudes must be within -90..90 and minlat < maxlat")
	}
	if minLon > maxLon {
		return [][4]float64{{minLon, minLat, 180, maxLat}, {-180, minLat, maxLon, maxLat}}, nil
	}
	if minLon == maxLon {
		return nil, errors.New("bbox has zero width")
	}
	return [][4]float64{v}, nil
}

// parseCommon reads kind=a,b and limit. A nil kinds slice means all kinds.
func parseCommon(q map[string][]string) ([]string, int, error) {
	var kinds []string
	for _, v := range q["kind"] {
		for _, k := range strings.Split(v, ",") {
			if k = strings.TrimSpace(k); k != "" {
				kinds = append(kinds, k)
			}
		}
	}
	limit := defaultLimit
	if v := first(q["limit"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxLimit {
			return nil, 0, fmt.Errorf("limit must be between 1 and %d", maxLimit)
		}
		limit = n
	}
	return kinds, limit, nil
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}
