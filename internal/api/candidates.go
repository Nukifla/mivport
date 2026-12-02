package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"mivport/internal/edit"
)

// A candidate is open and still applies: the place is active and unlinked,
// and the OSM element exists and is unlinked. Pairs that stopped applying
// since the last import (someone linked by hand, say) are hidden here and
// dropped by the next import.
const candidateValid = `c.status = 'open' AND p.status = 'active'
	AND NOT EXISTS (SELECT 1 FROM link.place_osm l WHERE l.place_id = c.place_id)
	AND NOT EXISTS (SELECT 1 FROM link.place_osm l WHERE l.osm_type = c.osm_type AND l.osm_id = c.osm_id)
	AND o.osm_id IS NOT NULL`

// linkCandidates: GET /v1/link-candidates?status=open|linked|dismissed.
// Our places that may be the same as a nearby OSM element.
func (s *Server) linkCandidates(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	if status != "open" && status != "linked" && status != "dismissed" {
		writeError(w, http.StatusBadRequest, "status must be open, linked or dismissed")
		return
	}
	where := "c.status = $1"
	if status == "open" {
		where = "$1 = 'open' AND " + candidateValid
	}
	rows, err := s.jsonRows(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'id', c.id, 'status', c.status, 'distance_m', round(c.distance_m::numeric, 1), 'created_at', c.created_at,
		'decided_by', d.username, 'decided_at', c.decided_at,
		'place', jsonb_build_object('id', p.id, 'kind', p.kind, 'name', p.name,
			'lat', ST_Y(p.geom), 'lon', ST_X(p.geom)),
		'osm', jsonb_build_object('id', 'osm:' || lower(c.osm_type) || c.osm_id,
			'kind', o.kind, 'name', o.name, 'lat', ST_Y(o.point), 'lon', ST_X(o.point))))
		FROM link.candidate c
		JOIN core.place p ON p.id = c.place_id
		LEFT JOIN osm.feature o ON o.osm_type = c.osm_type AND o.osm_id = c.osm_id
		LEFT JOIN core.app_user d ON d.id = c.decided_by
		WHERE `+where+` ORDER BY c.created_at, c.id LIMIT 500`, status)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": rows})
}

// decideCandidate: POST /v1/link-candidates/{id}/decision {"link": true}.
// Linking sets the place's osm field as a normal revision, so the OSM
// element is hidden behind our place and the link can be reverted.
// Trusted users and up.
func (s *Server) decideCandidate(w http.ResponseWriter, r *http.Request) {
	cid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	var req struct {
		Link *bool `json:"link"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Link == nil {
		writeError(w, http.StatusBadRequest, "link (true or false) is required")
		return
	}
	verb := "dismiss"
	if *req.Link {
		verb = "link"
	}
	s.moderate(w, r, "trusted", verb+" candidate "+strconv.FormatInt(cid, 10),
		func(ctx context.Context, tx pgx.Tx, u edit.User, cs int64) (any, error) {
			var place uuid.UUID
			var osmType string
			var osmID int64
			var valid bool
			err := tx.QueryRow(ctx, `SELECT c.place_id, c.osm_type, c.osm_id, `+candidateValid+`
				FROM link.candidate c
				JOIN core.place p ON p.id = c.place_id
				LEFT JOIN osm.feature o ON o.osm_type = c.osm_type AND o.osm_id = c.osm_id
				WHERE c.id = $1 AND c.status = 'open' FOR UPDATE OF c`, cid).Scan(&place, &osmType, &osmID, &valid)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, errNotFound
			}
			if err != nil {
				return nil, err
			}
			out := map[string]any{"id": cid}
			status := "dismissed"
			if *req.Link {
				if !valid {
					return nil, errConflict("the place or the OSM element has been linked or removed since")
				}
				ref := edit.OSMRef(osmType, osmID)
				res, err := edit.SetField(ctx, tx, u, cs, place, "osm", &ref, time.Now())
				if err != nil {
					return nil, err
				}
				if res.Status == "rejected" {
					return nil, errConflict("cannot link: " + res.Error)
				}
				out["result"] = res
				status = "linked"
			}
			out["status"] = status
			_, err = tx.Exec(ctx, `UPDATE link.candidate SET status = $2, decided_by = $3, decided_at = now()
				WHERE id = $1`, cid, status, u.ID)
			if err == nil && *req.Link {
				// The other pairs for this place or this OSM element no longer apply.
				_, err = tx.Exec(ctx, `DELETE FROM link.candidate WHERE status = 'open'
					AND (place_id = $1 OR (osm_type = $2 AND osm_id = $3))`, place, osmType, osmID)
			}
			return out, err
		})
}
