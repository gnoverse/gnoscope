package httpapi

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gnoverse/gnoscope/pkg/config"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// TestPricesForKeyIsTheDefaultNetworkWhenAbsent is #509: /api/prices,
// /api/holders and /api/address/{addr}/defi all read pricesFor, and an absent
// ?network= must resolve to the same key as naming the default chain, or the
// same quotes are computed and cached twice and the warmer fills the one a
// reader does not read.
//
// The default network's key is seeded fresh, so a handler that asks for it is
// answered from the cache and touches nothing else. One that asks for any
// other key misses, and a miss always leaves an inflight entry behind.
func TestPricesForKeyIsTheDefaultNetworkWhenAbsent(t *testing.T) {
	const def = "mainnet"
	const addr = "g1me00000000000000000000000000000000000"

	sites := []struct {
		name    string
		pattern string
		path    string
		handler func(*API) http.HandlerFunc
	}{
		{"prices", "GET /api/prices", "/api/prices", func(a *API) http.HandlerFunc { return a.HandlePrices }},
		{"holders", "GET /api/holders", "/api/holders", func(a *API) http.HandlerFunc { return a.HandleHolders }},
		{"defi", "GET /api/address/{addr}/defi", "/api/address/" + addr + "/defi", func(a *API) http.HandlerFunc { return a.HandleAddressDefi }},
	}
	spellings := []struct {
		name  string
		query string
	}{
		{"absent", ""},
		{"explicit default", "?network=" + def},
		{"all", "?network=all"},
	}

	db := store.NewTestDB(t)
	for _, site := range sites {
		for _, sp := range spellings {
			t.Run(site.name+"/"+sp.name, func(t *testing.T) {
				resetPriceCache(t)
				seedPrice(def, time.Second)

				a := &API{
					db:       db,
					networks: []config.NetworkConfig{{ID: def}, {ID: "testnet"}},
				}
				mux := http.NewServeMux()
				mux.HandleFunc(site.pattern, site.handler(a))
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest("GET", site.path+sp.query, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}

				assetPrices.mu.Lock()
				var keys []string
				for k := range assetPrices.result {
					keys = append(keys, k)
				}
				for k := range assetPrices.inflight {
					keys = append(keys, "inflight:"+k)
				}
				assetPrices.mu.Unlock()
				sort.Strings(keys)
				if got := strings.Join(keys, ","); got != def {
					t.Errorf("pricesFor keys after %s%s = [%s], want only %q", site.path, sp.query, got, def)
				}
			})
		}
	}
}
