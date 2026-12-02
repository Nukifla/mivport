package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"mivport/internal/auth"
	"mivport/internal/edit"
	"mivport/internal/media"
)

// Reviews and photos belong to their author. They hang on a core place;
// for an OSM element nobody has linked yet, the first review or photo
// creates a core place linked to it.

var errNoPlace = errors.New("place not found")

// resolvePlace turns a place id (uuid or osm:n123) into a core place id.
// With create, an unlinked OSM element gets a new linked core place.
func (s *Server) resolvePlace(ctx context.Context, raw string, user *auth.User) (uuid.UUID, error) {
	id, ok := parsePlaceID(raw)
	if !ok {
		return uuid.Nil, errNoPlace
	}
	if id.core != nil {
		var status string
		err := s.db.QueryRow(ctx, "SELECT status FROM core.place WHERE id = $1", *id.core).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) || status != "active" {
			return uuid.Nil, errNoPlace
		}
		return *id.core, err
	}
	var pid uuid.UUID
	var status string
	err := s.db.QueryRow(ctx, `SELECT p.id, p.status FROM link.place_osm l JOIN core.place p ON p.id = l.place_id
		WHERE l.osm_type = $1 AND l.osm_id = $2`, id.osmType, id.osmID).Scan(&pid, &status)
	switch {
	case err == nil && status == "active":
		return pid, nil
	case err == nil: // linked to a deleted place
		return uuid.Nil, errNoPlace
	case !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, err
	case user == nil: // reading: unlinked OSM element has no content yet
		return uuid.Nil, errNoPlace
	}

	var kind string
	err = s.db.QueryRow(ctx, "SELECT kind FROM osm.feature WHERE osm_type = $1 AND osm_id = $2",
		id.osmType, id.osmID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errNoPlace
	}
	if err != nil {
		return uuid.Nil, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(context.Background())
	var cs int64
	if err := tx.QueryRow(ctx, `INSERT INTO core.changeset (user_id, comment)
		VALUES ($1, 'link OSM element for review/photo') RETURNING id`, user.ID).Scan(&cs); err != nil {
		return uuid.Nil, err
	}
	osmRef, _ := json.Marshal(map[string]any{"type": osmTypeWord(id.osmType), "id": id.osmID})
	kindJSON, _ := json.Marshal(kind)
	res, err := edit.Apply(ctx, tx, edit.User{ID: user.ID, Role: user.Role}, cs, edit.Edit{
		EditID: uuid.New(), Op: edit.OpCreate, MadeAt: time.Now(),
		Set: map[string]json.RawMessage{"kind": kindJSON, "osm": osmRef},
	}, time.Now())
	if err != nil {
		return uuid.Nil, err
	}
	if res.Status != "applied" {
		// Most likely someone linked it a moment ago: use theirs.
		tx.Rollback(ctx)
		err := s.db.QueryRow(ctx, "SELECT place_id FROM link.place_osm WHERE osm_type = $1 AND osm_id = $2",
			id.osmType, id.osmID).Scan(&pid)
		if err != nil {
			return uuid.Nil, fmt.Errorf("linking OSM element: %s", res.Error)
		}
		return pid, nil
	}
	return *res.PlaceID, tx.Commit(ctx)
}

func osmTypeWord(letter string) string {
	return map[string]string{"N": "node", "W": "way", "R": "relation"}[letter]
}

func (s *Server) placeOr404(w http.ResponseWriter, r *http.Request, user *auth.User) (uuid.UUID, bool) {
	pid, err := s.resolvePlace(r.Context(), r.PathValue("id"), user)
	if errors.Is(err, errNoPlace) {
		writeError(w, http.StatusNotFound, "place not found")
		return uuid.Nil, false
	}
	if err != nil {
		s.dbError(w, r, err)
		return uuid.Nil, false
	}
	return pid, true
}

// listForPlace lists active content of one table for a place. An OSM
// element nobody has linked has no content: an empty list, not a 404.
// license is that of the whole list; "" when each item carries its own.
func (s *Server) listForPlace(w http.ResponseWriter, r *http.Request, key, license, sql string, args ...any) {
	out := func(rows any) map[string]any {
		m := map[string]any{key: rows}
		if license != "" {
			m["license"] = license
		}
		return m
	}
	pid, err := s.resolvePlace(r.Context(), r.PathValue("id"), nil)
	if errors.Is(err, errNoPlace) {
		if id, ok := parsePlaceID(r.PathValue("id")); ok && id.core == nil {
			writeJSON(w, http.StatusOK, out([]any{}))
			return
		}
		writeError(w, http.StatusNotFound, "place not found")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	rows, err := s.jsonRows(r.Context(), sql, append([]any{pid}, args...)...)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, out(rows))
}

// removeOwn marks a review removed if the user wrote it or is a
// moderator. Photos are deleted for good instead (removePhoto).
func (s *Server) removeOwn(table string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := userFrom(r)
		id, err := uuid.Parse(r.PathValue("id"))
		if err != nil {
			writeError(w, http.StatusBadRequest, "id must be a uuid")
			return
		}
		// Also close open requests to remove it: there is nothing left to decide.
		var n int
		err = s.db.QueryRow(r.Context(), `WITH rm AS (
			  UPDATE core.`+table+` SET status = 'removed', removed_by = $2
			  WHERE id = $1 AND status = 'active' AND (user_id = $2 OR $3)
			  RETURNING id),
			closed AS (
			  UPDATE core.removal_request SET status = 'accepted', decided_by = $2, decided_at = now()
			  WHERE target_type = $4 AND target_id IN (SELECT id FROM rm) AND status = 'open')
			SELECT count(*) FROM rm`,
			id, user.ID, isModerator(user), table).Scan(&n)
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		if n == 0 {
			writeError(w, http.StatusNotFound, "not found, already removed, or not yours")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// Hourly limits for content per user (moderators are not limited).
var contentLimits = map[string]int{"review": 30, "photo": 60, "removal_request": 30}

// overLimit reports (and answers 429) when the user has added too much of
// one kind of content in the last hour.
func (s *Server) overLimit(w http.ResponseWriter, r *http.Request, table string) bool {
	user := userFrom(r)
	if isModerator(user) {
		return false
	}
	col := "user_id"
	if table == "removal_request" {
		col = "requested_by"
	}
	var n int
	if err := s.db.QueryRow(r.Context(), `SELECT count(*) FROM core.`+table+`
		WHERE `+col+` = $1 AND created_at > now() - interval '1 hour'`, user.ID).Scan(&n); err != nil {
		s.dbError(w, r, err)
		return true
	}
	if n >= contentLimits[table] {
		writeError(w, http.StatusTooManyRequests, "hourly limit reached, try again later")
		return true
	}
	return false
}

func isModerator(u auth.User) bool { return u.Role == "moderator" || u.Role == "admin" }
func isAdmin(u auth.User) bool     { return u.Role == "admin" }

// ---- reviews ----

const reviewJSON = `jsonb_strip_nulls(jsonb_build_object(
  'id', v.id, 'place_id', v.place_id, 'user', u.username, 'stars', v.stars, 'body', v.body,
  'visited_on', v.visited_on, 'created_at', v.created_at, 'updated_at', v.updated_at))`

func (s *Server) reviews(w http.ResponseWriter, r *http.Request) {
	s.listForPlace(w, r, "reviews", License, `SELECT `+reviewJSON+` FROM core.review v
		JOIN core.app_user u ON u.id = v.user_id
		WHERE v.place_id = $1 AND v.status = 'active' ORDER BY v.created_at DESC`)
}

// putReview creates or replaces the user's own review of a place.
func (s *Server) putReview(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var req struct {
		Stars     int     `json:"stars"`
		Body      *string `json:"body"`
		VisitedOn *string `json:"visited_on"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Stars < 1 || req.Stars > 5 {
		writeError(w, http.StatusBadRequest, "stars must be 1 to 5")
		return
	}
	if req.Body != nil {
		t := strings.TrimSpace(*req.Body)
		if len([]rune(t)) > 5000 {
			writeError(w, http.StatusBadRequest, "body: at most 5000 characters")
			return
		}
		req.Body = &t
		if t == "" {
			req.Body = nil
		}
	}
	var visited *time.Time
	if req.VisitedOn != nil {
		d, err := time.Parse("2006-01-02", *req.VisitedOn)
		if err != nil || d.After(time.Now().AddDate(0, 0, 1)) {
			writeError(w, http.StatusBadRequest, "visited_on must be a date (YYYY-MM-DD), not in the future")
			return
		}
		visited = &d
	}
	if s.overLimit(w, r, "review") {
		return
	}
	pid, ok := s.placeOr404(w, r, &user)
	if !ok {
		return
	}
	var out []byte
	err := s.db.QueryRow(r.Context(), `WITH v AS (
		INSERT INTO core.review (place_id, user_id, stars, body, visited_on) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (place_id, user_id) WHERE status = 'active'
		DO UPDATE SET stars = EXCLUDED.stars, body = EXCLUDED.body, visited_on = EXCLUDED.visited_on, updated_at = now()
		RETURNING *)
		SELECT `+reviewJSON+` FROM v JOIN core.app_user u ON u.id = v.user_id`,
		pid, user.ID, req.Stars, req.Body, visited).Scan(&out)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(out))
}

// ---- photos ----

func (s *Server) photoJSON() string {
	base := strings.TrimRight(s.mediaURL, "/") + "/photos/"
	return `jsonb_strip_nulls(jsonb_build_object(
  'id', p.id, 'place_id', p.place_id, 'user', u.username, 'license', p.license, 'caption', p.caption,
  'license_url', ` + licenseURLSQL + `,
  'attribution', '© ' || u.username || ', ' || ` + licenseNameSQL + `,
  'taken_at', p.taken_at, 'width', p.width, 'height', p.height, 'created_at', p.created_at,
  'geom', CASE WHEN p.geom IS NULL THEN NULL ELSE jsonb_build_object('lat', ST_Y(p.geom), 'lon', ST_X(p.geom)) END,
  'urls', jsonb_build_object(
    'view',  '` + base + `' || p.id || '/view.jpg',
    'thumb', '` + base + `' || p.id || '/thumb.jpg')))`
}

func (s *Server) photos(w http.ResponseWriter, r *http.Request) {
	s.listForPlace(w, r, "photos", "", `SELECT `+s.photoJSON()+` FROM core.photo p
		JOIN core.app_user u ON u.id = p.user_id
		WHERE p.place_id = $1 ORDER BY p.created_at DESC`)
}

// PhotoLicense is the licence of every uploaded photo; there is no choice.
// Older photos may carry another CC licence, so responses use p.license.
const PhotoLicense = "CC-BY-SA-4.0"

const (
	licenseNameSQL = `CASE p.license WHEN 'CC-BY-SA-4.0' THEN 'CC BY-SA 4.0' WHEN 'CC-BY-4.0' THEN 'CC BY 4.0'
  WHEN 'CC0-1.0' THEN 'CC0 1.0' ELSE p.license END`
	licenseURLSQL = `CASE p.license WHEN 'CC-BY-SA-4.0' THEN 'https://creativecommons.org/licenses/by-sa/4.0/'
  WHEN 'CC-BY-4.0' THEN 'https://creativecommons.org/licenses/by/4.0/'
  WHEN 'CC0-1.0' THEN 'https://creativecommons.org/publicdomain/zero/1.0/' END`
)

// uploadPhoto takes multipart/form-data: the photo as two JPEGs made by
// the client (view, thumb; see media.Sizes), and optional caption,
// taken_at (RFC 3339), lat and lon. A license field is accepted only if it
// names PhotoLicense.
func (s *Server) uploadPhoto(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	r.Body = http.MaxBytesReader(w, r.Body, media.MaxUploadBytes+1<<20)
	if err := r.ParseMultipartForm(media.MaxUploadBytes + 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data with the files view and thumb")
		return
	}
	defer r.MultipartForm.RemoveAll()
	if l := r.FormValue("license"); l != "" && l != PhotoLicense {
		writeError(w, http.StatusBadRequest, "photos are always "+PhotoLicense+"; leave license out")
		return
	}
	caption := strings.TrimSpace(r.FormValue("caption"))
	if len([]rune(caption)) > 500 {
		writeError(w, http.StatusBadRequest, "caption: at most 500 characters")
		return
	}
	takenAt, lat, lon, msg := photoFields(r)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	files := map[string][]byte{}
	for _, sz := range media.Sizes {
		data, err := formFile(r, sz.Name)
		if err != nil {
			writeError(w, http.StatusBadRequest, sz.Name+": "+err.Error())
			return
		}
		if data != nil {
			files[sz.Name] = data
		}
	}
	photo, err := media.Check(files)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.overLimit(w, r, "photo") {
		return
	}
	pid, ok := s.placeOr404(w, r, &user)
	if !ok {
		return
	}

	id := uuid.New()
	for size, data := range photo.Files {
		if err := s.store.Put(media.Key(id.String(), size), data); err != nil {
			s.dbError(w, r, err)
			return
		}
	}
	var capArg *string
	if caption != "" {
		capArg = &caption
	}
	var out []byte
	err = s.db.QueryRow(r.Context(), `WITH p AS (
		INSERT INTO core.photo (id, place_id, user_id, license, caption, taken_at, geom, width, height, sha256)
		VALUES ($1, $2, $3, $4, $5, $6,
		        CASE WHEN $7::float8 IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint($8::float8, $7::float8), 4326) END,
		        $9, $10, $11)
		RETURNING *)
		SELECT `+s.photoJSON()+` FROM p JOIN core.app_user u ON u.id = p.user_id`,
		id, pid, user.ID, PhotoLicense, capArg, takenAt, lat, lon, photo.Width, photo.Height, photo.SHA256).Scan(&out)
	var pgErr *pgconn.PgError
	if err != nil {
		if err := s.store.DeletePhoto(id.String()); err != nil {
			s.log.Error("delete files of unsaved photo", "photo", id, "err", err)
		}
	}
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeError(w, http.StatusConflict, "this photo is already on this place")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, json.RawMessage(out))
}

// photoFields reads the optional taken_at, lat and lon of an upload. msg
// says what is wrong with them, if anything.
func photoFields(r *http.Request) (takenAt *time.Time, lat, lon *float64, msg string) {
	if v := r.FormValue("taken_at"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil || t.Year() < 1900 || t.After(time.Now().Add(24*time.Hour)) {
			return nil, nil, nil, "taken_at: an RFC 3339 time, not in the future"
		}
		takenAt = &t
	}
	la, lo := r.FormValue("lat"), r.FormValue("lon")
	if la == "" && lo == "" {
		return takenAt, nil, nil, ""
	}
	y, err1 := strconv.ParseFloat(la, 64)
	x, err2 := strconv.ParseFloat(lo, 64)
	if err1 != nil || err2 != nil || y < -90 || y > 90 || x < -180 || x > 180 {
		return nil, nil, nil, "lat and lon: both, in degrees"
	}
	return takenAt, &y, &x, ""
}

// formFile reads one uploaded file, or nil when it was not sent.
func formFile(r *http.Request, name string) ([]byte, error) {
	f, _, err := r.FormFile(name)
	if errors.Is(err, http.ErrMissingFile) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// deletePhoto removes a photo for good: its row now (in tx), its files
// once tx has committed (see purgePhotoFiles). Only the uploader or an
// admin may, so the caller checks that.
func deletePhoto(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	tag, err := tx.Exec(ctx, `WITH d AS (DELETE FROM core.photo WHERE id = $1 RETURNING id)
		INSERT INTO core.photo_purge (id) SELECT id FROM d`, id)
	return tag.RowsAffected() == 1, err
}

// PurgePhotoFiles deletes the files of deleted photos. It runs after each
// delete and on start, so files left by a failed attempt go too.
func (s *Server) PurgePhotoFiles(ctx context.Context) {
	rows, err := s.db.Query(ctx, "SELECT id FROM core.photo_purge")
	if err != nil {
		s.log.Error("purge photo files", "err", err)
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		s.log.Error("purge photo files", "err", err)
		return
	}
	for _, id := range ids {
		if err := s.store.DeletePhoto(id.String()); err != nil {
			s.log.Error("purge photo files", "photo", id, "err", err)
			continue
		}
		if _, err := s.db.Exec(ctx, "DELETE FROM core.photo_purge WHERE id = $1", id); err != nil {
			s.log.Error("purge photo files", "photo", id, "err", err)
		}
	}
}

// removePhoto: DELETE /v1/photos/{id}, by the uploader or an admin.
func (s *Server) removePhoto(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a uuid")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	defer tx.Rollback(context.Background())
	var owner uuid.UUID
	err = tx.QueryRow(ctx, "SELECT user_id FROM core.photo WHERE id = $1 FOR UPDATE", id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != user.ID && !isAdmin(user)) {
		writeError(w, http.StatusNotFound, "not found, or not yours")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if _, err := deletePhoto(ctx, tx, id); err != nil {
		s.dbError(w, r, err)
		return
	}
	// Close open requests to remove it: there is nothing left to decide.
	if _, err := tx.Exec(ctx, `UPDATE core.removal_request SET status = 'accepted', decided_by = $2, decided_at = now()
		WHERE target_type = 'photo' AND target_id = $1 AND status = 'open'`, id, user.ID); err != nil {
		s.dbError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.dbError(w, r, err)
		return
	}
	s.PurgePhotoFiles(context.WithoutCancel(ctx))
	w.WriteHeader(http.StatusNoContent)
}

// ---- removal requests ----

func (s *Server) requestRemoval(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	var req struct {
		TargetType string `json:"target_type"`
		TargetID   string `json:"target_id"` // uuid; a place may also be osm:n123
		Reason     string `json:"reason"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !slices.Contains([]string{"review", "photo", "place"}, req.TargetType) {
		writeError(w, http.StatusBadRequest, "target_type must be review, photo or place")
		return
	}
	// Moderators act on their own requests, so a reason is optional for them.
	var reason *string
	if req.Reason != "" {
		reason = &req.Reason
	}
	if len([]rune(req.Reason)) > 1000 || (reason == nil && !isModerator(user)) {
		writeError(w, http.StatusBadRequest, "reason: 1 to 1000 characters")
		return
	}
	if s.overLimit(w, r, "removal_request") {
		return
	}
	var target uuid.UUID
	if req.TargetType == "place" {
		// An OSM place gets a linked core place, as for a first review.
		// Deleting that place later hides the OSM element for good.
		var err error
		target, err = s.resolvePlace(r.Context(), req.TargetID, &user)
		if errors.Is(err, errNoPlace) {
			writeError(w, http.StatusNotFound, "place not found")
			return
		}
		if err != nil {
			s.dbError(w, r, err)
			return
		}
	} else {
		var err error
		if target, err = uuid.Parse(req.TargetID); err != nil {
			writeError(w, http.StatusBadRequest, "target_id must be a uuid")
			return
		}
		var exists bool
		active := ""
		if req.TargetType == "review" {
			active = " AND status = 'active'"
		}
		if err := s.db.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM core.`+req.TargetType+`
			WHERE id = $1`+active+`)`, target).Scan(&exists); err != nil {
			s.dbError(w, r, err)
			return
		}
		if !exists {
			writeError(w, http.StatusNotFound, req.TargetType+" not found")
			return
		}
	}
	var id int64
	err := s.db.QueryRow(r.Context(), `INSERT INTO core.removal_request (target_type, target_id, requested_by, reason)
		VALUES ($1, $2, $3, $4) RETURNING id`, req.TargetType, target, user.ID, reason).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeError(w, http.StatusConflict, "you already asked for this to be removed")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "status": "open", "target_id": target})
}

func (s *Server) removalRequests(w http.ResponseWriter, r *http.Request) {
	if !isModerator(userFrom(r)) {
		writeError(w, http.StatusForbidden, "moderators only")
		return
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	rows, err := s.jsonRows(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'id', q.id, 'target_type', q.target_type, 'target_id', q.target_id, 'reason', q.reason,
		'status', q.status, 'requested_by', u.username, 'created_at', q.created_at,
		'decided_by', d.username, 'decided_at', q.decided_at))
		FROM core.removal_request q
		JOIN core.app_user u ON u.id = q.requested_by
		LEFT JOIN core.app_user d ON d.id = q.decided_by
		WHERE q.status = $1 ORDER BY q.created_at LIMIT 500`, status)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": rows})
}

// deletePlace deletes a place for removal request reqID as a normal
// revision under a moderation changeset, so it shows in the history and can
// be restored. A place that is already deleted is left alone. refused says
// why the edit was rejected, if it was.
func deletePlace(ctx context.Context, tx pgx.Tx, user auth.User, reqID int64, id uuid.UUID) (refused string, err error) {
	var cs int64
	err = tx.QueryRow(ctx, `INSERT INTO core.changeset (user_id, client, comment)
		SELECT $1, 'moderation', 'removal request ' || $2::bigint
		WHERE EXISTS (SELECT 1 FROM core.place WHERE id = $3 AND status = 'active')
		RETURNING id`, user.ID, reqID, id).Scan(&cs)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	res, err := edit.DeletePlace(ctx, tx, edit.User{ID: user.ID, Role: user.Role}, cs, id, time.Now())
	if err != nil || res.Status != "rejected" {
		return "", err
	}
	return "cannot delete the place: " + res.Error, nil
}

// decideRemoval accepts or rejects a request. Accepting removes the target
// and closes every other open request for it.
func (s *Server) decideRemoval(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)
	if !isModerator(user) {
		writeError(w, http.StatusForbidden, "moderators only")
		return
	}
	var req struct {
		Accept bool `json:"accept"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	defer tx.Rollback(context.Background())
	reqID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	var typ string
	var target uuid.UUID
	err = tx.QueryRow(ctx, `SELECT target_type, target_id FROM core.removal_request
		WHERE id = $1 AND status = 'open' FOR UPDATE`, reqID).Scan(&typ, &target)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "no open request with that id")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	status := "rejected"
	if req.Accept {
		status = "accepted"
		switch typ {
		case "photo":
			if !isAdmin(user) {
				writeError(w, http.StatusForbidden, "only an admin can remove a photo")
				return
			}
			_, err = deletePhoto(ctx, tx, target)
		case "place":
			var refused string
			if refused, err = deletePlace(ctx, tx, user, reqID, target); refused != "" {
				writeError(w, http.StatusConflict, refused)
				return
			}
		default:
			_, err = tx.Exec(ctx, `UPDATE core.review SET status = 'removed', removed_by = $2
				WHERE id = $1 AND status = 'active'`, target, user.ID)
		}
		if err != nil {
			s.dbError(w, r, err)
			return
		}
		_, err = tx.Exec(ctx, `UPDATE core.removal_request SET status = 'accepted', decided_by = $3, decided_at = now()
			WHERE target_type = $1 AND target_id = $2 AND status = 'open'`, typ, target, user.ID)
	} else {
		_, err = tx.Exec(ctx, `UPDATE core.removal_request SET status = 'rejected', decided_by = $2, decided_at = now()
			WHERE id = $1`, reqID, user.ID)
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.dbError(w, r, err)
		return
	}
	if typ == "photo" && req.Accept {
		s.PurgePhotoFiles(context.WithoutCancel(ctx))
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status})
}
