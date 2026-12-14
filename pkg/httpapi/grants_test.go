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
	"github.com/gnoverse/gnoscope/pkg/grants"
	"github.com/gnoverse/gnoscope/pkg/indexer"
	"github.com/gnoverse/gnoscope/pkg/store"
)

const (
	grantA      = "g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg"
	grantB      = "g17dvvky49vjqj6a4cjhwcvzctteqjm9stee000h"
	grantSender = "g1vtq652dk2tdznznxdn0m9jsmuruq0wlvtqfhz8"
	grantFrom   = "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3"
)

// grantsTestGasPrice is what the stubbed gnoland1 answers to auth/gasprice.
const grantsTestGasPrice = `{"gas":"1000","price":"1ugnot"}`

// grantsTestHead is the stubbed gnoland1 head, past the first grant batch.
const grantsTestHead = grantsFirstBatchHeight + 1000

// grantsTestPay gives the pay network a verified RPC with its storage price,
// head and balances stubbed, and, when indexed > 0, a send index whose last
// send is at that height (an unrelated send, received by nobody measured).
// The test's own probe must still answer auth/gasprice.
func grantsTestPay(t *testing.T, a *API, db *store.DB, indexed, head int) {
	t.Helper()
	a.setRPCVerified(grantsPayNetwork, "fake://gnoland1")
	priceCache.mu.Lock()
	priceCache.by[grantsPayNetwork] = priceCacheEntry{price: 100, source: "chain", fetched: time.Now()}
	priceCache.mu.Unlock()
	grantsChainHead = func(context.Context, string) (int, error) { return head, nil }
	grantsBalance = func(context.Context, string, string) (string, error) { return "1000000ugnot", nil }
	// The sending account's sequence follows the index unless a test says
	// otherwise: every tx it signed is an indexed bank send.
	grantsAccountSeq = func(_ context.Context, _, addr string) (int64, error) { return db.TxsFrom(grantsPayNetwork, addr) }
	grantsReadsReset()
	t.Cleanup(func() {
		grantsReadsReset()
		grantsAccountSeq = grantsAccountSeqLive
		priceCache.mu.Lock()
		delete(priceCache.by, grantsPayNetwork)
		priceCache.mu.Unlock()
		grantsChainHead = func(ctx context.Context, rpcURL string) (int, error) {
			_, h, err := rpcStatus(ctx, rpcURL)
			return h, err
		}
		grantsBalance = fetchBalanceErr
	})
	if indexed > 0 {
		const other = "g1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"
		if err := db.InsertBankSend(grantsPayNetwork, "IDX", indexed, time.Now().UTC().Format(time.RFC3339), other, other, "1ugnot", true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrantsPage(t *testing.T) {
	db := store.NewTestDB(t)
	nets := []config.NetworkConfig{{ID: grantsSourceNetwork}, {ID: grantsPayNetwork}}
	db.SetConfiguredNetworks(nets)
	a := NewAPI(db, map[string]*indexer.Client{}, nets, analyzer.NewAnalyzer(db))
	a.setRPCVerified(grantsSourceNetwork, "fake://onyx")
	grantsTestPay(t, a, db, grantsTestHead-1, grantsTestHead)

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
		case path == "auth/gasprice":
			return grantsTestGasPrice, nil
		case path == "vm/qrender" && data == "gno.land/r/b/broken:":
			return "", &abciError{Err: "Render not declared"}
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

// grantsTestAPI is an API with both networks configured and the onyx RPC
// verified, and a snapshot owing grantA 50 GNOT installed as fresh.
func grantsTestAPI(t *testing.T) (*API, *store.DB) {
	t.Helper()
	db := store.NewTestDB(t)
	nets := []config.NetworkConfig{{ID: grantsSourceNetwork}, {ID: grantsPayNetwork}}
	db.SetConfiguredNetworks(nets)
	a := NewAPI(db, map[string]*indexer.Client{}, nets, analyzer.NewAnalyzer(db))
	a.setRPCVerified(grantsSourceNetwork, "fake://onyx")
	grantsState.mu.Lock()
	grantsState.snap = &grantsSnapshot{Creators: []grantCreator{{Addr: grantA, CostUgnot: 1}}, At: time.Now(), GasPriceGas: 1000, GasPriceUgnot: 1}
	grantsState.running, grantsState.lastForced, grantsState.lastStart = false, time.Time{}, time.Time{}
	grantsState.mu.Unlock()
	t.Cleanup(func() {
		grantsState.mu.Lock()
		grantsState.snap, grantsState.lastForced, grantsState.lastStart = nil, time.Time{}, time.Time{}
		grantsState.mu.Unlock()
	})
	return a, db
}

// A send index that is empty, short of the first batch, or lagging the head
// would read received as 0 and pay everyone again: no script, both ways.
func TestGrantsStaleIndex(t *testing.T) {
	for _, tc := range []struct {
		name          string
		indexed, head int
		want          int // format=sh status
	}{
		{"empty index", 0, grantsTestHead, 409},
		{"index short of the first batch", grantsFirstBatchHeight - 1, grantsFirstBatchHeight + 5, 409},
		{"index lags the head", grantsTestHead - grantsMaxIndexLag - 1, grantsTestHead, 409},
		{"head unknown", grantsTestHead, 0, 409},
		{"index at the lag bound", grantsTestHead - grantsMaxIndexLag, grantsTestHead, 200},
		{"index at the head", grantsTestHead, grantsTestHead, 200},
		{"index ahead of a lagging rpc", grantsTestHead + 3, grantsTestHead, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, db := grantsTestAPI(t)
			grantsTestPay(t, a, db, tc.indexed, tc.head)
			stale := tc.want != 200
			if got := grantsIndexStale(tc.indexed, tc.head) != ""; got != stale {
				t.Errorf("grantsIndexStale(%d, %d) stale = %v, want %v", tc.indexed, tc.head, got, stale)
			}

			rec := httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
			if rec.Code != tc.want {
				t.Errorf("script status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if stale && !strings.Contains(rec.Body.String(), "send index") && !strings.Contains(rec.Body.String(), "chain head") {
				t.Errorf("refusal does not say why: %q", rec.Body)
			}

			rec = httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
			page := rec.Body.String()
			if got := strings.Contains(page, "#!/usr/bin/env bash"); got == stale {
				t.Errorf("page shows a script = %v with a stale index = %v", got, stale)
			}
			if got := strings.Contains(page, "Send index stale"); got != stale {
				t.Errorf("stale banner shown = %v, want %v", got, stale)
			}
			if want := fmt.Sprintf("send index at height %d", tc.indexed); !strings.Contains(page, want) {
				t.Errorf("page lacks %q", want)
			}
			if tc.head > 0 && !strings.Contains(page, fmt.Sprintf("chain head %d", tc.head)) {
				t.Errorf("page lacks the chain head %d", tc.head)
			}
		})
	}
}

// On a quiet chain the last send is far below the head while the sync is
// current: the walked-through cursor carries the index to the head. A stale or
// missing cursor still refuses.
func TestGrantsWalkedThroughCursor(t *testing.T) {
	lastSend := grantsFirstBatchHeight + 1 // far below grantsTestHead
	for _, tc := range []struct {
		name   string
		cursor int // 0: none stored
		want   int
	}{
		{"no cursor", 0, 409},
		{"cursor stale", grantsTestHead - grantsMaxIndexLag - 1, 409},
		{"cursor at the lag bound", grantsTestHead - grantsMaxIndexLag, 200},
		{"cursor near head", grantsTestHead - 2, 200},
		{"cursor below last send", lastSend - 1, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, db := grantsTestAPI(t)
			grantsTestPay(t, a, db, lastSend, grantsTestHead)
			if tc.cursor > 0 {
				if err := db.SetCallsWalkedThrough(grantsPayNetwork, tc.cursor); err != nil {
					t.Fatal(err)
				}
			}
			rec := httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
			if rec.Code != tc.want {
				t.Errorf("script status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
		})
	}
}

// A failed send write leaves the highest stored row, and the cursor, where they
// were: only the re-walk floor says a send below them may be missing. With the
// index otherwise current, a floor withholds the script both ways; cleared, the
// same index allows it.
func TestGrantsRewalkFloor(t *testing.T) {
	lastSend := grantsFirstBatchHeight + 1
	for _, tc := range []struct {
		name    string
		floor   int  // 0: none set
		cleared bool // floor set, then cleared as a clean walk does
		want    int
	}{
		{"no floor", 0, false, 200},
		{"floor present", lastSend + 5, false, 409},
		{"floor cleared", lastSend + 5, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, db := grantsTestAPI(t)
			grantsTestPay(t, a, db, lastSend, grantsTestHead)
			if err := db.SetCallsWalkedThrough(grantsPayNetwork, grantsTestHead-2); err != nil {
				t.Fatal(err)
			}
			if tc.floor > 0 {
				if err := db.LowerCallsRewalkFloor(grantsPayNetwork, tc.floor); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cleared {
				if err := db.ClearCallsRewalkFloor(grantsPayNetwork, nil); err != nil {
					t.Fatal(err)
				}
			}
			stale := tc.want != 200

			rec := httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
			if rec.Code != tc.want {
				t.Errorf("script status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if stale && !strings.Contains(rec.Body.String(), fmt.Sprintf("above height %d", tc.floor)) {
				t.Errorf("refusal does not name the floor: %q", rec.Body)
			}

			// The form page itself answers 200; it withholds the script and
			// shows the stale banner.
			rec = httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
			page := rec.Body.String()
			if rec.Code != 200 {
				t.Fatalf("page status %d: %s", rec.Code, page)
			}
			if got := strings.Contains(page, "#!/usr/bin/env bash"); got == stale {
				t.Errorf("page shows a script = %v with a re-walk floor = %v", got, stale)
			}
			if got := strings.Contains(page, "Send index stale"); got != stale {
				t.Errorf("stale banner shown = %v, want %v", got, stale)
			}
		})
	}
}

// ?refresh=1 starts a measurement at most once per grantsRefreshMinInterval,
// whoever asks; inside the window the page shows the snapshot with a note.
func TestGrantsRefreshThrottle(t *testing.T) {
	a, db := grantsTestAPI(t)
	grantsTestPay(t, a, db, grantsTestHead, grantsTestHead)
	measured := 0
	var mu sync.Mutex
	grantsProbe = func(_ context.Context, _, path, _ string) (string, error) {
		if path == "auth/gasprice" {
			mu.Lock()
			measured++
			mu.Unlock()
			return grantsTestGasPrice, nil
		}
		return "ok", nil
	}
	t.Cleanup(func() { grantsProbe = fetchABCIQuery })
	t0 := time.Now()
	now := t0
	grantsNow = func() time.Time { return now }
	t.Cleanup(func() { grantsNow = time.Now })
	settle := func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			grantsState.mu.Lock()
			running := grantsState.running
			grantsState.mu.Unlock()
			if !running {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("measurement did not finish")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return measured }

	for _, step := range []struct {
		after     time.Duration
		throttled bool
		measures  int // measurements started so far
	}{
		{0, false, 1},
		{time.Minute, true, 1},
		{grantsRefreshMinInterval - time.Second, true, 1},
		{grantsRefreshMinInterval + time.Second, false, 2},
		{grantsRefreshMinInterval + 2*time.Minute, true, 2},
	} {
		now = t0.Add(step.after)
		if got := a.ensureGrants(true) > 0; got != step.throttled {
			t.Errorf("at +%s: throttled = %v, want %v", step.after, got, step.throttled)
		}
		settle()
		if got := count(); got != step.measures {
			t.Errorf("at +%s: %d measurements, want %d", step.after, got, step.measures)
		}
	}

	rec := httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?refresh=1", nil))
	page := rec.Body.String()
	settle()
	if count() != 2 {
		t.Errorf("a throttled page load measured again: %d", count())
	}
	for _, want := range []string{"at most once every 10m0s", `<meta name="robots" content="noindex,nofollow">`, `href="?refresh=1" rel="nofollow"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, `href="?refresh=1">`) {
		t.Error("a refresh link without rel=nofollow")
	}
	if got := rec.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag = %q", got)
	}
}

// A gas price that does not come from gnoland1 is a default: the
// measurement is incomplete and no script is built from it.
func TestGrantsGasPriceIncomplete(t *testing.T) {
	oldBase, oldAttempts := probeBackoffBase, probeAttempts
	probeBackoffBase, probeAttempts = time.Microsecond, 2
	t.Cleanup(func() { probeBackoffBase, probeAttempts = oldBase, oldAttempts })
	for _, tc := range []struct {
		name       string
		noPay      bool
		answer     string
		err        error
		incomplete bool
	}{
		{"read", false, grantsTestGasPrice, nil, false},
		{"no gnoland1 rpc", true, "", nil, true},
		{"503 past retries", false, "", &rpcStatusError{Status: 503}, true},
		{"definitive abci error", false, "", &abciError{Err: "unknown request"}, true},
		{"unreadable", false, "nope", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, db := grantsTestAPI(t)
			if !tc.noPay {
				grantsTestPay(t, a, db, grantsTestHead, grantsTestHead)
			}
			grantsProbe = func(_ context.Context, _, path, _ string) (string, error) {
				if path == "auth/gasprice" {
					return tc.answer, tc.err
				}
				return "ok", nil
			}
			t.Cleanup(func() { grantsProbe = fetchABCIQuery })
			snap, err := a.measureGrants(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Contains(strings.Join(snap.Incomplete, "\n"), "gas price")
			if got != tc.incomplete {
				t.Errorf("gas price incomplete = %v, want %v: %q", got, tc.incomplete, snap.Incomplete)
			}
			if tc.noPay && !strings.Contains(strings.Join(snap.Incomplete, "\n"), "storage price") {
				t.Errorf("no gnoland1 rpc, storage price not marked incomplete: %q", snap.Incomplete)
			}
		})
	}
}

// Any successful send in a tx carrying the grant memo counts as received,
// whoever signed it, on top of the senders; a send matching both counts once.
func TestGrantsReceivedMemo(t *testing.T) {
	db := store.NewTestDB(t)
	const unlisted = "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"
	when := time.Now().UTC().Format(time.RFC3339)
	// M1 memo from an unlisted key: counts. M2 memo and a listed sender:
	// counts once. M3 no memo, unlisted: no. M4 memo but failed: no. M5
	// another memo: no.
	for _, s := range []struct {
		hash, from, to, amount string
		ok                     bool
	}{
		{"M1", unlisted, grantA, "100000000ugnot", true},
		{"M2", grantSender, grantA, "50000000ugnot", true},
		{"M3", unlisted, grantB, "7000000ugnot", true},
		{"M4", unlisted, grantB, "9000000ugnot", false},
		{"M5", unlisted, grantB, "3000000ugnot", true},
	} {
		if err := db.InsertBankSend(grantsPayNetwork, s.hash, 10, when, s.from, s.to, s.amount, s.ok); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpsertTxMemos(grantsPayNetwork, []store.TxMemoRow{
		{Hash: "M1", Memo: grants.Memo, BlockHeight: 10},
		{Hash: "M2", Memo: grants.Memo, BlockHeight: 10},
		{Hash: "M4", Memo: grants.Memo, BlockHeight: 10},
		{Hash: "M5", Memo: "something else", BlockHeight: 10},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		senders []string
		memo    string
		a, b    int64
	}{
		{"senders only", []string{grantSender}, "", 50_000_000, 0},
		{"memo only", nil, grants.Memo, 150_000_000, 0},
		{"both, counted once", []string{grantSender}, grants.Memo, 150_000_000, 0},
		{"unlisted key listed", []string{unlisted}, grants.Memo, 150_000_000, 10_000_000},
	} {
		got, err := db.GrantsReceived(grantsPayNetwork, tc.senders, tc.memo)
		if err != nil {
			t.Fatal(err)
		}
		if got[grantA] != tc.a || got[grantB] != tc.b {
			t.Errorf("%s: received %v, want %s %d, %s %d", tc.name, got, grantA, tc.a, grantB, tc.b)
		}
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

// Batch-00 lands at H, batch-01 times out and lands at H+1, the index has
// only seen H: From's sequence is one ahead of the sends indexed from it, and
// the next list would pay batch-01 again. No script, both forms, until they
// match; the script that is served pins the sequence.
func TestGrantsSequenceGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sent   int   // txs with bank sends from From in the index
		seq    int64 // From's sequence on the chain
		seqErr bool
		want   int
		banner string
	}{
		{"index one short of the sequence", 1, 2, false, 409, "is at sequence 2"},
		{"index matches the sequence", 2, 2, false, 200, ""},
		{"never signed", 0, 0, false, 200, ""},
		{"sequence unreadable", 1, 0, true, 409, "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, db := grantsTestAPI(t)
			grantsTestPay(t, a, db, grantsTestHead, grantsTestHead)
			for i := 0; i < tc.sent; i++ {
				// to someone not on the list, success or not: both use a sequence
				if err := db.InsertBankSend(grantsPayNetwork, fmt.Sprintf("F%d", i), grantsTestHead-1, "", grantFrom, grantB, "1ugnot", i%2 == 0); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			grantsAccountSeq = func(context.Context, string, string) (int64, error) {
				reads++
				if tc.seqErr {
					return 0, fmt.Errorf("429")
				}
				return tc.seq, nil
			}
			rec := httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
			if rec.Code != tc.want {
				t.Fatalf("script status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
			if tc.want == 200 && !strings.Contains(rec.Body.String(), fmt.Sprintf("SEQ0=%d\n", tc.seq)) {
				t.Errorf("script does not pin sequence %d", tc.seq)
			}
			if tc.banner != "" && !strings.Contains(rec.Body.String(), tc.banner) {
				t.Errorf("refusal %q lacks %q", rec.Body, tc.banner)
			}
			rec = httptest.NewRecorder()
			a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
			page := rec.Body.String()
			if got := strings.Contains(page, "#!/usr/bin/env bash"); got != (tc.want == 200) {
				t.Errorf("page shows a script = %v, want %v", got, tc.want == 200)
			}
			if got := strings.Contains(page, "Sending address out of step"); got != (tc.want != 200) {
				t.Errorf("out-of-step banner = %v, want %v", got, tc.want != 200)
			}
			// Two loads, two reads when allowing: a cached value never allows.
			if tc.want == 200 && reads != 2 {
				t.Errorf("sequence reads = %d over two allowing loads, want 2", reads)
			}
			if tc.want == 409 && !tc.seqErr && reads != 1 {
				t.Errorf("sequence reads = %d over two refusing loads, want 1 (cached)", reads)
			}
		})
	}
}

// A cached sequence that would refuse is used; one that would allow is read
// again, and the fresh value decides.
func TestGrantsSequenceCacheOnlyRefuses(t *testing.T) {
	grantsReadsReset()
	t.Cleanup(grantsReadsReset)
	chain := int64(3)
	grantsAccountSeq = func(context.Context, string, string) (int64, error) { return chain, nil }
	t.Cleanup(func() { grantsAccountSeq = grantsAccountSeqLive })
	ctx := context.Background()
	if s, _ := grantsFromSequence(ctx, "r", grantFrom, 3); s != 3 {
		t.Fatalf("first read = %d", s)
	}
	chain = 4 // batch-01 landed after the first read
	if s, _ := grantsFromSequence(ctx, "r", grantFrom, 3); s != 4 {
		t.Errorf("cached 3 equals sent 3 and allowed without a fresh read: got %d, want 4", s)
	}
	chain = 5
	if s, _ := grantsFromSequence(ctx, "r", grantFrom, 5); s != 4 {
		t.Errorf("cached 4 refuses sent 5 and is used: got %d, want 4", s)
	}
}

// The head read is cached grantsReadTTL.
func TestGrantsHeadCached(t *testing.T) {
	grantsReadsReset()
	t.Cleanup(grantsReadsReset)
	n := 0
	grantsChainHead = func(context.Context, string) (int, error) { n++; return 100 + n, nil }
	t.Cleanup(func() {
		grantsChainHead = func(ctx context.Context, rpcURL string) (int, error) {
			_, h, err := rpcStatus(ctx, rpcURL)
			return h, err
		}
	})
	for i := 0; i < 3; i++ {
		if h, err := grantsHead(context.Background(), "r"); err != nil || h != 101 {
			t.Errorf("head = %d, %v; want 101 from the cache", h, err)
		}
	}
	if n != 1 {
		t.Errorf("head read %d times in %s, want 1", n, grantsReadTTL)
	}
}

// An incomplete or failed measurement is not rerun by every page load: an
// automatic rerun waits grantsRefreshMinInterval after the last start.
func TestGrantsAutoRerunThrottle(t *testing.T) {
	a, _ := grantsTestAPI(t)
	t0 := time.Now()
	now := t0
	grantsNow = func() time.Time { return now }
	t.Cleanup(func() { grantsNow = time.Now })
	// No packages and no pay RPC: a measurement that starts ends at once.
	settle := func() {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; {
			grantsState.mu.Lock()
			running := grantsState.running
			grantsState.mu.Unlock()
			if !running {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("measurement did not finish")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Cleanup(settle)
	for _, tc := range []struct {
		name   string
		snap   *grantsSnapshot
		after  time.Duration // since the last start
		starts bool
	}{
		{"incomplete, 3 min after", &grantsSnapshot{At: t0.Add(-3 * time.Minute), Incomplete: []string{"x"}}, 3 * time.Minute, false},
		{"failed (no snapshot), 1 min after", nil, time.Minute, false},
		{"incomplete, past the window", &grantsSnapshot{At: t0.Add(-11 * time.Minute), Incomplete: []string{"x"}}, grantsRefreshMinInterval + time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grantsState.mu.Lock()
			grantsState.snap, grantsState.running, grantsState.lastErr = tc.snap, false, "rate limited"
			grantsState.lastStart = now.Add(-tc.after)
			before := grantsState.lastStart
			grantsState.mu.Unlock()
			a.ensureGrants(false)
			grantsState.mu.Lock()
			started := grantsState.lastStart != before
			grantsState.mu.Unlock()
			settle()
			if started != tc.starts {
				t.Errorf("started = %v, want %v", started, tc.starts)
			}
		})
	}
}
