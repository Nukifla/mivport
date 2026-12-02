// Package auth handles passwords (argon2id) and opaque bearer tokens.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
)

// Argon2id parameters (OWASP minimum: 19 MiB, 2 passes). Kept modest so a
// small server can handle logins; tokens make logins rare anyway.
const (
	argonTime    = 2
	argonMemory  = 19 * 1024
	argonThreads = 1
	argonKeyLen  = 32

	TokenLifetime = 365 * 24 * time.Hour
)

var ErrInvalid = errors.New("invalid credentials")

func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThreads, b64(salt), b64(key)), nil
}

func CheckPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash makes failed logins for unknown users cost the same time.
var dummyHash, _ = HashPassword("dummy password for timing")

type User struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	Role     string    `json:"role"`
}

// Login checks a username/password and issues a new token.
func Login(ctx context.Context, db *pgxpool.Pool, username, password, client string) (string, time.Time, error) {
	id, err := CheckLogin(ctx, db, username, password)
	if err != nil {
		return "", time.Time{}, err
	}
	return IssueToken(ctx, db, id, client, TokenLifetime)
}

// CheckLogin returns the user id for a correct username/password of an
// unblocked user, else ErrInvalid.
func CheckLogin(ctx context.Context, db *pgxpool.Pool, username, password string) (uuid.UUID, error) {
	var id uuid.UUID
	var hash *string
	var blocked *time.Time
	err := db.QueryRow(ctx, "SELECT id, password_hash, blocked_at FROM core.app_user WHERE username = $1",
		username).Scan(&id, &hash, &blocked)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && hash == nil) {
		CheckPassword(dummyHash, password)
		return uuid.Nil, ErrInvalid
	}
	if err != nil {
		return uuid.Nil, err
	}
	if !CheckPassword(*hash, password) || blocked != nil {
		return uuid.Nil, ErrInvalid
	}
	return id, nil
}

// IssueToken makes a new token. A lifetime of 0 means it never expires
// (API keys); then the returned time is zero.
func IssueToken(ctx context.Context, db *pgxpool.Pool, userID uuid.UUID, client string, lifetime time.Duration) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	token := "mivport_" + base64.RawURLEncoding.EncodeToString(raw)
	var expires *time.Time
	if lifetime > 0 {
		t := time.Now().Add(lifetime).UTC().Truncate(time.Second)
		expires = &t
	}
	_, err := db.Exec(ctx, "INSERT INTO core.token (hash, user_id, client, expires_at) VALUES ($1, $2, $3, $4)",
		HashToken(token), userID, client, expires)
	if expires == nil {
		return token, time.Time{}, err
	}
	return token, *expires, err
}

// HashToken is how a token is stored: only its SHA-256.
func HashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// FromToken resolves a bearer token to its (unblocked) user.
func FromToken(ctx context.Context, db *pgxpool.Pool, token string) (User, error) {
	var u User
	err := db.QueryRow(ctx, `UPDATE core.token t SET last_used = now()
		FROM core.app_user u
		WHERE t.hash = $1 AND (t.expires_at IS NULL OR t.expires_at > now()) AND u.id = t.user_id AND u.blocked_at IS NULL
		RETURNING u.id, u.username, u.role`, HashToken(token)).Scan(&u.ID, &u.Username, &u.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrInvalid
	}
	return u, err
}

func RevokeToken(ctx context.Context, db *pgxpool.Pool, token string) error {
	_, err := db.Exec(ctx, "DELETE FROM core.token WHERE hash = $1", HashToken(token))
	return err
}
