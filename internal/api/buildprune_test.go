package api

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/build"
)

func TestBuildPruneFilter(t *testing.T) {
	req := func(f string) (func(build.Usage) bool, error) {
		return buildPruneFilter(httptest.NewRequest("POST", "/build/prune?filters="+url.QueryEscape(f), nil))
	}
	if _, err := req(`{"nope":["x"]}`); err == nil {
		t.Error("unknown filter accepted")
	}
	old := build.Usage{ID: "abc", Kind: "mount", Created: time.Now().Add(-48 * time.Hour)}
	young := build.Usage{ID: "def", Kind: "step", Created: time.Now()}
	for f, want := range map[string][2]bool{
		`{"until":["24h"]}`:             {true, false},
		`{"type":["exec.cachemount"]}`:  {true, false},
		`{"id":["de"]}`:                 {false, true},
		`{"inuse":["true"]}`:            {false, false},
		`{"private":["true"]}`:          {true, true},
		`{"until":["1h"],"id":["abc"]}`: {true, false},
	} {
		m, err := req(f)
		if err != nil {
			t.Fatal(f, err)
		}
		if got := [2]bool{m(old), m(young)}; got != want {
			t.Errorf("%s: %v, want %v", f, got, want)
		}
	}
}
