package api

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDeviceLogin(t *testing.T) {
	h, _ := setupWrite(t)
	newUser(t, h, "skipper")
	anon := client{t: t, h: h}

	var start struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	anon.do("POST", "/v1/auth/device", map[string]any{"client": "plotter"}, 200, &start)
	if len(start.UserCode) != 9 || start.DeviceCode == "" {
		t.Fatalf("start = %+v", start)
	}
	anon.do("POST", "/v1/auth/device/token", map[string]any{"device_code": start.DeviceCode}, 428, nil)

	post := func(form url.Values) (int, string) {
		req := httptest.NewRequest("POST", "/device", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, _ := post(url.Values{"code": {start.UserCode}, "username": {"skipper"}, "password": {"wrong password"}}); code != 401 {
		t.Errorf("wrong password: %d", code)
	}
	if code, _ := post(url.Values{"code": {"AAAA-AAAA"}, "username": {"skipper"}, "password": {"correct horse battery"}}); code != 400 {
		t.Errorf("unknown code: %d", code)
	}
	// Lower case, no dash: still accepted.
	typed := strings.ToLower(strings.ReplaceAll(start.UserCode, "-", ""))
	code, body := post(url.Values{"code": {typed}, "username": {"skipper"}, "password": {"correct horse battery"}})
	if code != 200 || !strings.Contains(body, "plotter") {
		t.Fatalf("approve: %d %s", code, body)
	}

	var tok struct{ Token string }
	anon.do("POST", "/v1/auth/device/token", map[string]any{"device_code": start.DeviceCode}, 200, &tok)
	plotter := client{t: t, h: h, token: tok.Token}
	var me struct{ Username string }
	plotter.do("GET", "/v1/me", nil, 200, &me)
	if me.Username != "skipper" {
		t.Errorf("me = %+v", me)
	}
	// The device code works once.
	anon.do("POST", "/v1/auth/device/token", map[string]any{"device_code": start.DeviceCode}, 400, nil)
	anon.do("GET", "/device?code="+start.UserCode, nil, 200, nil)
}
