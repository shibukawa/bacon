package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuth(t *testing.T) {
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "bob" || p != "pw" {
			w.Header().Set("Www-Authenticate", `Basic realm="test"`)
			w.WriteHeader(401)
		}
	}))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	s := testServer(t, t.TempDir())
	r := call(t, s, "POST", "/auth", `{"username":"bob","password":"pw","serveraddress":"`+host+`"}`, 200)
	if r["Status"] != "Login Succeeded" {
		t.Error(r)
	}
	// "auth" is base64 of user:password.
	call(t, s, "POST", "/auth", `{"auth":"Ym9iOnB3","serveraddress":"`+host+`"}`, 200)
	r = call(t, s, "POST", "/auth", `{"username":"bob","password":"no","serveraddress":"`+host+`"}`, 401)
	if !strings.Contains(r["message"].(string), "incorrect username or password") {
		t.Error(r)
	}
	call(t, s, "POST", "/auth", `{"serveraddress":"`+host+`"}`, 400)
	call(t, s, "POST", "/auth", `not json`, 400)
}
