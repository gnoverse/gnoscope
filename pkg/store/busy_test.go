package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gnoverse/gnoscope/pkg/config"
)

// TestConcurrentWritersNeverSeeBusy is #527: at startup every network's syncer
// writes to the one SQLite file at once, and production logged 81 writes a day
// lost to "database is locked (5) (SQLITE_BUSY)" from a single process.
//
// The database is opened the way main.go opens it (NewDB on a file path, with
// the startup ANALYZE still running) and hammered from several goroutines per
// network, mixing the writers from the logs (InternProposer, UpsertUser) with
// batch writers and the rollup rebuild, which holds the write slot longest.
// Every write must land: SQLite has one writer slot, and a writer that reaches
// it without going through writeMu races the others there instead of queueing.
func TestConcurrentWritersNeverSeeBusy(t *testing.T) {
	if testing.Short() {
		t.Skip("hammers a real SQLite file")
	}
	db, err := NewDB(filepath.Join(t.TempDir(), "busy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	networks := []string{"onyx", "topaz", "jade", "ruby"}
	var cfg []config.NetworkConfig
	for _, n := range networks {
		cfg = append(cfg, config.NetworkConfig{ID: n})
	}
	db.SetConfiguredNetworks(cfg)

	const iterations = 150
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	record := func(what string, err error) {
		if err == nil {
			return
		}
		mu.Lock()
		errs = append(errs, fmt.Errorf("%s: %w", what, err))
		mu.Unlock()
	}

	// A rollup rebuild on production data: ~32s holding writeMu and SQLite's
	// write slot, against a busy_timeout of 5s. Stood in for by a write
	// transaction held open a little past the timeout, taken the way
	// RefreshRollups takes it.
	wg.Add(1)
	go func() {
		defer wg.Done()
		db.writeMu.Lock()
		defer db.writeMu.Unlock()
		tx, err := db.db.Begin()
		if err != nil {
			record("slow rollup", err)
			return
		}
		defer tx.Rollback() //nolint:errcheck
		if _, err := tx.Exec(`DELETE FROM users WHERE 0`); err != nil {
			record("slow rollup", err)
			return
		}
		time.Sleep(5500 * time.Millisecond)
		record("slow rollup", tx.Commit())
	}()

	for _, n := range networks {
		n := n
		wg.Add(5)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				_, err := db.InternProposer(n, fmt.Sprintf("g1proposer%d", i%20))
				record("intern proposer", err)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				record("store user", db.UpsertUser(n, User{
					Name: fmt.Sprintf("user%d", i), Address: fmt.Sprintf("g1user%d", i),
					TxHash: fmt.Sprintf("tx%d", i), BlockHeight: i, BlockTime: "2026-11-30T00:00:00Z",
				}))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				rows := make([]BalanceRow, 50)
				for j := range rows {
					rows[j] = BalanceRow{Address: fmt.Sprintf("g1bal%d", j), Amount: fmt.Sprintf("%dugnot", i*j), Height: i}
				}
				record("balances", db.UpsertBalances(n, rows))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				record("token transfer", db.InsertTokenTransfer(n, fmt.Sprintf("tx%d", i), 0, TokenTransfer{
					Token: "gno.land/r/demo/foo20", From: "g1a", To: "g1b", Value: 1,
					BlockHeight: i, BlockTime: "2026-11-30T00:00:00Z",
				}))
				record("transaction", db.UpsertTransaction(n, fmt.Sprintf("tx%d", i), i, "2026-11-30T00:00:00Z", 1, 2, 3, true))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations/15; i++ {
				record("rollups", db.RefreshRollups())
			}
		}()
	}
	wg.Wait()

	busy := 0
	for _, err := range errs {
		if strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked") {
			busy++
			if busy <= 5 {
				t.Errorf("lost write: %v", err)
			}
		} else {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if busy > 0 {
		t.Fatalf("%d writes lost to SQLITE_BUSY; want 0", busy)
	}
}
