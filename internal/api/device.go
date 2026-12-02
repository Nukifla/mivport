package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"mivport/internal/auth"
)

// Device login (in the spirit of OAuth 2.0 RFC 8628):
//
//	POST /v1/auth/device        {client}       -> device_code, user_code, verification_uri
//	GET/POST /device            web page where the user enters user_code and logs in
//	POST /v1/auth/device/token  {device_code}  -> 428 authorization_pending, or the token

const deviceCodeLifetime = 10 * time.Minute

// No 0/O, 1/I/L: easy to read off a small screen.
const userCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

func newUserCode() string {
	b := make([]byte, 8)
	rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, userCodeAlphabet[int(c)%len(userCodeAlphabet)])
	}
	return string(out)
}

func hashCode(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func normalizeUserCode(s string) string {
	s = strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), "-", ""), " ", ""))
	if len(s) == 8 {
		return s[:4] + "-" + s[4:]
	}
	return s
}

func (s *Server) deviceStart(w http.ResponseWriter, r *http.Request) {
	if !s.authLimit.allow(r) {
		writeError(w, http.StatusTooManyRequests, "too many attempts, try again later")
		return
	}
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
	raw := make([]byte, 32)
	rand.Read(raw)
	deviceCode := base64.RawURLEncoding.EncodeToString(raw)
	userCode := newUserCode()
	s.db.Exec(r.Context(), "DELETE FROM core.device_auth WHERE expires_at < now()")
	_, err := s.db.Exec(r.Context(), `INSERT INTO core.device_auth (device_hash, user_code, client, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval)`, hashCode(deviceCode), userCode, req.Client,
		deviceCodeLifetime.String())
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":      deviceCode,
		"user_code":        userCode,
		"verification_uri": "/device",
		"expires_in":       int(deviceCodeLifetime.Seconds()),
		"interval":         5,
	})
}

func (s *Server) deviceToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	var client string
	var userID *uuid.UUID
	var expired bool
	err := s.db.QueryRow(ctx, `SELECT client, user_id, expires_at < now() FROM core.device_auth WHERE device_hash = $1`,
		hashCode(req.DeviceCode)).Scan(&client, &userID, &expired)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && expired) {
		writeError(w, http.StatusBadRequest, "expired_token")
		return
	}
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	if userID == nil {
		writeError(w, http.StatusPreconditionRequired, "authorization_pending")
		return
	}
	// One use only.
	if _, err := s.db.Exec(ctx, "DELETE FROM core.device_auth WHERE device_hash = $1", hashCode(req.DeviceCode)); err != nil {
		s.dbError(w, r, err)
		return
	}
	tok, exp, err := auth.IssueToken(ctx, s.db, *userID, client, auth.TokenLifetime)
	if err != nil {
		s.dbError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": tok, "expires_at": exp})
}

var devicePage = template.Must(template.New("device").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect a device</title>
<style>
body{font:16px/1.5 system-ui,sans-serif;max-width:24rem;margin:2rem auto;padding:0 1rem;color:#1b2430;background:#f6f8fa}
@media (prefers-color-scheme:dark){body{color:#e6edf3;background:#0d1117}input{background:#161b22;color:#e6edf3;border-color:#30363d}}
label{display:block;margin-top:1rem;font-weight:600}
input{width:100%;box-sizing:border-box;padding:.6rem;font-size:1rem;border:1px solid #c9d1d9;border-radius:6px}
button{margin-top:1.5rem;width:100%;padding:.7rem;font-size:1rem;border:0;border-radius:6px;background:#1f6feb;color:#fff}
.msg{padding:.75rem;border-radius:6px;margin-top:1rem}.ok{background:#2ea04326}.err{background:#f8514926}
</style></head><body>
<h1>Connect a device</h1>
{{if .Done}}<p class="msg ok">Done: <strong>{{.Client}}</strong> is now logged in as {{.Username}}. You can close this page.</p>
{{else}}<p>Enter the code shown on your chart plotter or app, and log in.</p>
{{if .Error}}<p class="msg err">{{.Error}}</p>{{end}}
<form method="post" action="/device">
<label for="code">Code</label><input id="code" name="code" value="{{.Code}}" autocomplete="off" autocapitalize="characters" required>
<label for="u">Username</label><input id="u" name="username" value="{{.Username}}" autocomplete="username" required>
<label for="p">Password</label><input id="p" name="password" type="password" autocomplete="current-password" required>
<button type="submit">Connect</button>
</form>{{end}}
</body></html>`))

type devicePageData struct {
	Code, Username, Client, Error string
	Done                          bool
}

func (s *Server) devicePageGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	devicePage.Execute(w, devicePageData{Code: r.URL.Query().Get("code")})
}

func (s *Server) devicePagePost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	data := devicePageData{Code: normalizeUserCode(r.FormValue("code")), Username: r.FormValue("username")}
	fail := func(status int, msg string) {
		w.WriteHeader(status)
		data.Error = msg
		devicePage.Execute(w, data)
	}
	if !s.authLimit.allow(r) {
		fail(http.StatusTooManyRequests, "Too many attempts. Try again in a few minutes.")
		return
	}
	ctx := r.Context()
	userID, err := auth.CheckLogin(ctx, s.db, data.Username, r.FormValue("password"))
	if errors.Is(err, auth.ErrInvalid) {
		fail(http.StatusUnauthorized, "Wrong username or password.")
		return
	}
	if err != nil {
		s.log.Error("device login", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	err = s.db.QueryRow(ctx, `UPDATE core.device_auth SET user_id = $2
		WHERE user_code = $1 AND user_id IS NULL AND expires_at > now() RETURNING client`,
		data.Code, userID).Scan(&data.Client)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(http.StatusBadRequest, "That code is unknown or has expired. Start again on the device.")
		return
	}
	if err != nil {
		s.log.Error("device login", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	data.Done = true
	devicePage.Execute(w, data)
}
