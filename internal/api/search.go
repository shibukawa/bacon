package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/image"
)

// searchResult is an entry of GET /images/search.
type searchResult struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	StarCount   int    `json:"star_count"`
	IsOfficial  bool   `json:"is_official"`
	IsAutomated bool   `json:"is_automated"`
}

// hubIndex is where Docker Hub answers searches.
var hubIndex = "https://index.docker.io"

// imagesSearch is GET /images/search (docker search): the search API of the
// registry's index, Docker Hub's unless the term names a registry. Docker Hub
// is asked through the configured mirrors first, as dockerd does.
func (s *Server) imagesSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	term := q.Get("term")
	if term == "" {
		writeErr(w, badRequest("search term is required"))
		return
	}
	limit := 25
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, badRequest(fmt.Sprintf("limit %s is outside the range of [1, 100]", v)))
			return
		}
		limit = n
	}
	filters, err := parseFilters(q.Get("filters"))
	if err != nil {
		writeErr(w, badRequest("invalid filters: "+err.Error()))
		return
	}
	minStars, official, automated := 0, -1, -1
	for k, vals := range filters {
		for _, v := range vals {
			switch k {
			case "stars":
				n, err := strconv.Atoi(v)
				if err != nil {
					writeErr(w, badRequest(fmt.Sprintf("invalid filter 'stars=%s'", v)))
					return
				}
				minStars = max(minStars, n)
			case "is-official", "is-automated":
				b, err := strconv.ParseBool(v)
				if err != nil {
					writeErr(w, badRequest(fmt.Sprintf("invalid filter '%s=%s'", k, v)))
					return
				}
				if k == "is-official" {
					official = map[bool]int{false: 0, true: 1}[b]
				} else {
					automated = map[bool]int{false: 0, true: 1}[b]
				}
			default:
				writeErr(w, badRequest(fmt.Sprintf("invalid filter '%s'", k)))
				return
			}
		}
	}

	// A first part with a dot or a port, or localhost, names a registry.
	var indexes []string
	query := term
	if first, rest, ok := strings.Cut(term, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") &&
		image.RegistryHost(first) != "registry-1.docker.io" {
		base, _, err := image.BaseURL(r.Context(), first)
		if err != nil {
			writeErr(w, err)
			return
		}
		indexes, query = []string{base}, rest
	} else {
		if first, rest, ok := strings.Cut(term, "/"); ok && image.RegistryHost(first) == "registry-1.docker.io" && strings.Contains(first, ".") {
			query = rest // docker.io/nginx
		}
		indexes = append(image.CurrentRegistryConfig().Mirrors, hubIndex)
	}
	user, secret := "", ""
	if creds := registryAuth(r); creds != nil {
		user, secret, _ = creds("")
	}
	var results []searchResult
	var lastErr error
	for _, base := range indexes {
		if results, lastErr = searchIndex(r.Context(), base, query, limit, user, secret); lastErr == nil {
			break
		}
	}
	if lastErr != nil {
		writeErr(w, &apiError{500, lastErr.Error()})
		return
	}
	out := []searchResult{}
	for _, x := range results {
		if x.StarCount < minStars || official >= 0 && x.IsOfficial != (official == 1) || automated >= 0 && x.IsAutomated != (automated == 1) {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, x)
	}
	writeJSON(w, 200, out)
}

// searchIndex asks the search API of an index (scheme://host).
func searchIndex(ctx context.Context, base, query string, limit int, user, secret string) ([]searchResult, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	t, err := image.Transport(u.Host)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/v1/search?"+url.Values{"q": {query}, "n": {strconv.Itoa(limit)}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if user != "" {
		req.SetBasicAuth(user, secret)
	}
	resp, err := (&http.Client{Transport: t}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("search at %s: %s %s", u.Host, resp.Status, strings.TrimSpace(string(b)))
	}
	var v struct {
		Results []searchResult `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&v); err != nil {
		return nil, fmt.Errorf("search at %s: %w", u.Host, err)
	}
	return v.Results, nil
}
