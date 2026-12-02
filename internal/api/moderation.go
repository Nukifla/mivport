package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"mivport/internal/auth"
	"mivport/internal/edit"
)

func atLeast(u auth.User, role string) bool {
	order := map[string]int{"contributor": 0, "trusted": 1, "moderator": 2, "admin": 3}
	return order[u.Role] >= order[role]
}

// moderate runs fn in a transaction with a fresh changeset for the
// moderator, and writes fn's result as JSON.
func (s *Server) moderate(w http.ResponseWriter, r *http.Request, role, comment string,
	fn func(ctx context.Context, tx pgx.Tx, u edit.User, cs int64) (any, error)) {
	user := userFrom(r)
	if !atLeast(user, role) {
		writeError(w, http.StatusForbidden, role+" or above only")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	defer tx.Rollback(context.Background())
	var cs int64
	if err := tx.QueryRow(ctx, `INSERT INTO core.changeset (user_id, client, comment)
		VALUES ($1, 'moderation', $2) RETURNING id`, user.ID, comment).Scan(&cs); err != nil {
		s.dbError(w, r, err)
		return
	}
	out, err := fn(ctx, tx, edit.User{ID: user.ID, Role: user.Role}, cs)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var conflict errConflict
	if errors.As(err, &conflict) {
		writeError(w, http.StatusConflict, string(conflict))
		return
	}
	if msg, ok := edit.Rejected(err); ok {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// revertPlace: POST /v1/places/{id}/revert {"to_rev": n}. Trusted users and up.
func (s *Server) revertPlace(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a uuid")
		return
	}
	var req struct {
		ToRev int `json:"to_rev"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	s.moderate(w, r, "trusted", "revert place "+id.String()+" to rev "+strconv.Itoa(req.ToRev),
		func(ctx context.Context, tx pgx.Tx, u edit.User, cs int64) (any, error) {
			return edit.RevertPlace(ctx, tx, u, cs, id, req.ToRev, time.Now())
		})
}

// revertChangeset: POST /v1/changesets/{id}/revert. Moderators.
func (s *Server) revertChangeset(w http.ResponseWriter, r *http.Request) {
	target, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	s.moderate(w, r, "moderator", "revert changeset "+strconv.FormatInt(target, 10),
		func(ctx context.Context, tx pgx.Tx, u edit.User, cs int64) (any, error) {
			res, err := edit.RevertChangeset(ctx, tx, u, cs, target, time.Now())
			if res == nil {
				res = []edit.Result{}
			}
			return map[string]any{"changeset_id": cs, "results": res}, err
		})
}

// changeset: GET /v1/changesets/{id} with all its revisions.
func (s *Server) changeset(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	var info []byte
	err = s.db.QueryRow(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'id', c.id, 'user', u.username, 'client', c.client, 'comment', c.comment, 'created_at', c.created_at))
		FROM core.changeset c JOIN core.app_user u ON u.id = c.user_id WHERE c.id = $1`, id).Scan(&info)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "changeset not found")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	revs, err := s.jsonRows(r.Context(), `SELECT `+revisionJSON+`
		FROM core.place_revision r
		JOIN core.changeset c ON c.id = r.changeset_id
		JOIN core.app_user u ON u.id = c.user_id
		WHERE r.changeset_id = $1 ORDER BY r.seq`, id)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changeset": json.RawMessage(info), "revisions": revs})
}

// userChangesets: GET /v1/users/{username}/changesets, newest first.
func (s *Server) userChangesets(w http.ResponseWriter, r *http.Request) {
	rows, err := s.jsonRows(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'id', c.id, 'client', c.client, 'comment', c.comment, 'created_at', c.created_at,
		'revisions', (SELECT count(*) FROM core.place_revision r WHERE r.changeset_id = c.id)))
		FROM core.changeset c JOIN core.app_user u ON u.id = c.user_id
		WHERE u.username = $1 ORDER BY c.id DESC LIMIT 200`, r.PathValue("username"))
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changesets": rows})
}

// conflicts: GET /v1/conflicts (open ones). Moderators.
func (s *Server) conflicts(w http.ResponseWriter, r *http.Request) {
	if !atLeast(userFrom(r), "moderator") {
		writeError(w, http.StatusForbidden, "moderator or above only")
		return
	}
	rows, err := s.jsonRows(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'id', x.id, 'place_id', x.place_id, 'field', x.field,
		'incoming_value', x.incoming_value, 'incoming_made_at', x.incoming_made_at, 'incoming_won', x.incoming_won,
		'incoming_user', u.username, 'changeset_id', x.changeset_id,
		'current_value', x.current_value, 'current_made_at', x.current_made_at, 'created_at', x.created_at))
		FROM core.edit_conflict x
		JOIN core.changeset c ON c.id = x.changeset_id
		JOIN core.app_user u ON u.id = c.user_id
		WHERE x.resolved_at IS NULL ORDER BY x.id LIMIT 500`)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conflicts": rows})
}

// resolveConflict: POST /v1/conflicts/{id}/resolve {"use": "winner"|"loser"}.
// "loser" sets the field to the value that lost; either way it is closed.
func (s *Server) resolveConflict(w http.ResponseWriter, r *http.Request) {
	cid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	var req struct {
		Use string `json:"use"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Use != "winner" && req.Use != "loser" {
		writeError(w, http.StatusBadRequest, `use must be "winner" or "loser"`)
		return
	}
	s.moderate(w, r, "moderator", "resolve conflict "+strconv.FormatInt(cid, 10),
		func(ctx context.Context, tx pgx.Tx, u edit.User, cs int64) (any, error) {
			var place uuid.UUID
			var field string
			var incoming, current *string
			var incomingWon bool
			err := tx.QueryRow(ctx, `SELECT place_id, field, incoming_value::text, current_value::text, incoming_won
				FROM core.edit_conflict WHERE id = $1 AND resolved_at IS NULL FOR UPDATE`, cid).
				Scan(&place, &field, &incoming, &current, &incomingWon)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, errNotFound
			}
			if err != nil {
				return nil, err
			}
			out := map[string]any{"resolved": cid}
			if req.Use == "loser" {
				loser := incoming
				if incomingWon {
					loser = current
				}
				res, err := edit.SetField(ctx, tx, u, cs, place, field, loser, time.Now())
				if err != nil {
					return nil, err
				}
				out["result"] = res
			}
			_, err = tx.Exec(ctx, "UPDATE core.edit_conflict SET resolved_at = now(), resolved_by = $2 WHERE id = $1", cid, u.ID)
			return out, err
		})
}

var errNotFound = errors.New("not found")

// errConflict makes moderate answer 409 with this message.
type errConflict string

func (e errConflict) Error() string { return string(e) }

// userTarget is the user a moderator acts on, locked for the change.
type userTarget struct {
	ID      uuid.UUID
	Role    string
	Blocked bool
}

// changeUser runs fn on the user named in the path, in a transaction, for
// moderators and up. reason is optional, at most 1000 characters. fn
// returns the user_log row to write (nil for no change) and the response.
func (s *Server) changeUser(w http.ResponseWriter, r *http.Request, reason *string,
	fn func(ctx context.Context, tx pgx.Tx, me auth.User, u userTarget) (*userLog, any, error)) {
	me := userFrom(r)
	if !atLeast(me, "moderator") {
		writeError(w, http.StatusForbidden, "moderator or above only")
		return
	}
	if reason != nil {
		if *reason = strings.TrimSpace(*reason); *reason == "" {
			reason = nil
		} else if len([]rune(*reason)) > 1000 {
			writeError(w, http.StatusBadRequest, "reason: at most 1000 characters")
			return
		}
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	defer tx.Rollback(context.Background())
	var u userTarget
	err = tx.QueryRow(ctx, `SELECT id, role, blocked_at IS NOT NULL FROM core.app_user
		WHERE username = $1 FOR UPDATE`, r.PathValue("username")).Scan(&u.ID, &u.Role, &u.Blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if u.ID == me.ID {
		writeError(w, http.StatusForbidden, "you may not change your own account")
		return
	}
	entry, out, err := fn(ctx, tx, me, u)
	var forbidden errForbidden
	if errors.As(err, &forbidden) {
		writeError(w, http.StatusForbidden, string(forbidden))
		return
	}
	if err == nil && entry != nil {
		_, err = tx.Exec(ctx, `INSERT INTO core.user_log (user_id, action, old_role, new_role, by_user, reason)
			VALUES ($1, $2, $3, $4, $5, $6)`, u.ID, entry.Action, entry.OldRole, entry.NewRole, me.ID, reason)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type userLog struct {
	Action           string
	OldRole, NewRole *string
}

// errForbidden makes changeUser answer 403 with this message.
type errForbidden string

func (e errForbidden) Error() string { return string(e) }

// blockUser: POST /v1/users/{username}/block {"blocked": true, "reason": ".."}.
// Blocking also ends all of the user's sessions. Only admins may block
// moderators.
func (s *Server) blockUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Blocked bool    `json:"blocked"`
		Reason  *string `json:"reason"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	s.changeUser(w, r, req.Reason, func(ctx context.Context, tx pgx.Tx, me auth.User, u userTarget) (*userLog, any, error) {
		if atLeast(auth.User{Role: u.Role}, "moderator") && me.Role != "admin" {
			return nil, nil, errForbidden("you may not block this user")
		}
		out := map[string]any{"username": r.PathValue("username"), "blocked": req.Blocked}
		if req.Blocked == u.Blocked {
			return nil, out, nil
		}
		var err error
		action := "unblock"
		if req.Blocked {
			action = "block"
			_, err = tx.Exec(ctx, `WITH b AS (UPDATE core.app_user SET blocked_at = now() WHERE id = $1)
				DELETE FROM core.token WHERE user_id = $1`, u.ID)
		} else {
			_, err = tx.Exec(ctx, "UPDATE core.app_user SET blocked_at = NULL WHERE id = $1", u.ID)
		}
		return &userLog{Action: action}, out, err
	})
}

// setUserRole: POST /v1/users/{username}/role {"role": "trusted", "reason": ".."}.
// Moderators and admins move users between contributor and trusted.
// Moderator and admin are only given on the server (mivport set-role).
func (s *Server) setUserRole(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Role   string  `json:"role"`
		Reason *string `json:"reason"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Role != "contributor" && req.Role != "trusted" {
		writeError(w, http.StatusBadRequest, `role must be "contributor" or "trusted"`)
		return
	}
	s.changeUser(w, r, req.Reason, func(ctx context.Context, tx pgx.Tx, me auth.User, u userTarget) (*userLog, any, error) {
		if u.Role != "contributor" && u.Role != "trusted" {
			return nil, nil, errForbidden("moderators and admins are changed on the server only")
		}
		out := map[string]any{"username": r.PathValue("username"), "role": req.Role}
		if u.Role == req.Role {
			return nil, out, nil
		}
		_, err := tx.Exec(ctx, "UPDATE core.app_user SET role = $2 WHERE id = $1", u.ID, req.Role)
		return &userLog{Action: "role", OldRole: &u.Role, NewRole: &req.Role}, out, err
	})
}

// userInfo: GET /v1/users/{username} for moderators: role, blocked state
// and the log of who changed them, newest first.
func (s *Server) userInfo(w http.ResponseWriter, r *http.Request) {
	if !atLeast(userFrom(r), "moderator") {
		writeError(w, http.StatusForbidden, "moderator or above only")
		return
	}
	var info []byte
	err := s.db.QueryRow(r.Context(), `SELECT jsonb_strip_nulls(jsonb_build_object(
		'username', u.username, 'role', u.role, 'created_at', u.created_at, 'blocked_at', u.blocked_at,
		'changesets', (SELECT count(*) FROM core.changeset c WHERE c.user_id = u.id),
		'log', coalesce((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
			'action', l.action, 'old_role', l.old_role, 'new_role', l.new_role,
			'by', coalesce(b.username::text, '(server)'), 'reason', l.reason, 'at', l.created_at)) ORDER BY l.id DESC)
			FROM core.user_log l LEFT JOIN core.app_user b ON b.id = l.by_user
			WHERE l.user_id = u.id), '[]'::jsonb)))
		FROM core.app_user u WHERE u.username = $1`, r.PathValue("username")).Scan(&info)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(info))
}
