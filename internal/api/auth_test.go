package api

import (
	"encoding/base64"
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

func TestRegistryConfig(t *testing.T) {
	r := httptest.NewRequest("POST", "/build", nil)
	if registryConfig(r) != nil {
		t.Error("credentials without the header")
	}
	r.Header.Set("X-Registry-Config", base64.URLEncoding.EncodeToString([]byte(
		`{"https://index.docker.io/v1/":{"username":"hub","password":"1"},"reg.lan:5000":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("me:2"))+`"}}`)))
	creds := registryConfig(r)
	for host, want := range map[string]string{"registry-1.docker.io": "hub:1", "reg.lan:5000": "me:2", "elsewhere": ":"} {
		if u, p, err := creds(host); err != nil || u+":"+p != want {
			t.Errorf("%s: %s:%s, %v", host, u, p, err)
		}
	}
}
