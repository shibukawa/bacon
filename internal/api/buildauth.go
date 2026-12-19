package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/shibukawa/bacon/internal/image"
)

// registryConfig reads X-Registry-Config, which the classic POST /build gets
// instead of X-Registry-Auth: the logins of the client for all registries, as
// base64 JSON of a map from registry address to AuthConfig. The addresses
// are named as docker login names them ("https://index.docker.io/v1/",
// "myreg:5000").
func registryConfig(r *http.Request) (image.Credentials, error) {
	h := r.Header.Get("X-Registry-Config")
	if h == "" {
		return nil, nil
	}
	var b []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.URLEncoding, base64.RawURLEncoding, base64.StdEncoding, base64.RawStdEncoding} {
		if b, err = enc.DecodeString(h); err == nil {
			break
		}
	}
	if err != nil {
		return nil, badRequest("invalid X-Registry-Config: " + err.Error())
	}
	var m map[string]authConfig
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, badRequest("invalid X-Registry-Config: " + err.Error())
	}
	logins := map[string][2]string{}
	for addr, a := range m {
		if a.ServerAddress != "" && addr == "" {
			addr = a.ServerAddress
		}
		if user, secret := a.login(); user != "" || secret != "" {
			logins[image.RegistryHost(addr)] = [2]string{user, secret}
		}
	}
	if len(logins) == 0 {
		return nil, nil
	}
	return func(host string) (string, string, error) {
		l := logins[image.RegistryHost(host)]
		return l[0], l[1], nil
	}, nil
}
