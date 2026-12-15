package httpapi

// The hidden /grants page: Gnome Tavern gas grants, next batch.
//
// For every address that published packages on the testnet it measures what
// publishing its working packages cost, the grant that cost earns on the
// 2026-12-11 rule (pkg/grants), what the address already received on mainnet
// from the grant senders, and writes the gnokey script that pays the rest.
//
// Not in the rail or the NAV table on purpose: it is an operator's tool. It is
// server-rendered with html/template, so nothing on-chain reaches the page
// unescaped, and it needs no change to the SPA.

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/gnoverse/gnoscope/pkg/grants"
)

// GrantsPath is the page's route.
const GrantsPath = "/grants"

const (
	grantsSourceNetwork  = "onyx"     // where the realms were published
	grantsPayNetwork     = "gnoland1" // where grants are paid
	grantsMeasureTTL     = 30 * time.Minute
	grantsIncompleteTTL  = 2 * time.Minute // an incomplete measurement is stale soon; reruns are still throttled (lastStart)
	grantsMeasureTimeout = 15 * time.Minute
	grantsConcurrency    = 8

	// grantsBalanceConcurrency: the balance column is informational, and a
	// burst of mainnet reads gets the whole host blocked by rpc.gno.land.
	grantsBalanceConcurrency = 2

	// grantsRefreshMinInterval: ?refresh=1 is unauthenticated and one run is
	// thousands of Onyx probes plus hundreds of mainnet reads, so a forced
	// remeasure starts at most once per interval per server, whoever asks.
	grantsRefreshMinInterval = 10 * time.Minute

	// grantsFirstBatchHeight: the second tx of the first grant batch on
	// gnoland1 (2026-12-11). A send index short of it has not seen the batch.
	grantsFirstBatchHeight = 2209211

	// grantsMaxIndexLag: how far the send index (max of the last call/send and
	// the walked-through cursor, which a quiet chain keeps near the head) may
	// trail the gnoland1 head and still back a script, in blocks: two 30s
	// SyncAll periods (main.go ticker) at 3.51 s/block (rpc.gno.land, blocks
	// 2285873..2286873 spanned 3511 s on 2026-12-14), 60/3.51 = 17.1, so 18.
	grantsMaxIndexLag = 18
)

// grantsDefaultSenders: the gnokey account the first batch was sent from on
// 2026-12-11, found by memo "Gnome Tavern gas grant" on the mainnet indexer:
// two txs at heights 2209208 (100 MsgSend, 5,400 GNOT) and 2209211 (75,
// 4,250 GNOT). Then the marketing Adena address that funded it, listed in
// case it ever paid directly.
var grantsDefaultSenders = []string{
	"g1vtq652dk2tdznznxdn0m9jsmuruq0wlvtqfhz8",
	"g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3",
}

const grantsDefaultFunder = "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3"

// grantMeasure is the per-package part that costs RPC round trips.
type grantPkgMeasure struct {
	Path       string
	IsRealm    bool
	Working    bool
	Bytes      int64
	GasUsed    int64
	TxHash     string
	CostUgnot  int64
	ProbeError string
	// Incomplete: a probe failed transiently (429, 5xx, timeout) even after
	// retries, so whether the package works is unknown. Never Working.
	Incomplete bool
}

type grantCreator struct {
	Addr       string
	Packages   []grantPkgMeasure // counted packages only
	CostUgnot  int64
	Balance    string   // mainnet coin string, "" when unknown
	Incomplete []string // latest packages whose measurement did not get through
}

type grantsSnapshot struct {
	// Incomplete has one line per probe that was still failing transiently
	// after retries. Non-empty: the totals are lower bounds, no script.
	Incomplete     []string
	Creators       []grantCreator
	Probes         int // RPC round trips the measurement made
	Took           time.Duration
	At             time.Time
	GasPriceGas    int64
	GasPriceUgnot  int64
	StoragePrice   int64
	StorageSource  string
	LatestPackages int
	AllPackages    int
}

type grantsJob struct {
	mu      sync.Mutex
	snap    *grantsSnapshot
	running bool
	lastErr string

	// lastForced: when the last ?refresh=1 started a measurement.
	lastForced time.Time
	// lastStart: when any measurement last started. An automatic rerun (an
	// incomplete or failed one, usually rate limited) waits
	// grantsRefreshMinInterval after it, like a forced one.
	lastStart time.Time
	done      atomic.Int64
	total     atomic.Int64
}

var grantsState grantsJob

// grantsNow is swapped in tests.
var grantsNow = time.Now

// ensureGrants starts a measurement when there is none or it is stale. A
// forced one inside grantsRefreshMinInterval of the last forced one is
// demoted to a normal load: throttled is then how long until the next.
func (a *API) ensureGrants(force bool) (throttled time.Duration) {
	g := &grantsState
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running {
		return 0
	}
	now := grantsNow()
	if force && !g.lastForced.IsZero() {
		if wait := grantsRefreshMinInterval - now.Sub(g.lastForced); wait > 0 {
			force, throttled = false, wait
		}
	}
	if !force && grantsFresh(g.snap, now) {
		return throttled
	}
	// Not fresh: an incomplete or failed measurement was most likely rate
	// limited, and each rerun is hundreds of mainnet reads. Automatic reruns
	// get the forced one's window. A complete snapshot goes stale only after
	// grantsMeasureTTL, past this window already.
	if !force && !g.lastStart.IsZero() && now.Sub(g.lastStart) < grantsRefreshMinInterval {
		return throttled
	}
	if force {
		g.lastForced = now
	}
	g.lastStart = now
	g.running = true
	g.done.Store(0)
	g.total.Store(0)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), grantsMeasureTimeout)
		defer cancel()
		snap, err := a.measureGrants(ctx)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.running = false
		if err != nil {
			g.lastErr = err.Error()
			log.Printf("grants: measurement failed: %v", err)
			return
		}
		g.lastErr = ""
		g.snap = snap
		log.Printf("grants: measured %d creators, %d probes, %s", len(snap.Creators), snap.Probes, snap.Took.Round(time.Millisecond))
	}()
	return throttled
}

// grantsFresh: a complete snapshot is kept grantsMeasureTTL, an incomplete
// one only grantsIncompleteTTL, so the next page load after that remeasures.
func grantsFresh(s *grantsSnapshot, now time.Time) bool {
	if s == nil {
		return false
	}
	ttl := grantsMeasureTTL
	if len(s.Incomplete) > 0 {
		ttl = grantsIncompleteTTL
	}
	return now.Sub(s.At) < ttl
}

var storageBytesRe = regexp.MustCompile(`storage:\s*(\d+)`)

// parseQStorage reads the byte count out of vm/qstorage's
// "storage: 1278609, deposit: 127860900".
func parseQStorage(s string) (int64, bool) {
	m := storageBytesRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

// parseGasPrice reads auth/gasprice, `{"gas":"1000","price":"1ugnot"}`.
func parseGasPrice(s string) (gas, ugnot int64, ok bool) {
	var v struct{ Gas, Price string }
	if json.Unmarshal([]byte(s), &v) != nil {
		return 0, 0, false
	}
	g, err1 := strconv.ParseInt(v.Gas, 10, 64)
	p, err2 := strconv.ParseInt(strings.TrimSuffix(v.Price, "ugnot"), 10, 64)
	if err1 != nil || err2 != nil || g <= 0 || !strings.HasSuffix(v.Price, "ugnot") {
		return 0, 0, false
	}
	return g, p, true
}

// grantsProbe, grantsBalance and grantsChainHead are swapped in tests.
var (
	grantsProbe     = fetchABCIQuery
	grantsBalance   = fetchBalanceErr
	grantsChainHead = func(ctx context.Context, rpcURL string) (int, error) {
		_, h, err := rpcStatus(ctx, rpcURL)
		return h, err
	}
)

// grantsAccountSeq reads an account's sequence on the pay chain. A body the
// decoder does not recognise is an error, not sequence 0: 0 could match an
// empty send index and allow a script. Swapped in tests.
var grantsAccountSeq = grantsAccountSeqLive

func grantsAccountSeqLive(ctx context.Context, rpcURL, addr string) (int64, error) {
	raw, err := fetchABCIQuery(ctx, rpcURL, "auth/accounts/"+addr, "")
	if err != nil {
		return 0, err
	}
	acct, err := decodeAccount(raw)
	if err != nil {
		return 0, err
	}
	if body := strings.TrimSpace(raw); !acct.Exists && body != "" && body != "null" {
		return 0, fmt.Errorf("unrecognised auth/accounts answer for %s", addr)
	}
	return acct.Sequence, nil // no account: never signed, sequence 0
}

// grantsReadTTL: the head and sequence reads are cached this long, so a page
// load is not one uncached rpc.gno.land call each.
const grantsReadTTL = 20 * time.Second

type grantsCachedRead struct {
	v  int64
	at time.Time
}

// grantsReads caches the head per RPC and the sequence per RPC and address.
var grantsReads = struct {
	mu   sync.Mutex
	head map[string]grantsCachedRead
	seq  map[string]grantsCachedRead
}{head: map[string]grantsCachedRead{}, seq: map[string]grantsCachedRead{}}

func grantsReadsReset() {
	grantsReads.mu.Lock()
	grantsReads.head = map[string]grantsCachedRead{}
	grantsReads.seq = map[string]grantsCachedRead{}
	grantsReads.mu.Unlock()
}

func grantsCached(m map[string]grantsCachedRead, key string) (int64, bool) {
	grantsReads.mu.Lock()
	defer grantsReads.mu.Unlock()
	c, ok := m[key]
	if !ok || time.Since(c.at) >= grantsReadTTL {
		return 0, false
	}
	return c.v, true
}

func grantsStore(m map[string]grantsCachedRead, key string, v int64) {
	grantsReads.mu.Lock()
	m[key] = grantsCachedRead{v: v, at: time.Now()}
	grantsReads.mu.Unlock()
}

// grantsHead is the pay chain head, cached grantsReadTTL. Failures are not
// cached.
func grantsHead(ctx context.Context, rpcURL string) (int, error) {
	if v, ok := grantsCached(grantsReads.head, rpcURL); ok {
		return int(v), nil
	}
	h, err := grantsChainHead(ctx, rpcURL)
	if err != nil {
		return 0, err
	}
	grantsStore(grantsReads.head, rpcURL, int64(h))
	return h, nil
}

// grantsFromSequence is addr's sequence, for comparison with sent, the
// number of txs the index holds from it. A cached value may only refuse:
// one that differs from sent is returned as is, one that equals it is read
// again, so a script is only ever allowed on a fresh read.
func grantsFromSequence(ctx context.Context, rpcURL, addr string, sent int64) (int64, error) {
	key := rpcURL + " " + addr
	if v, ok := grantsCached(grantsReads.seq, key); ok && v != sent {
		return v, nil
	}
	s, err := grantsAccountSeq(ctx, rpcURL, addr)
	if err != nil {
		return 0, err
	}
	grantsStore(grantsReads.seq, key, s)
	return s, nil
}

// grantsSeqMismatch says why From's sequence cannot back a script, "" when
// it can: every tx From signed must be a bank send in the index, or a batch
// that landed after the index was read would be paid again.
func grantsSeqMismatch(from string, seq, sent int64) string {
	if seq == sent {
		return ""
	}
	return fmt.Sprintf("%s is at sequence %d on %s but the send index holds %d transactions with bank sends from it: %d signed transactions are not accounted for, and one may be a batch that landed late. An address that ever signed anything other than bank sends never matches, and that refusal is on purpose: use a key that only pays grants", from, seq, grantsPayNetwork, sent, seq-sent)
}

// grantsIndexStale says why the pay network's send index cannot back a
// script, "" when it can. indexed is the last indexed call or send height,
// head the chain's latest height (0: unknown).
func grantsIndexStale(indexed, head int) string {
	switch {
	case indexed < grantsFirstBatchHeight:
		return fmt.Sprintf("the %s send index is at height %d, short of the first grant batch at %d: what was already paid is unknown", grantsPayNetwork, indexed, grantsFirstBatchHeight)
	case head <= 0:
		return fmt.Sprintf("the %s chain head could not be read, so how far behind the send index (height %d) is is unknown", grantsPayNetwork, indexed)
	case head-indexed > grantsMaxIndexLag:
		return fmt.Sprintf("the %s send index is at height %d, %d blocks behind the head %d (at most %d allowed): sends in those blocks would be paid again", grantsPayNetwork, indexed, head-indexed, head, grantsMaxIndexLag)
	}
	return ""
}

func (a *API) measureGrants(ctx context.Context) (*grantsSnapshot, error) {
	start := time.Now()
	g := &grantsState
	src := a.rpcURLFor(grantsSourceNetwork)
	pay := a.rpcURLFor(grantsPayNetwork)
	if src == "" {
		return nil, fmt.Errorf("no verified RPC endpoint for %s", grantsSourceNetwork)
	}
	snap := &grantsSnapshot{GasPriceGas: 1000, GasPriceUgnot: 1}
	var probes atomic.Int64
	// probe retries transient failures; each attempt counts as a round trip.
	probe := func(ctx context.Context, rpc, path, data string) (string, error) {
		return withRetry(ctx, func() (string, error) {
			probes.Add(1)
			return grantsProbe(ctx, rpc, path, data)
		})
	}
	var incMu sync.Mutex
	incomplete := func(what string, err error) {
		incMu.Lock()
		snap.Incomplete = append(snap.Incomplete, what+": "+err.Error())
		incMu.Unlock()
	}
	// Both prices must come from the chain: a default is a guess, and a
	// script built on a guess pays the wrong amounts. Any failure, no RPC
	// at all included, marks the measurement incomplete, so no script.
	if pay == "" {
		incomplete("gas price", fmt.Errorf("no verified RPC endpoint for %s, default %d ugnot per %d gas used", grantsPayNetwork, snap.GasPriceUgnot, snap.GasPriceGas))
	} else if s, err := probe(ctx, pay, "auth/gasprice", ""); err != nil {
		incomplete("gas price", err)
	} else if gas, p, ok := parseGasPrice(s); ok {
		snap.GasPriceGas, snap.GasPriceUgnot = gas, p
	} else {
		incomplete("gas price", fmt.Errorf("unreadable auth/gasprice %q", s))
	}
	snap.StoragePrice, snap.StorageSource = a.storagePriceFor(ctx, grantsPayNetwork)
	if snap.StorageSource != "chain" {
		// The mainnet param is set: "default" here means the read failed, and
		// storagePriceFor cached that. Drop it so the next measurement asks again.
		priceCache.mu.Lock()
		delete(priceCache.by, grantsPayNetwork)
		priceCache.mu.Unlock()
		incomplete("storage price", fmt.Errorf("vm:p:storage_price not read from %s, default %d used", grantsPayNetwork, snap.StoragePrice))
	}

	rows, err := a.db.GrantPackages(grantsSourceNetwork)
	if err != nil {
		return nil, err
	}
	snap.AllPackages = len(rows)
	byPath := map[string]int{}
	pk := make([]grants.Pkg, len(rows))
	for i, r := range rows {
		byPath[r.Path] = i
		pk[i] = grants.Pkg{Path: r.Path, Creator: r.Creator, Height: r.Height, IsRealm: r.IsRealm}
	}
	latest := grants.Latest(pk)
	snap.LatestPackages = len(latest)

	// Pass 1: every latest realm, Render("") and storage.
	measured := map[string]*grantPkgMeasure{}
	var mu sync.Mutex
	run := func(list []grants.Pkg, realm bool) error {
		g.total.Add(int64(len(list)))
		eg, ectx := errgroup.WithContext(ctx)
		eg.SetLimit(grantsConcurrency)
		for _, p := range list {
			eg.Go(func() error {
				defer g.done.Add(1)
				if ectx.Err() != nil {
					return ectx.Err()
				}
				m := &grantPkgMeasure{Path: p.Path, IsRealm: realm}
				// A package has no Render to call: existence is vm/qfile
				// answering for its directory.
				exist, data := "vm/qrender", p.Path+":"
				if !realm {
					exist, data = "vm/qfile", p.Path
				}
				// Only the chain's own answer may drop a package; a query that
				// did not get through leaves it incomplete.
				fail := func(path string, err error) {
					m.ProbeError = path + ": " + err.Error()
					if !isDefinitive(err) {
						m.Incomplete = true
						incomplete(path+" "+p.Path, err)
					}
				}
				if _, err := probe(ectx, src, exist, data); err != nil {
					fail(exist, err)
				} else if s, err := probe(ectx, src, "vm/qstorage", p.Path); err != nil {
					fail("vm/qstorage", err)
				} else if b, parsed := parseQStorage(s); !parsed {
					fail("vm/qstorage", fmt.Errorf("unreadable answer %q", s))
				} else {
					m.Bytes, m.Working = b, true
				}
				mu.Lock()
				measured[p.Path] = m
				mu.Unlock()
				return nil
			})
		}
		return eg.Wait()
	}
	var realms []grants.Pkg
	for _, p := range latest {
		if p.IsRealm {
			realms = append(realms, p)
		}
	}
	if err := run(realms, true); err != nil {
		return nil, err
	}

	// Pass 2: a latest p/ package counts when a working latest realm of the
	// same creator imports it, and it exists (vm/qstorage answers).
	latestByPath := map[string]grants.Pkg{}
	for _, p := range latest {
		latestByPath[p.Path] = p
	}
	wanted := map[string]bool{}
	var libs []grants.Pkg
	for _, p := range realms {
		// An incomplete realm's libraries are measured too: the realm may
		// well count once a refresh gets through.
		if m := measured[p.Path]; !m.Working && !m.Incomplete {
			continue
		}
		for _, imp := range rows[byPath[p.Path]].Imports {
			l, ok := latestByPath[imp]
			if ok && !l.IsRealm && l.Creator == p.Creator && !wanted[imp] {
				wanted[imp] = true
				libs = append(libs, l)
			}
		}
	}
	if err := run(libs, false); err != nil {
		return nil, err
	}

	// Roll up per creator. Gas is per transaction: charge each tx once.
	by := map[string]*grantCreator{}
	seenTx := map[string]bool{}
	for _, p := range latest {
		m := measured[p.Path]
		if m != nil && m.Incomplete {
			c := by[p.Creator]
			if c == nil {
				c = &grantCreator{Addr: p.Creator}
				by[p.Creator] = c
			}
			c.Incomplete = append(c.Incomplete, p.Path)
			continue
		}
		if m == nil || !m.Working {
			continue
		}
		r := rows[byPath[p.Path]]
		m.TxHash = r.TxHash
		if !seenTx[r.TxHash] {
			seenTx[r.TxHash] = true
			m.GasUsed = r.GasUsed
		}
		m.CostUgnot = m.GasUsed*snap.GasPriceUgnot/snap.GasPriceGas + m.Bytes*snap.StoragePrice
		c := by[p.Creator]
		if c == nil {
			c = &grantCreator{Addr: p.Creator}
			by[p.Creator] = c
		}
		c.Packages = append(c.Packages, *m)
		c.CostUgnot += m.CostUgnot
	}

	// Mainnet balance per creator, for the page's balance column.
	addrs := make([]string, 0, len(by))
	for a := range by {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	if pay != "" {
		g.total.Add(int64(len(addrs)))
		eg, ectx := errgroup.WithContext(ctx)
		eg.SetLimit(grantsBalanceConcurrency)
		for _, addr := range addrs {
			eg.Go(func() error {
				defer g.done.Add(1)
				// Informational only (the due amount does not use it): a
				// balance still failing after retries shows as unknown.
				bal, err := withRetry(ectx, func() (string, error) {
					probes.Add(1)
					return grantsBalance(ectx, addr, pay)
				})
				if err == nil {
					mu.Lock()
					by[addr].Balance = bal
					mu.Unlock()
				}
				return nil
			})
		}
		_ = eg.Wait()
	}
	for _, a := range addrs {
		snap.Creators = append(snap.Creators, *by[a])
	}
	sort.Strings(snap.Incomplete)
	snap.Probes = int(probes.Load())
	snap.At = time.Now()
	snap.Took = time.Since(start)
	return snap, nil
}

// grantRow is one line of the page.
type grantRow struct {
	Addr      string
	Realms    []string
	CostUgnot int64
	Due       int64
	Received  int64
	Delta     int64
	Balance   string
	// Incomplete lists packages whose probes never got through: cost, due
	// and delta are then lower bounds.
	Incomplete []string
}

// grantRows applies the rule to a snapshot and what was received.
func grantRows(snap *grantsSnapshot, received map[string]int64) []grantRow {
	out := make([]grantRow, 0, len(snap.Creators))
	for _, c := range snap.Creators {
		r := grantRow{Addr: c.Addr, CostUgnot: c.CostUgnot, Received: received[c.Addr], Balance: c.Balance, Incomplete: c.Incomplete}
		for _, p := range c.Packages {
			r.Realms = append(r.Realms, p.Path)
		}
		r.Due = grants.Due(c.CostUgnot)
		r.Delta = grants.Delta(r.Due, r.Received)
		out = append(out, r)
	}
	return out
}

func sortGrantRows(rows []grantRow, key string, desc bool) {
	less := func(i, j int) bool {
		a, b := rows[i], rows[j]
		switch key {
		case "realms":
			if len(a.Realms) != len(b.Realms) {
				return len(a.Realms) < len(b.Realms)
			}
		case "cost":
			if a.CostUgnot != b.CostUgnot {
				return a.CostUgnot < b.CostUgnot
			}
		case "due":
			if a.Due != b.Due {
				return a.Due < b.Due
			}
		case "received":
			if a.Received != b.Received {
				return a.Received < b.Received
			}
		case "delta":
			if a.Delta != b.Delta {
				return a.Delta < b.Delta
			}
		}
		return a.Addr < b.Addr
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if desc {
			return less(j, i)
		}
		return less(i, j)
	})
}

// splitAddrs reads a list of addresses separated by commas, spaces or
// newlines, keeping only valid ones.
func splitAddrs(s string) (ok, bad []string) {
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		if !grants.AddrRe.MatchString(f) {
			bad = append(bad, f)
			continue
		}
		if !seen[f] {
			seen[f] = true
			ok = append(ok, f)
		}
	}
	return ok, bad
}

func gnotString(ugnot int64) string {
	whole, frac := ugnot/grants.Ugnot, ugnot%grants.Ugnot
	if frac < 0 {
		frac = -frac
	}
	return fmt.Sprintf("%s.%02d", groupThousands(whole), frac/10_000)
}

func groupThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

type grantsView struct {
	Running        bool
	Done, Total    int64
	Err            string
	Snap           *grantsSnapshot
	Rows           []grantRow
	Sort           string
	Desc           bool
	Min            int64
	SendersText    string
	From           string
	Funder         string
	FormErrors     []string
	Incomplete     []string
	TotalCost      int64
	TotalDue       int64
	TotalReceived  int64
	TotalDelta     int64
	PositiveDeltas int
	Script         string
	FundGnot       int64
	Txs            int
	Query          string
	SourceNet      string
	PayNet         string

	// IndexedHeight is the last indexed call or send on PayNet, ChainHead the
	// chain's head (0: unknown). IndexStale, non-empty, withholds the script.
	IndexedHeight int
	ChainHead     int
	IndexStale    string

	// FromSeq is From's sequence on PayNet (HaveSeq: it was read), FromSent
	// the txs with bank sends from it in the index. SeqMismatch, non-empty,
	// withholds the script.
	FromSeq     int64
	HaveSeq     bool
	FromSent    int64
	SeqMismatch string

	// RefreshNote: a ?refresh=1 inside grantsRefreshMinInterval was ignored.
	RefreshNote string
}

// HandleGrants serves GET /grants. Query: sort, desc, min (GNOT), senders,
// from, funder, refresh=1 to remeasure, format=sh for the script alone.
func (a *API) HandleGrants(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	throttled := a.ensureGrants(q.Get("refresh") == "1")

	g := &grantsState
	g.mu.Lock()
	v := grantsView{Running: g.running, Err: g.lastErr, Snap: g.snap, SourceNet: grantsSourceNetwork, PayNet: grantsPayNetwork}
	g.mu.Unlock()
	if throttled > 0 {
		v.RefreshNote = fmt.Sprintf("A forced remeasure runs at most once every %s; the next one is possible in %s. Showing the current measurement.", grantsRefreshMinInterval, throttled.Round(time.Second))
	}
	v.Done, v.Total = g.done.Load(), g.total.Load()

	v.Sort = q.Get("sort")
	if v.Sort == "" {
		v.Sort, v.Desc = "delta", true
	} else {
		v.Desc = q.Get("desc") == "1"
	}
	v.Min, _ = strconv.ParseInt(q.Get("min"), 10, 64)
	sendersText := q.Get("senders")
	if !q.Has("senders") {
		sendersText = strings.Join(grantsDefaultSenders, "\n")
	}
	senders, bad := splitAddrs(sendersText)
	for _, b := range bad {
		v.FormErrors = append(v.FormErrors, fmt.Sprintf("%q is not a gno address, ignored", b))
	}
	v.SendersText = strings.Join(senders, "\n")
	v.From = strings.TrimSpace(q.Get("from"))
	v.Funder = strings.TrimSpace(q.Get("funder"))
	if !q.Has("funder") {
		v.Funder = grantsDefaultFunder
	}
	// What the sending account already paid counts as received, so a page
	// reloaded after a run never asks for the same grant twice.
	if grants.AddrRe.MatchString(v.From) {
		has := false
		for _, s := range senders {
			has = has || s == v.From
		}
		if !has {
			senders = append(senders, v.From)
		}
	} else if v.From != "" {
		v.FormErrors = append(v.FormErrors, "the sending address is not a gno address")
	}

	if v.Snap != nil {
		// Received is only as good as the send index: a fresh or lagging one
		// reads 0 and the script would pay everyone again. Check it against
		// the chain head before trusting it.
		h, err := a.db.LastCallOrSendHeight(r.Context(), grantsPayNetwork)
		if err != nil {
			http.Error(w, "reading the send index height: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if h != nil {
			v.IndexedHeight = *h
		}
		// On a quiet chain the last send sits far below the head while the sync
		// is current; the walked-through cursor is what says so.
		walked, ok, err := a.db.CallsWalkedThrough(grantsPayNetwork)
		if err != nil {
			http.Error(w, "reading the send index cursor: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if ok && walked > v.IndexedHeight {
			v.IndexedHeight = walked
		}
		if pay := a.rpcURLFor(grantsPayNetwork); pay != "" {
			hctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			if head, err := grantsHead(hctx, pay); err == nil {
				v.ChainHead = head
			}
			cancel()
		}
		v.IndexStale = grantsIndexStale(v.IndexedHeight, v.ChainHead)
		// The indexed height is the highest stored row, which a failed send
		// write below it does not lower. The sync leaves a re-walk floor
		// until a clean walk has fetched that height again.
		floor, hasFloor, err := a.db.CallsRewalkFloor(grantsPayNetwork)
		if err != nil {
			http.Error(w, "reading the send index re-walk floor: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if hasFloor && v.IndexStale == "" {
			v.IndexStale = fmt.Sprintf("the send index failed to store a send or memo above height %d and has not re-read it yet", floor)
		}

		// A batch can land after the index was read, or after this page was
		// loaded: a lag inside grantsMaxIndexLag still misses it, and the next
		// list (its recipients, a new list id, a clean state dir) pays it
		// again. From's sequence counts every tx it signed, failed ones too;
		// the index must hold exactly that many from it. The script then
		// checks the chain is still at that sequence before it signs.
		if grants.AddrRe.MatchString(v.From) {
			sent, err := a.db.TxsFrom(grantsPayNetwork, v.From)
			if err != nil {
				http.Error(w, "reading sends from the sending address: "+err.Error(), http.StatusInternalServerError)
				return
			}
			v.FromSent = sent
			pay := a.rpcURLFor(grantsPayNetwork)
			if pay == "" {
				v.SeqMismatch = fmt.Sprintf("no verified RPC endpoint for %s, so the sequence of %s is unknown", grantsPayNetwork, v.From)
			} else {
				sctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				seq, err := grantsFromSequence(sctx, pay, v.From, sent)
				cancel()
				if err != nil {
					v.SeqMismatch = fmt.Sprintf("the sequence of %s on %s could not be read (%v), so whether it signed anything the send index has not seen is unknown", v.From, grantsPayNetwork, err)
				} else {
					v.FromSeq, v.HaveSeq = seq, true
					v.SeqMismatch = grantsSeqMismatch(v.From, seq, sent)
				}
			}
		}

		// Senders are the listed keys plus the from address; on top of them
		// any send in a tx carrying the grant memo counts, whoever signed it,
		// so a batch from a key no longer listed is not paid twice.
		received, err := a.db.GrantsReceived(grantsPayNetwork, senders, grants.Memo)
		if err != nil {
			http.Error(w, "reading grant sends: "+err.Error(), http.StatusInternalServerError)
			return
		}
		all := grantRows(v.Snap, received)
		var pay []grants.Payment
		for _, row := range all {
			v.TotalCost += row.CostUgnot
			v.TotalDue += row.Due
			v.TotalReceived += row.Received
			v.TotalDelta += row.Delta
			if row.Delta > 0 {
				v.PositiveDeltas++
				pay = append(pay, grants.Payment{Addr: row.Addr, Gnot: row.Delta})
			}
			if row.Delta >= v.Min {
				v.Rows = append(v.Rows, row)
			}
		}
		sortGrantRows(v.Rows, v.Sort, v.Desc)
		v.Incomplete = v.Snap.Incomplete
		// No script from partial numbers: an incomplete row's delta is a
		// lower bound, and a batch built on it underpays. None from a stale
		// send index either: its received is too low, and that overpays.
		// None either when From signed something the index does not hold.
		if grants.AddrRe.MatchString(v.From) && len(pay) > 0 && len(v.Incomplete) == 0 && v.IndexStale == "" && v.SeqMismatch == "" && v.HaveSeq {
			plan := grants.Plan{From: v.From, Funder: v.Funder, Payments: pay, Sequence: v.FromSeq}
			if grants.AddrRe.MatchString(v.Funder) || v.Funder == "" {
				s, err := grants.Script(plan)
				if err != nil {
					v.FormErrors = append(v.FormErrors, err.Error())
				} else {
					v.Script = s
					v.FundGnot = plan.FundGnot()
					_, b, _ := plan.Totals()
					v.Txs = len(b)
				}
			} else {
				v.FormErrors = append(v.FormErrors, "the funding address is not a gno address")
			}
		}
	}

	if q.Get("format") == "sh" {
		if n := len(v.Incomplete); n > 0 {
			http.Error(w, fmt.Sprintf("no script: the measurement is incomplete, %d probes failed transiently (rate limit, 5xx or timeout) after retries, so the amounts due are too low. Load %s?refresh=1 to measure again.", n, GrantsPath), http.StatusConflict)
			return
		}
		if v.IndexStale != "" {
			http.Error(w, "no script: "+v.IndexStale+". What was already received would be read too low and paid again; retry once the index has caught up.", http.StatusConflict)
			return
		}
		if v.SeqMismatch != "" {
			http.Error(w, "no script: "+v.SeqMismatch+".", http.StatusConflict)
			return
		}
		if v.Script == "" {
			http.Error(w, "no script: measurement not ready, no positive delta, or no valid from address", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="gnome-tavern-grants.sh"`)
		_, _ = w.Write([]byte(v.Script))
		return
	}

	keep := r.URL.Query()
	keep.Del("sort")
	keep.Del("desc")
	keep.Del("refresh")
	keep.Del("format")
	v.Query = keep.Encode()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	if err := grantsTmpl.Execute(w, v); err != nil {
		log.Printf("grants: render: %v", err)
	}
}

var grantsTmpl = template.Must(template.New("grants").Funcs(template.FuncMap{
	"gnot":  gnotString,
	"num":   func(n int64) string { return groupThousands(n) },
	"ugnot": func(n int64) string { return gnotString(n * grants.Ugnot) },
	"pct": func(done, total int64) int64 {
		if total == 0 {
			return 0
		}
		return done * 100 / total
	},
	"sortLink": func(v grantsView, key string) string {
		desc := "1"
		if v.Sort == key && v.Desc {
			desc = "0"
		}
		u := "?sort=" + key + "&desc=" + desc
		if v.Query != "" {
			u += "&" + v.Query
		}
		return u
	},
	"arrow": func(v grantsView, key string) string {
		if v.Sort != key {
			return ""
		}
		if v.Desc {
			return " ▼"
		}
		return " ▲"
	},
	"secs": func(d time.Duration) string { return d.Round(100 * time.Millisecond).String() },
}).Parse(grantsHTML))

const grantsHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex,nofollow">
{{if .Running}}<meta http-equiv="refresh" content="5">{{end}}
<title>Gas grants · gnoscope</title>
<style>
body{font:14px/1.45 system-ui,sans-serif;margin:24px;color:#1b1b1b;background:#fafafa}
h1{font-size:20px;margin:0 0 4px} .muted{color:#666} a{color:#0b5cad}
table{border-collapse:collapse;width:100%;margin-top:12px;background:#fff}
th,td{padding:4px 8px;border-bottom:1px solid #e3e3e3;text-align:left;vertical-align:top}
th a{text-decoration:none;color:inherit} td.n,th.n{text-align:right;font-variant-numeric:tabular-nums}
.tiles{display:flex;gap:12px;flex-wrap:wrap;margin:12px 0}
.tile{background:#fff;border:1px solid #e3e3e3;padding:8px 12px;min-width:120px}
.tile b{display:block;font-size:18px}
form{background:#fff;border:1px solid #e3e3e3;padding:12px;margin:12px 0}
label{display:block;margin:6px 0 2px;font-weight:600}
input,textarea{font:13px ui-monospace,monospace;width:100%;max-width:560px;box-sizing:border-box}
pre{background:#111;color:#eee;padding:12px;overflow:auto;max-height:480px;font-size:12px}
.err{color:#a40000} .banner{border:2px solid #a40000;background:#fff3f3;padding:8px 12px;margin:12px 0}
small.p{display:block;color:#666;font:12px ui-monospace,monospace}
@media (prefers-color-scheme:dark){body{background:#151515;color:#ddd}table,.tile,form{background:#1d1d1d;border-color:#333}th,td{border-color:#333}a{color:#7ab7ff}.muted,small.p{color:#999}}
</style></head><body>
<h1>Gnome Tavern gas grants: next batch</h1>
<p class="muted">Published on <b>{{.SourceNet}}</b>, paid on <b>{{.PayNet}}</b>. A grant is max(50, ceil(cost/50)×50) GNOT for the address's working packages, latest version only; the delta is what is still owed, rounded up to 50.</p>
{{if .Running}}<p>Measuring… {{.Done}} of {{.Total}} probes ({{pct .Done .Total}}%). This page refreshes itself.</p>{{end}}
{{if .Err}}<p class="err">Last measurement failed: {{.Err}}</p>{{end}}
{{with .Snap}}<p class="muted">Measured {{.At.UTC.Format "2006-01-02 15:04 UTC"}} in {{secs .Took}}, {{.Probes}} RPC probes, {{.LatestPackages}} latest of {{.AllPackages}} packages. Gas price {{.GasPriceUgnot}} ugnot per {{.GasPriceGas}} gas, storage {{.StoragePrice}} ugnot/byte ({{.StorageSource}}). <a href="?refresh=1" rel="nofollow">Measure again</a></p>{{end}}
{{if .RefreshNote}}<p class="muted">{{.RefreshNote}}</p>{{end}}
{{if .Snap}}<p class="muted">{{.PayNet}} send index at height {{.IndexedHeight}}, chain head {{if .ChainHead}}{{.ChainHead}}{{else}}unknown{{end}}.</p>{{end}}
{{if .IndexStale}}<div class="banner err" role="alert"><b>Send index stale: no script.</b> {{.IndexStale}}. Received amounts would be read too low and paid again. Reload once the index has caught up.</div>{{end}}

{{if .Snap}}
<div class="tiles">
<div class="tile">addresses<b>{{len .Snap.Creators}}</b></div>
<div class="tile">cost, GNOT<b>{{gnot .TotalCost}}</b></div>
<div class="tile">due, GNOT<b>{{num .TotalDue}}</b></div>
<div class="tile">received, GNOT<b>{{gnot .TotalReceived}}</b></div>
<div class="tile">delta, GNOT<b>{{num .TotalDelta}}</b></div>
<div class="tile">positive deltas<b>{{.PositiveDeltas}}</b></div>
</div>
{{end}}

<form method="get">
<input type="hidden" name="sort" value="{{.Sort}}">{{if .Desc}}<input type="hidden" name="desc" value="1">{{end}}
<label for="min">Show rows with a delta of at least (GNOT)</label>
<input id="min" name="min" type="number" step="50" value="{{.Min}}">
<label for="from">Sending gnokey address (signs the batch on {{.PayNet}})</label>
<input id="from" name="from" value="{{.From}}" placeholder="g1…" autocomplete="off">
<label for="funder">Funded from (informational, in the script header)</label>
<input id="funder" name="funder" value="{{.Funder}}">
<label for="senders">Grant senders: sends from these to an address count as received (the sending address is added, and any send in a transaction with memo "Gnome Tavern gas grant" counts whoever signed it)</label>
<textarea id="senders" name="senders" rows="3">{{.SendersText}}</textarea>
<p><button type="submit">Update</button></p>
{{range .FormErrors}}<p class="err">{{.}}</p>{{end}}
</form>

{{if .Incomplete}}
<div class="banner err" role="alert"><b>Incomplete measurement: {{len .Incomplete}} probes failed transiently</b> (rate limit, 5xx or timeout) after retries. Rows marked incomplete are lower bounds, and no script is generated from them. <a href="?refresh=1" rel="nofollow">Measure again</a>
<details><summary>failed probes</summary>{{range .Incomplete}}<small class="p">{{.}}</small>{{end}}</details></div>
{{end}}

{{if .Incomplete}}{{if .Snap}}<p class="err">Script withheld until the measurement is complete.</p>{{end}}
{{else if .IndexStale}}<p class="err">Script withheld until the {{.PayNet}} send index is current.</p>
{{else if .SeqMismatch}}<div class="banner err" role="alert"><b>Sending address out of step: no script.</b> {{if .HaveSeq}}Sequence {{.FromSeq}}, {{.FromSent}} transactions indexed. {{end}}{{.SeqMismatch}}. If a batch was just sent, rerun that script file, or reload once the index has caught up.</div>
{{else if .Script}}
<p><b>Send {{.FundGnot}} GNOT to {{.From}}</b>, then run: {{.PositiveDeltas}} payments, {{num .TotalDelta}} GNOT, {{.Txs}} transactions. <a href="?{{.Query}}&format=sh" rel="nofollow">Download script</a></p>
<pre>{{.Script}}</pre>
{{else if .Snap}}<p class="muted">Fill in the sending gnokey address to get the script for every positive delta.</p>{{end}}

{{if .Snap}}
<table>
<thead><tr>
<th><a href="{{sortLink . "addr"}}">address{{arrow . "addr"}}</a></th>
<th><a href="{{sortLink . "realms"}}">packages{{arrow . "realms"}}</a></th>
<th class="n"><a href="{{sortLink . "cost"}}">cost, GNOT{{arrow . "cost"}}</a></th>
<th class="n"><a href="{{sortLink . "due"}}">due{{arrow . "due"}}</a></th>
<th class="n"><a href="{{sortLink . "received"}}">received{{arrow . "received"}}</a></th>
<th class="n"><a href="{{sortLink . "delta"}}">delta{{arrow . "delta"}}</a></th>
<th>mainnet balance</th>
</tr></thead><tbody>
{{range .Rows}}<tr>
<td><a href="/address/{{.Addr}}?network={{$.SourceNet}}">{{.Addr}}</a><br><a class="muted" href="/address/{{.Addr}}?network={{$.PayNet}}">on {{$.PayNet}}</a></td>
<td>{{len .Realms}}{{range .Realms}}<small class="p">{{.}}</small>{{end}}{{if .Incomplete}}<b class="err">incomplete</b>{{range .Incomplete}}<small class="p err">{{.}} (not measured)</small>{{end}}{{end}}</td>
<td class="n">{{gnot .CostUgnot}}</td>
<td class="n">{{num .Due}}</td>
<td class="n">{{gnot .Received}}</td>
<td class="n"><b>{{num .Delta}}</b></td>
<td>{{if .Balance}}{{.Balance}}{{else}}<span class="muted">unknown</span>{{end}}</td>
</tr>{{else}}<tr><td colspan="7" class="muted">No address matches.</td></tr>{{end}}
</tbody></table>
{{end}}
</body></html>
`
