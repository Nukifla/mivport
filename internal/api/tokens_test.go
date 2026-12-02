package api

import (
	"strconv"
	"testing"
)

func TestTokens(t *testing.T) {
	h, _ := setupWrite(t)
	web := newUser(t, h, "skipper")
	other := newUser(t, h, "other")

	var made struct {
		ID    int64
		Token string
	}
	web.do("POST", "/v1/auth/tokens", map[string]any{"client": "my script"}, 201, &made)
	web.do("POST", "/v1/auth/tokens", map[string]any{}, 400, nil)
	client{t: t, h: h}.do("POST", "/v1/auth/tokens", map[string]any{"client": "x"}, 401, nil)

	app := client{t: t, h: h, token: made.Token}
	var me struct{ Username string }
	app.do("GET", "/v1/me", nil, 200, &me)
	if me.Username != "skipper" {
		t.Fatalf("me = %+v", me)
	}

	var list struct {
		Tokens []struct {
			ID        int64
			Client    string
			Current   bool
			ExpiresAt *string `json:"expires_at"`
		}
	}
	web.do("GET", "/v1/auth/tokens", nil, 200, &list)
	if len(list.Tokens) != 2 || list.Tokens[0].Client != "my script" || list.Tokens[0].Current || !list.Tokens[1].Current {
		t.Fatalf("list = %+v", list)
	}
	if list.Tokens[0].ExpiresAt != nil || list.Tokens[1].ExpiresAt == nil {
		t.Errorf("API key should never expire, login token should: %+v", list)
	}

	path := "/v1/auth/tokens/" + strconv.FormatInt(made.ID, 10)
	other.do("DELETE", path, nil, 404, nil) // not theirs
	web.do("DELETE", path, nil, 204, nil)
	app.do("GET", "/v1/me", nil, 401, nil)
	web.do("DELETE", path, nil, 404, nil)
	web.do("DELETE", "/v1/auth/tokens/abc", nil, 404, nil)
}
