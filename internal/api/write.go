package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mivport/internal/auth"
	"mivport/internal/edit"
)

const (
	maxBodyBytes   = 2 << 20
	maxEditsPerReq = 500
)

// Hourly edit limits per role. -1 = unlimited.
var editLimits = map[string]struct{ edits, deletes int }{
	"contributor": {1000, 50},
	"trusted":     {10000, 1000},
	"moderator":   {-1, -1},
	"admin":       {-1, -1},
}

type ctxKey int

const userKey ctxKey = 0

func userFrom(r *http.Request) auth.User {
	u, _ := r.Context().Value(userKey).(auth.User)
	return u
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

// requireUser wraps handlers that need a logged-in user.
func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		u, err := auth.FromToken(r.Context(), s.db, tok)
		if errors.Is(err, auth.ErrInvalid) {
			writeError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userKey, u)))
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// ---- rate limiting of login/register by client address ----

type ipLimiter struct {
	mu         sync.Mutex
	hits       map[string][]time.Time
	max        int
	window     time.Duration
	trustProxy bool
}

func newIPLimiter(max int, window time.Duration, trustProxy bool) *ipLimiter {
	return &ipLimiter{hits: map[string][]time.Time{}, max: max, window: window, trustProxy: trustProxy}
}

// clientIP is the connecting address, or with a trusted proxy the last
// X-Forwarded-For entry (the one our proxy appended; earlier ones can be forged).
func (l *ipLimiter) clientIP(r *http.Request) string {
	if l.trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

func (l *ipLimiter) allow(r *http.Request) bool {
	ip := l.clientIP(r)
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 10000 { // forget everyone rather than grow without bound
		l.hits = map[string][]time.Time{}
	}
	kept := l.hits[ip][:0]
	for _, t := range l.hits[ip] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[ip] = kept
		return false
	}
	l.hits[ip] = append(kept, now)
	return true
}

// ---- accounts ----

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{2,40}$`)

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.authLimit.allow(r) {
		writeError(w, http.StatusTooManyRequests, "too many attempts, try again later")
		return
	}
	var req struct {
		Username string  `json:"username"`
		Password string  `json:"password"`
		Email    *string `json:"email"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if !usernameRe.MatchString(req.Username) {
		writeError(w, http.StatusBadRequest, "username: 2-40 letters, digits, _ . -")
		return
	}
	if n := len([]rune(req.Password)); n < 10 || n > 200 {
		writeError(w, http.StatusBadRequest, "password: 10-200 characters")
		return
	}
	if req.Email != nil && (!strings.Contains(*req.Email, "@") || len(*req.Email) > 200) {
		writeError(w, http.StatusBadRequest, "email is not valid")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	var u auth.User
	err = s.db.QueryRow(r.Context(), `INSERT INTO core.app_user (username, email, password_hash)
		VALUES ($1, $2, $3) RETURNING id, username, role`, req.Username, req.Email, hash).
		Scan(&u.ID, &u.Username, &u.Role)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeError(w, http.StatusConflict, "username or email already taken")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, u)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.authLimit.allow(r) {
		writeError(w, http.StatusTooManyRequests, "too many attempts, try again later")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Client   string `json:"client"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Client == "" || len(req.Client) > 100 {
		writeError(w, http.StatusBadRequest, "client is required (the app's name, up to 100 characters)")
		return
	}
	tok, exp, err := auth.Login(r.Context(), s.db, req.Username, req.Password, req.Client)
	if errors.Is(err, auth.ErrInvalid) {
		writeError(w, http.StatusUnauthorized, "wrong username or password")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_at": exp})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := auth.RevokeToken(r.Context(), s.db, bearer(r)); err != nil {
		s.dbError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, userFrom(r))
}

// ---- edits ----

type editBatch struct {
	Client  string      `json:"client"`
	Comment string      `json:"comment"`
	Edits   []edit.Edit `json:"edits"`
}

// edits applies a batch of edits in order. Each edit succeeds or is
// rejected on its own; the whole batch shares one changeset.
func (s *Server) edits(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var req editBatch
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.Edits) == 0 || len(req.Edits) > maxEditsPerReq {
		writeError(w, http.StatusBadRequest, "edits: 1 to "+strconv.Itoa(maxEditsPerReq)+" per request")
		return
	}
	if len(req.Client) > 100 || len(req.Comment) > 1000 {
		writeError(w, http.StatusBadRequest, "client or comment too long")
		return
	}

	limit := editLimits[user.Role]
	var used, deletes int
	err := s.db.QueryRow(r.Context(), `SELECT count(*), count(*) FILTER (WHERE op = 'delete')
		FROM core.edit_log WHERE user_id = $1 AND created_at > now() - interval '1 hour'`, user.ID).
		Scan(&used, &deletes)
	if err != nil {
		s.dbError(w, r, err)
		return
	}

	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	defer tx.Rollback(context.Background())

	var changesetID int64
	if err := tx.QueryRow(ctx, `INSERT INTO core.changeset (user_id, client, comment)
		VALUES ($1, nullif($2, ''), nullif($3, '')) RETURNING id`, user.ID, req.Client, req.Comment).
		Scan(&changesetID); err != nil {
		s.dbError(w, r, err)
		return
	}

	eu := edit.User{ID: user.ID, Role: user.Role}
	results := make([]edit.Result, 0, len(req.Edits))
	now := time.Now()
	for _, e := range req.Edits {
		if limit.edits >= 0 && (used >= limit.edits || (e.Op == edit.OpDelete && deletes >= limit.deletes)) {
			results = append(results, edit.Result{EditID: e.EditID, Status: "rejected", PlaceID: e.PlaceID,
				Error: "hourly edit limit reached, send the rest later"})
			continue
		}
		res, err := edit.Apply(ctx, tx, eu, changesetID, e, now)
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		results = append(results, res)
		used++
		if e.Op == edit.OpDelete {
			deletes++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changeset_id": changesetID, "results": results})
}

// ---- history and change feed ----

const revisionJSON = `jsonb_strip_nulls(jsonb_build_object(
  'place_id', r.place_id, 'rev', r.rev, 'seq', r.seq,
  'kind', r.kind, 'name', r.name, 'status', r.status,
  'geom', CASE WHEN r.geom IS NULL THEN NULL
          ELSE jsonb_build_object('lat', ST_Y(r.geom), 'lon', ST_X(r.geom)) END,
  'parent_id', r.parent_id, 'attrs', r.attrs,
  'osm', CASE WHEN r.osm_type IS NULL THEN NULL ELSE jsonb_build_object(
    'type', CASE r.osm_type WHEN 'N' THEN 'node' WHEN 'W' THEN 'way' ELSE 'relation' END,
    'id', r.osm_id) END,
  'changed', r.changed, 'made_at', r.made_at, 'received_at', r.received_at,
  'reverts_rev', r.reverts_rev,
  'changeset', jsonb_build_object('id', c.id, 'user', u.username, 'client', c.client, 'comment', c.comment)))`

// The change feed adds, per revision, what a search index needs, in the
// same shape as the lines of <region>.search.jsonl.gz:
//
//	search    the place as it now stands in the index: name and position
//	          filled in from the linked OSM element when the place has none
//	          of its own, plus status and osm_id (the OSM place it hides)
//	released  when this revision dropped or changed the OSM link, the OSM
//	          place that is shown on its own again (if it still exists)
//
// OSM values are the current import's, not as of the revision.
const feedJSON = `jsonb_set(` + revisionJSON + `, '{search}', jsonb_strip_nulls(jsonb_build_object(
    'id', r.place_id::text, 'name', coalesce(r.name, o.name), 'kind', r.kind,
    'lon', round(ST_X(coalesce(r.geom, o.point))::numeric, 7),
    'lat', round(ST_Y(coalesce(r.geom, o.point))::numeric, 7),
    'source', 'core', 'status', r.status,
    'osm_id', 'osm:' || lower(r.osm_type) || r.osm_id)))
  || CASE WHEN po.osm_id IS NULL OR (pr.osm_type = r.osm_type AND pr.osm_id = r.osm_id) THEN '{}'::jsonb
     ELSE jsonb_build_object('released', jsonb_strip_nulls(jsonb_build_object(
       'id', 'osm:' || lower(po.osm_type) || po.osm_id, 'name', po.name, 'kind', po.kind,
       'lon', round(ST_X(po.point)::numeric, 7), 'lat', round(ST_Y(po.point)::numeric, 7),
       'source', 'osm'))) END`

const feedJoins = `
		LEFT JOIN osm.feature o ON o.osm_type = r.osm_type AND o.osm_id = r.osm_id
		LEFT JOIN core.place_revision pr ON pr.place_id = r.place_id AND pr.rev = r.rev - 1
		LEFT JOIN osm.feature po ON po.osm_type = pr.osm_type AND po.osm_id = pr.osm_id
		  AND NOT EXISTS (SELECT 1 FROM link.place_osm x WHERE x.osm_type = po.osm_type AND x.osm_id = po.osm_id)`

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a uuid (OSM elements have no history here)")
		return
	}
	revs, err := s.jsonRows(r.Context(), `SELECT `+revisionJSON+`
		FROM core.place_revision r
		JOIN core.changeset c ON c.id = r.changeset_id
		JOIN core.app_user u ON u.id = c.user_id
		WHERE r.place_id = $1 ORDER BY r.rev DESC`, id)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if len(revs) == 0 {
		writeError(w, http.StatusNotFound, "place not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revisions": revs, "license": License})
}

// changes is the sync feed: every revision after seq `since`, oldest first.
// Clients store next_since and ask again later.
func (s *Server) changes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := strconv.ParseInt(q.Get("since"), 10, 64)
	if q.Get("since") == "" {
		since, err = 0, nil
	}
	if err != nil || since < 0 {
		writeError(w, http.StatusBadRequest, "since must be a revision seq (0 for everything)")
		return
	}
	limit := 1000
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 10000 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 10000")
			return
		}
	}
	revs, err := s.jsonRows(r.Context(), `SELECT `+feedJSON+`
		FROM core.place_revision r
		JOIN core.changeset c ON c.id = r.changeset_id
		JOIN core.app_user u ON u.id = c.user_id`+feedJoins+`
		WHERE r.seq > $1 AND r.txid < pg_snapshot_xmin(pg_current_snapshot())
		ORDER BY r.seq LIMIT $2`, since, limit)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	next := since
	if n := len(revs); n > 0 {
		var last struct{ Seq int64 }
		json.Unmarshal(revs[n-1], &last)
		next = last.Seq
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"revisions":  revs,
		"next_since": next,
		"more":       len(revs) == limit,
		"license":    License,
	})
}

func (s *Server) jsonRows(ctx context.Context, sql string, args ...any) ([]json.RawMessage, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (json.RawMessage, error) {
		var b []byte
		err := row.Scan(&b)
		return b, err
	})
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, err
}
