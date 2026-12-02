package api

import (
	"net/http"
	"strconv"
	"time"

	"mivport/internal/auth"
)

// A user's tokens, one per app. A logged-in client (say the web client)
// can make a token for another app, like an API key:
//
//	GET    /v1/auth/tokens       list (never the secret)
//	POST   /v1/auth/tokens       {client} -> token, shown once, never expires
//	DELETE /v1/auth/tokens/{id}  revoke

const maxTokensPerUser = 100

type tokenInfo struct {
	ID        int64      `json:"id"`
	Client    string     `json:"client"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used"`
	ExpiresAt *time.Time `json:"expires_at"` // null: never
	Current   bool       `json:"current"`
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `SELECT id, client, created_at, last_used, expires_at, hash = $2
		FROM core.token WHERE user_id = $1 AND (expires_at IS NULL OR expires_at > now()) ORDER BY id DESC`,
		userFrom(r).ID, auth.HashToken(bearer(r)))
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	out := []tokenInfo{}
	for rows.Next() {
		var t tokenInfo
		if err := rows.Scan(&t.ID, &t.Client, &t.CreatedAt, &t.LastUsed, &t.ExpiresAt, &t.Current); err != nil {
			s.dbError(w, r, err)
			return
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Client string `json:"client"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Client == "" || len(req.Client) > 100 {
		writeError(w, http.StatusBadRequest, "client is required (the app's name, up to 100 characters)")
		return
	}
	user := userFrom(r)
	var n int
	if err := s.db.QueryRow(r.Context(), "SELECT count(*) FROM core.token WHERE user_id = $1 AND (expires_at IS NULL OR expires_at > now())",
		user.ID).Scan(&n); err != nil {
		s.dbError(w, r, err)
		return
	}
	if n >= maxTokensPerUser {
		writeError(w, http.StatusConflict, "too many tokens: revoke some first")
		return
	}
	tok, _, err := auth.IssueToken(r.Context(), s.db, user.ID, req.Client, 0)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	var id int64
	if err := s.db.QueryRow(r.Context(), "SELECT id FROM core.token WHERE hash = $1", auth.HashToken(tok)).Scan(&id); err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "client": req.Client, "token": tok, "expires_at": nil})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "no such token")
		return
	}
	tag, err := s.db.Exec(r.Context(), "DELETE FROM core.token WHERE id = $1 AND user_id = $2", id, userFrom(r).ID)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "no such token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
