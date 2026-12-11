package httpapi

import (
	"context"
	"fmt"
	"io"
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

const (
	grantA      = "g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg"
	grantB      = "g17dvvky49vjqj6a4cjhwcvzctteqjm9stee000h"
	grantSender = "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"
	grantFrom   = "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3"
)

func TestGrantsPage(t *testing.T) {
	db := store.NewTestDB(t)
	nets := []config.NetworkConfig{{ID: grantsSourceNetwork}, {ID: grantsPayNetwork}}
	db.SetConfiguredNetworks(nets)
	a := NewAPI(db, map[string]*indexer.Client{}, nets, analyzer.NewAnalyzer(db))
	a.setRPCVerified(grantsSourceNetwork, "fake://onyx")

	when := time.Now().UTC().Format(time.RFC3339)
	for _, p := range []struct {
		path, creator, tx string
		h                 int
		realm             bool
	}{
		{"gno.land/r/a/game", grantA, "T1", 10, true},
		{"gno.land/r/a/game/v2", grantA, "T2", 20, true},
		{"gno.land/p/a/lib", grantA, "T5", 5, false},
		{"gno.land/p/a/unused", grantA, "T6", 6, false},
		{"gno.land/r/b/broken", grantB, "T7", 7, true},
	} {
		if err := db.UpsertPackage(grantsSourceNetwork, p.path, "x", p.creator, p.tx, p.h, when, p.realm, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`INSERT INTO transactions (network, tx_hash, block_height, gas_used, success) VALUES
			('onyx', 'T1', 10, 9000000, 1), ('onyx', 'T2', 20, 3000000, 1), ('onyx', 'T5', 5, 1000000, 1)`,
		`INSERT INTO dependencies (network, package_path, import_path) VALUES
			('onyx', 'gno.land/r/a/game/v2', 'gno.land/p/a/lib')`,
	} {
		if _, err := db.SQL().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.InsertBankSend(grantsPayNetwork, "S1", 1, when, grantSender, grantA, "50000000ugnot", true); err != nil {
		t.Fatal(err)
	}

	var calls []string
	var callsMu sync.Mutex
	grantsProbe = func(_ context.Context, _, path, data string) (string, error) {
		callsMu.Lock()
		calls = append(calls, path+" "+data)
		callsMu.Unlock()
		switch {
		case path == "vm/qrender" && data == "gno.land/r/b/broken:":
			return "", fmt.Errorf("abci error: Render not declared")
		case path == "vm/qstorage" && data == "gno.land/r/a/game/v2":
			return "storage: 600000, deposit: 60000000", nil
		case path == "vm/qstorage" && data == "gno.land/p/a/lib":
			return "storage: 10000, deposit: 1000000", nil
		case path == "vm/qstorage":
			return "storage: 1, deposit: 100", nil
		}
		return "ok", nil
	}
	t.Cleanup(func() { grantsProbe = fetchABCIQuery })

	snap, err := a.measureGrants(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.Contains(c, "gno.land/r/a/game ") || strings.Contains(c, "gno.land/r/a/game:") || strings.Contains(c, "unused") {
			t.Errorf("probed a package that is not latest or not imported: %q", c)
		}
	}
	if len(snap.Creators) != 1 || snap.Creators[0].Addr != grantA {
		t.Fatalf("creators = %+v, want only %s (the other's only realm does not render)", snap.Creators, grantA)
	}
	// 3,000,000 gas at 1 ugnot per 1,000 + 600,000 bytes at 100, plus the
	// imported lib: 1,000,000 gas + 10,000 bytes.
	if got, want := snap.Creators[0].CostUgnot, int64(3000+60_000_000+1000+1_000_000); got != want {
		t.Errorf("cost = %d, want %d", got, want)
	}

	grantsState.mu.Lock()
	grantsState.snap, grantsState.running = snap, false
	grantsState.mu.Unlock()
	t.Cleanup(func() { grantsState.mu.Lock(); grantsState.snap = nil; grantsState.mu.Unlock() })

	rec := httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
	body, _ := io.ReadAll(rec.Body)
	page := string(body)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, page)
	}
	for _, want := range []string{
		"/address/" + grantA + "?network=onyx",
		"/address/" + grantA + "?network=gnoland1",
		"gno.land/p/a/lib",
		grantA + " 50\n", // due 100, received 50: the script pays 50
		"Send 52 GNOT to " + grantFrom,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, grantB) {
		t.Errorf("page lists %s, whose realm does not render", grantB)
	}

	rec = httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&min=100&from="+grantFrom, nil))
	if sh := rec.Body.String(); rec.Code != 200 || !strings.HasPrefix(sh, "#!/usr/bin/env bash") || !strings.Contains(sh, grantA+" 50\n") {
		t.Errorf("script download: %d %q", rec.Code, sh)
	}

	// After the batch is paid from the sending address, a reload owes nothing.
	if err := db.InsertBankSend(grantsPayNetwork, "S2", 2, when, grantFrom, grantA, "50000000ugnot", true); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
	if rec.Code != 409 {
		t.Errorf("after paying, script status = %d, want 409 (nothing left to pay)", rec.Code)
	}
}

func TestParseGrantProbes(t *testing.T) {
	if n, ok := parseQStorage("storage: 1278609, deposit: 127860900"); !ok || n != 1278609 {
		t.Errorf("parseQStorage = %d, %v", n, ok)
	}
	if _, ok := parseQStorage("nope"); ok {
		t.Error("parseQStorage accepted garbage")
	}
	if g, p, ok := parseGasPrice(`{"gas":"1000","price":"1ugnot"}`); !ok || g != 1000 || p != 1 {
		t.Errorf("parseGasPrice = %d %d %v", g, p, ok)
	}
	if _, _, ok := parseGasPrice(`{"gas":"1000","price":"1foo"}`); ok {
		t.Error("parseGasPrice accepted another denom")
	}
	for in, want := range map[int64]string{0: "0.00", 12_345_678: "12.34", 9_650_000_000: "9,650.00"} {
		if got := gnotString(in); got != want {
			t.Errorf("gnotString(%d) = %q, want %q", in, got, want)
		}
	}
}
