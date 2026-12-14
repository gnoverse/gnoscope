package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gnoverse/gnoscope/pkg/analyzer"
	"github.com/gnoverse/gnoscope/pkg/config"
	"github.com/gnoverse/gnoscope/pkg/indexer"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// A probe that the RPC rate-limits must never drop a realm: only the chain's
// own answer may. Retried 429s count the realm; 429s past the retries leave
// the row incomplete and the script refused; a definitive not-found drops it.
func TestGrantsRateLimited(t *testing.T) {
	oldBase, oldAttempts := probeBackoffBase, probeAttempts
	probeBackoffBase, probeAttempts = time.Microsecond, 3
	t.Cleanup(func() { probeBackoffBase, probeAttempts = oldBase, oldAttempts })

	limited := func() error {
		return &rpcStatusError{Status: http.StatusTooManyRequests, RetryAfter: time.Microsecond, Body: `{"message":"too many requests"}`}
	}
	const target = "gno.land/r/a/game/v2"
	for _, tc := range []struct {
		name       string
		probe      string // the probe that fails for target
		fails      int    // how many times; -1 forever
		err        func() error
		creators   int
		incomplete int
		script     int // HTTP status of format=sh
	}{
		{"429 then success counts the realm", "vm/qrender", 1, limited, 1, 0, 200},
		{"503 twice on qstorage then success", "vm/qstorage", 2, func() error { return &rpcStatusError{Status: 503} }, 1, 0, 200},
		{"timeout then success", "vm/qrender", 1, func() error { return context.DeadlineExceeded }, 1, 0, 200},
		{"429 forever: incomplete, no script", "vm/qrender", -1, limited, 1, 1, 409},
		{"429 forever on qstorage: incomplete", "vm/qstorage", -1, limited, 1, 1, 409},
		{"definitive not found drops the realm", "vm/qrender", -1, func() error {
			return &abciError{Err: "InvalidPkgPathError", Log: "package not found"}
		}, 0, 0, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.NewTestDB(t)
			nets := []config.NetworkConfig{{ID: grantsSourceNetwork}, {ID: grantsPayNetwork}}
			db.SetConfiguredNetworks(nets)
			a := NewAPI(db, map[string]*indexer.Client{}, nets, analyzer.NewAnalyzer(db))
			a.setRPCVerified(grantsSourceNetwork, "fake://onyx")
			grantsTestPay(t, a, db, grantsTestHead, grantsTestHead)
			when := time.Now().UTC().Format(time.RFC3339)
			if err := db.UpsertPackage(grantsSourceNetwork, target, "x", grantA, "T2", 20, when, true, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQL().Exec(`INSERT INTO transactions (network, tx_hash, block_height, gas_used, success) VALUES ('onyx', 'T2', 20, 3000000, 1)`); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			calls := 0
			grantsProbe = func(_ context.Context, _, path, data string) (string, error) {
				if path == "auth/gasprice" {
					return grantsTestGasPrice, nil
				}
				if path == tc.probe && strings.HasPrefix(data, target) {
					mu.Lock()
					calls++
					n := calls
					mu.Unlock()
					if tc.fails < 0 || n <= tc.fails {
						return "", tc.err()
					}
				}
				if path == "vm/qstorage" {
					return "storage: 600000, deposit: 60000000", nil
				}
				return "ok", nil
			}
			t.Cleanup(func() { grantsProbe = fetchABCIQuery })

			snap, err := a.measureGrants(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Creators) != tc.creators {
				t.Fatalf("creators = %+v, want %d", snap.Creators, tc.creators)
			}
			if len(snap.Incomplete) != tc.incomplete {
				t.Fatalf("incomplete = %q, want %d", snap.Incomplete, tc.incomplete)
			}
			if tc.fails < 0 && !isDefinitive(tc.err()) && calls != probeAttempts {
				t.Errorf("probed %d times, want %d attempts", calls, probeAttempts)
			}
			if tc.fails < 0 && isDefinitive(tc.err()) && calls != 1 {
				t.Errorf("a definitive answer was retried: %d calls", calls)
			}
			if tc.creators == 1 && tc.incomplete == 0 {
				if got, want := snap.Creators[0].CostUgnot, int64(3000+60_000_000); got != want {
					t.Errorf("cost = %d, want %d", got, want)
				}
			}
			if tc.incomplete > 0 {
				c := snap.Creators[0]
				if c.CostUgnot != 0 || len(c.Incomplete) != 1 || c.Incomplete[0] != target {
					t.Errorf("incomplete creator = %+v", c)
				}
				if grantsFresh(&grantsSnapshot{At: time.Now().Add(-3 * time.Minute), Incomplete: snap.Incomplete}, time.Now()) {
					t.Error("an incomplete measurement is cached past its short TTL")
				}
			}

			grantsState.mu.Lock()
			grantsState.snap, grantsState.running = snap, false
			grantsState.mu.Unlock()
			t.Cleanup(func() { grantsState.mu.Lock(); grantsState.snap = nil; grantsState.mu.Unlock() })

			rec := httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
			if rec.Code != tc.script {
				t.Errorf("script status = %d, want %d: %s", rec.Code, tc.script, rec.Body)
			}
			if tc.incomplete > 0 && !strings.Contains(rec.Body.String(), "incomplete") {
				t.Errorf("refusal does not say why: %q", rec.Body)
			}

			rec = httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
			page := rec.Body.String()
			banner := fmt.Sprintf("Incomplete measurement: %d probes", tc.incomplete)
			if got := strings.Contains(page, banner); got != (tc.incomplete > 0) {
				t.Errorf("banner %q shown = %v", banner, got)
			}
			if tc.incomplete > 0 && (strings.Contains(page, "#!/usr/bin/env bash") || !strings.Contains(page, "refresh=1")) {
				t.Error("incomplete page shows a script or no refresh link")
			}
		})
	}
}

func TestFetchABCIQueryStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		header     string
		body       string
		definitive bool
		retryAfter time.Duration
	}{
		{"429 json body", 429, "7", `{"message":"too many requests"}`, false, 7 * time.Second},
		{"502 html", 502, "", "<html>bad gateway</html>", false, 0},
		{"abci error is definitive", 200, "", `{"result":{"response":{"Log":"not found","ResponseBase":{"Error":{"@type":"/vm.InvalidPkgPathError"}}}}}`, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			_, err := fetchABCIQuery(context.Background(), srv.URL, "vm/qrender", "gno.land/r/x:")
			if err == nil {
				t.Fatal("no error")
			}
			if isDefinitive(err) != tc.definitive {
				t.Errorf("definitive = %v for %v", !tc.definitive, err)
			}
			var se *rpcStatusError
			if errors.As(err, &se) && se.RetryAfter != tc.retryAfter {
				t.Errorf("RetryAfter = %s, want %s", se.RetryAfter, tc.retryAfter)
			}
			if !tc.definitive && probeDelay(1, err) != max(tc.retryAfter, probeBackoffBase) && tc.retryAfter != 0 {
				t.Errorf("Retry-After not honoured: %s", probeDelay(1, err))
			}
		})
	}
	if d := parseRetryAfter("3600", time.Now()); probeDelay(1, &rpcStatusError{Status: 429, RetryAfter: d}) != probeRetryAfterMax {
		t.Error("a huge Retry-After is not capped")
	}
}
