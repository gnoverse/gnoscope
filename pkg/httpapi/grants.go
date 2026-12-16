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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/gnoverse/gnoscope/pkg/config"
	"github.com/gnoverse/gnoscope/pkg/grants"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// GrantsPath is the page's route.
const GrantsPath = "/grants"

// grantsPayNetwork is the network id grants are paid on: gnoland1 in the
// default config, but a deployment may name the same chain "mainnet"
// (gnoscope.com does). Reading sends under an id the config does not have
// would read every grant as never received. NewAPI resolves it.
var grantsPayNetwork = "gnoland1"

// grantsPayNetworkIDs are the ids tried, in order, for the mainnet chain.
var grantsPayNetworkIDs = []string{"gnoland1", "mainnet"}

// resolveGrantsPayNetwork picks the configured id of the mainnet chain.
func resolveGrantsPayNetwork(networks []config.NetworkConfig) string {
	for _, id := range grantsPayNetworkIDs {
		for _, n := range networks {
			if n.ID == id {
				return id
			}
		}
	}
	return grantsPayNetworkIDs[0]
}

const (
	grantsSourceNetwork  = "onyx" // where the realms were published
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
	// Builds: the eligibility list's builds naming this address.
	Builds []string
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
	// Query is the page's query, encoded: template.URL, because after "?" in
	// an href html/template escapes a plain string as one value, turning
	// from=g1… into from%3dg1… and dropping every field from the link.
	Query     template.URL
	SourceNet string
	PayNet    string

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

	// Mode is grants.ModeNew or grants.ModeTopup. List is the parsed
	// eligibility list (nil: none, every creator), ListText its input, echoed
	// back so the next submit carries it. Blocked, non-empty, withholds the
	// script and the CSV (a list that did not parse, a bad mode).
	Mode string
	// SkippedTopups: in mode new, the addresses still owed a top-up that the
	// mode leaves out, and what they are owed in GNOT. TopupQuery: this
	// page's query in mode topup.
	SkippedTopups    int
	SkippedTopupGnot int64
	TopupQuery       template.URL
	List             *grants.List
	ListText         string
	Blocked          string
	// With a list: Matched creators it names, AlreadyPaid of them with
	// something received, Unmatched builds naming no testnet deployer,
	// NoWorking matched creators with no working latest realm (nothing due).
	Matched     int
	AlreadyPaid int
	Unmatched   []grants.Build
	NoWorking   []grantRow
	// PayRows: every row of the list (or all), for the CSV.
	PayRows []grantRow
	// TotalWithFees, ugnot: the payments plus the transaction fees.
	TotalWithFees int64

	// SheetConfigured: a review sheet is set in server config. Sheet: the list
	// is the fetched sheet (no list posted), never echoed into the form; its
	// downloads are GET links pinning List.Hash. SheetRows and SheetPassed
	// count its data rows and the ones that passed screening.
	SheetConfigured bool
	Sheet           *grantsSheetState
	SheetRows       int
	SheetPassed     int
	SheetPin        string // "sha:<List.Hash>" when the list is the sheet

	// CutoffText is the cutoff field as given, CutoffInput it in the form a
	// datetime-local field takes. A cutoff keeps only the builds submitted
	// before it (List.SubmittedBefore) and is part of List.Hash.
	CutoffText  string
	CutoffInput string
	// LoadedAt: when this page was built, UTC.
	LoadedAt time.Time

	// Stats: the batch at a glance, display only (grants_stats.go).
	Stats *grantsStats

	// Batches: the grant transactions in the send index, newest first,
	// display only. Complete: the list is measured and nothing is left to
	// pay, so the page says so instead of showing empty steps.
	Batches  []grantBatch
	Complete bool
}

// grantBatch is one grant transaction as the page shows it: Hex is the hash
// as hex, the form explorers use; B64 as gnokey prints it and the indexer
// stores it. Either is "" when the stored hash is not a 32-byte hash.
type grantBatch struct {
	Hex, B64 string
	Height   int64
	Time     string
	From     string
	Payments int
	Ugnot    int64
	Success  bool
}

// grantsTxHashes returns a stored tx hash as hex and as base64. The indexer
// stores base64; a hex one is accepted too.
func grantsTxHashes(h string) (hexs, b64 string) {
	if raw, err := base64.StdEncoding.DecodeString(h); err == nil && len(raw) == 32 {
		return hex.EncodeToString(raw), h
	}
	if raw, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(h), "0x")); err == nil && len(raw) == 32 {
		return hex.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw)
	}
	return "", h
}

func grantBatches(txs []store.GrantTx) []grantBatch {
	out := make([]grantBatch, 0, len(txs))
	for _, t := range txs {
		b := grantBatch{Height: t.Height, From: t.From, Payments: t.Payments, Ugnot: t.Ugnot, Success: t.Success}
		b.Hex, b.B64 = grantsTxHashes(t.TxHash)
		if tm, err := time.Parse(time.RFC3339, t.Time); err == nil {
			b.Time = tm.UTC().Format("2006-01-02 15:04:05 UTC")
		} else {
			b.Time = t.Time
		}
		out = append(out, b)
	}
	return out
}

// grantsMaxBody caps a POST to /grants: the list plus the other fields and
// the multipart framing. It is below grantsMaxMemory, so a multipart upload
// is parsed in memory and never spills to a temporary file.
const (
	grantsMaxBody   = grants.MaxListBytes + 64<<10
	grantsMaxMemory = 2 * grantsMaxBody
)

// grantsForm reads the page's fields: the URL query on GET, query and body on
// POST. The eligibility list is only ever read from a POST body (field list,
// or an uploaded file listfile, which wins when non-empty), so it never lands
// in a URL, an access log or the response cache key.
func grantsForm(w http.ResponseWriter, r *http.Request) (q url.Values, list []byte, status int, err error) {
	if r.Method != http.MethodPost {
		return r.URL.Query(), nil, 0, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, grantsMaxBody)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		err = r.ParseMultipartForm(grantsMaxMemory)
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return nil, nil, http.StatusRequestEntityTooLarge, fmt.Errorf("the form is over %d bytes: the eligibility list may be at most %d bytes", grantsMaxBody, grants.MaxListBytes)
		}
		return nil, nil, http.StatusBadRequest, fmt.Errorf("unreadable form")
	}
	list = []byte(r.PostForm.Get("list"))
	if r.MultipartForm != nil {
		if fhs := r.MultipartForm.File["listfile"]; len(fhs) > 0 && fhs[0].Size > 0 {
			f, err := fhs[0].Open()
			if err != nil {
				return nil, nil, http.StatusBadRequest, fmt.Errorf("unreadable upload")
			}
			defer f.Close()
			b, err := io.ReadAll(io.LimitReader(f, grants.MaxListBytes+1))
			if err != nil {
				return nil, nil, http.StatusBadRequest, fmt.Errorf("unreadable upload")
			}
			list = b
		}
	}
	return r.Form, list, 0, nil
}

// grantsApplyList keeps the rows of the creators the list names, mapping
// its paths to their deployers through the packages table.
func (a *API) grantsApplyList(v *grantsView, all []grantRow, received map[string]int64) ([]grantRow, error) {
	pk, err := a.db.GrantPackages(grantsSourceNetwork)
	if err != nil {
		return nil, err
	}
	creatorOf := make(map[string]string, len(pk))
	isCreator := map[string]bool{}
	for _, p := range pk {
		creatorOf[p.Path] = p.Creator
		isCreator[p.Creator] = true
	}
	res := v.List.Resolve(
		func(p string) (string, bool) { c, ok := creatorOf[p]; return c, ok },
		func(a string) bool { return isCreator[a] },
	)
	v.Unmatched = res.Unmatched
	v.Matched = len(res.Creators)
	out := make([]grantRow, 0, len(res.Creators))
	in := map[string]bool{}
	for _, row := range all {
		if b, ok := res.Creators[row.Addr]; ok {
			row.Builds = b
			out = append(out, row)
			in[row.Addr] = true
		}
	}
	for c, b := range res.Creators {
		if received[c] > 0 {
			v.AlreadyPaid++
		}
		if !in[c] {
			v.NoWorking = append(v.NoWorking, grantRow{Addr: c, Builds: b, Received: received[c]})
		}
	}
	sort.Slice(v.NoWorking, func(i, j int) bool { return v.NoWorking[i].Addr < v.NoWorking[j].Addr })
	return out, nil
}

// csvCell keeps a spreadsheet from reading a cell as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// writeGrantsCSV writes the rows to pay, for the sheet's Message Log.
func writeGrantsCSV(w io.Writer, rows []grantRow) error {
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"address", "builds", "realms counted", "cost GNOT", "due GNOT", "received GNOT", "pay GNOT"})
	for _, r := range rows {
		if r.Delta <= 0 {
			continue
		}
		_ = cw.Write([]string{
			r.Addr,
			csvCell(strings.Join(r.Builds, "; ")),
			csvCell(strings.Join(r.Realms, " ")),
			strings.ReplaceAll(gnotString(r.CostUgnot), ",", ""),
			strconv.FormatInt(r.Due, 10),
			strings.ReplaceAll(gnotString(r.Received), ",", ""),
			strconv.FormatInt(r.Delta, 10),
		})
	}
	cw.Flush()
	return cw.Error()
}

// HandleGrants serves GET and POST /grants. Fields: sort, desc, min (GNOT),
// senders, from, funder, mode (new or topup), refresh=1 to remeasure,
// format=sh for the script alone, format=csv for the rows to pay; on POST
// only, list (or the upload listfile), the batch 2 eligibility list.
func (a *API) HandleGrants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q, listData, status, err := grantsForm(w, r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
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
	// The eligibility list. One that does not parse withholds the script and
	// the CSV: falling back to no list would pay every creator.
	// list=sha:<hash> in the URL is not a list but the pin a download of the
	// review sheet carries: the hash of the list the page was rendered from.
	pin, pinned := strings.CutPrefix(r.URL.Query().Get("list"), grantsSheetPinPrefix)
	if r.Method != http.MethodPost && q.Has("list") && !pinned {
		v.FormErrors = append(v.FormErrors, "the eligibility list is only read from the form (POST), never from the URL: ignored")
	}
	// No list posted and a review sheet configured: the sheet is the list. A
	// posted list or upload overrides it. A sheet that cannot be had withholds
	// the script: falling back to no list would pay every creator.
	v.SheetConfigured = a.grantsSheet != nil
	fromSheet := false
	if len(bytes.TrimSpace(listData)) == 0 && a.grantsSheet != nil {
		f := q.Get("format")
		st := a.grantsSheet.get(q.Get("reload") == "1" && f != "sh" && f != "csv")
		v.Sheet = &st
		switch {
		case st.Copy == nil:
			v.Blocked = "the review sheet could not be fetched (" + st.Err + "): upload its CSV export in step 1"
			v.FormErrors = append(v.FormErrors, v.Blocked)
		case len(bytes.TrimSpace(st.Copy.Data)) == 0:
			v.Blocked = "the review sheet is empty: upload its CSV export in step 1"
			v.FormErrors = append(v.FormErrors, v.Blocked)
		default:
			listData, fromSheet = st.Copy.Data, true
		}
	}
	if len(bytes.TrimSpace(listData)) > 0 {
		if !fromSheet {
			v.ListText = string(listData)
		}
		l, err := grants.ParseList(listData)
		if err != nil {
			v.Blocked = "eligibility list: " + err.Error()
			v.FormErrors = append(v.FormErrors, v.Blocked)
		} else {
			v.List = l
			if fromSheet {
				for _, n := range l.Status {
					v.SheetRows += n
				}
				v.SheetPassed = l.Status[grants.StatusPassed]
			}
		}
	}
	// The cutoff: only builds submitted before it. It changes the list, so
	// it is part of List.Hash, which the script and a download's pin carry.
	// One that cannot be applied withholds the script: ignoring it would pay
	// builds submitted after it.
	if v.CutoffText = strings.TrimSpace(q.Get("cutoff")); v.CutoffText != "" {
		v.CutoffInput = v.CutoffText
		c, ok := grants.ParseUTC(v.CutoffText)
		switch {
		case !ok:
			v.Blocked = fmt.Sprintf("cutoff %q is not a UTC date and time like 2026-12-16 01:00", v.CutoffText)
		case v.List == nil:
			if v.Blocked == "" {
				v.Blocked = "a cutoff needs the screening sheet, and no list is loaded"
			}
		default:
			v.CutoffInput = c.Format("2006-01-02T15:04")
			if err := v.List.SubmittedBefore(c); err != nil {
				v.Blocked = "cutoff: " + err.Error()
			}
		}
		if v.Blocked != "" && (len(v.FormErrors) == 0 || v.FormErrors[len(v.FormErrors)-1] != v.Blocked) {
			v.FormErrors = append(v.FormErrors, v.Blocked)
		}
	}
	if fromSheet && v.List != nil {
		v.SheetPin = grantsSheetPinPrefix + v.List.Hash
	}
	v.LoadedAt = time.Now().UTC()
	v.Mode = q.Get("mode")
	switch {
	case v.Mode == "" && a.grantsMode != "":
		v.Mode = a.grantsMode // server config, GNOSCOPE_GRANTS_MODE
	case v.Mode == "" && v.ListText != "":
		v.Mode = grants.ModeTopup // owner, 2026-12-15: batch 2 also tops up batch 1 recipients
	case v.Mode == "":
		v.Mode = grants.ModeTopup // no list: unchanged behaviour
	case !grants.ValidMode(v.Mode):
		v.Blocked = fmt.Sprintf("mode %q is neither %q nor %q", v.Mode, grants.ModeNew, grants.ModeTopup)
		v.FormErrors = append(v.FormErrors, v.Blocked)
	}
	v.From = strings.TrimSpace(q.Get("from"))
	if !q.Has("from") && a.grantsFrom != "" {
		v.From = a.grantsFrom // server config, GNOSCOPE_GRANTS_FROM
	}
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
		if v.List != nil {
			if all, err = a.grantsApplyList(&v, all, received); err != nil {
				http.Error(w, "reading the packages table: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if v.Mode == grants.ModeNew {
			// One payment per address: anything already received rules it out.
			for i := range all {
				if all[i].Received > 0 {
					if all[i].Delta > 0 {
						v.SkippedTopups++
						v.SkippedTopupGnot += all[i].Delta
					}
					all[i].Delta = 0
				}
			}
		}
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
		v.PayRows = all
		sortGrantRows(v.PayRows, "addr", false)
		if len(pay) > 0 {
			t, _, fee := grants.Plan{Payments: pay}.Totals()
			v.TotalWithFees = t*grants.Ugnot + fee
		}
		// Display only: a failed read leaves the chart empty, never the page.
		now := time.Now().UTC()
		daily, derr := a.db.GrantsReceivedDaily(grantsPayNetwork, senders, grants.Memo, now.AddDate(0, 0, -(grantsDailyDays-1)).Format("2006-01-02"))
		if derr != nil {
			log.Printf("grants: daily sends: %v", derr)
		}
		v.Stats = grantsBuildStats(all, v.Mode, daily, derr, now)
		v.Incomplete = v.Snap.Incomplete
		// Display only, like the chart: a failed read leaves the list empty.
		txs, terr := a.db.GrantTxs(grantsPayNetwork, senders, grants.Memo)
		if terr != nil {
			log.Printf("grants: batches: %v", terr)
		}
		v.Batches = grantBatches(txs)
		v.Complete = len(pay) == 0 && len(all) > 0 && v.SkippedTopups == 0 && len(v.Incomplete) == 0 && v.IndexStale == "" && v.Blocked == ""
		// No script from partial numbers: an incomplete row's delta is a
		// lower bound, and a batch built on it underpays. None from a stale
		// send index either: its received is too low, and that overpays.
		// None either when From signed something the index does not hold.
		// None either from a list that did not parse or a bad mode.
		if grants.AddrRe.MatchString(v.From) && len(pay) > 0 && len(v.Incomplete) == 0 && v.IndexStale == "" && v.SeqMismatch == "" && v.HaveSeq && v.Blocked == "" {
			plan := grants.Plan{From: v.From, Funder: v.Funder, Payments: pay, Sequence: v.FromSeq, Mode: v.Mode}
			if v.List != nil {
				plan.ListHash = v.List.Hash
			}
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

	if f := q.Get("format"); f == "sh" || f == "csv" {
		if v.Blocked != "" {
			http.Error(w, "no "+f+": "+v.Blocked+".", http.StatusConflict)
			return
		}
		// A download of the review sheet must be of the list the page showed:
		// the sheet may have been edited since, and the cache refreshed.
		switch {
		case fromSheet && !pinned:
			http.Error(w, "no "+f+": a download of the review sheet must name the list it was reviewed with (list=sha:<sha256>). Reload "+GrantsPath+" and use its download links.", http.StatusConflict)
			return
		case fromSheet && pin != v.List.Hash:
			http.Error(w, "no "+f+": the review sheet changed since the page was loaded (list sha256 "+pin+" reviewed, "+v.List.Hash+" now). Reload "+GrantsPath+", review the rows again, then download.", http.StatusConflict)
			return
		case pinned && !fromSheet:
			http.Error(w, "no "+f+": the link pins the review sheet (list=sha:…) but the sheet is not the list loaded. Reload "+GrantsPath+".", http.StatusConflict)
			return
		}
	}
	if q.Get("format") == "csv" {
		switch {
		case v.Snap == nil:
			http.Error(w, "no csv: measurement not ready", http.StatusConflict)
		case len(v.Incomplete) > 0:
			http.Error(w, "no csv: the measurement is incomplete, so the amounts due are too low.", http.StatusConflict)
		case v.IndexStale != "":
			http.Error(w, "no csv: "+v.IndexStale+".", http.StatusConflict)
		default:
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="gnome-tavern-grants-`+v.Mode+`.csv"`)
			if err := writeGrantsCSV(w, v.PayRows); err != nil {
				log.Printf("grants: csv: %v", err)
			}
		}
		return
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

	keep := url.Values{}
	for k, vs := range q {
		keep[k] = vs
	}
	keep.Del("list")
	keep.Del("sort")
	keep.Del("desc")
	keep.Del("refresh")
	keep.Del("format")
	keep.Del("reload")
	// Defaults from server config go into the links, so a download names the
	// sender and mode the page showed.
	if !q.Has("from") && a.grantsFrom != "" {
		keep.Set("from", v.From)
	}
	if !q.Has("mode") && a.grantsMode != "" {
		keep.Set("mode", v.Mode)
	}
	v.Query = template.URL(keep.Encode())
	keep.Set("mode", grants.ModeTopup)
	v.TopupQuery = template.URL(keep.Encode())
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
		if v.ListText != "" {
			// A GET link would drop the list, which only travels in a POST.
			return "#"
		}
		desc := "1"
		if v.Sort == key && v.Desc {
			desc = "0"
		}
		u := "?sort=" + key + "&desc=" + desc
		if v.Query != "" {
			u += "&" + string(v.Query)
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
	// listed: a list is in the form, so a GET sort link would drop it.
	"listed": func(v grantsView) bool { return v.ListText != "" },
	"isURL":  func(s string) bool { return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") },
	"total": func(v grantsView) int {
		if v.List == nil {
			return 0
		}
		return len(v.List.Builds)
	},
	// Display only: none of these feed the amounts, the CSV or the script.
	"short":   grantsShortAddr,
	"balance": grantsBalanceGnot,
	"kind":    grantKind,
	"settled": func(rows []grantRow) int {
		n := 0
		for _, r := range rows {
			if r.Delta <= 0 {
				n++
			}
		}
		return n
	},
}).Parse(grantsHTML))

// grantsShortAddr shortens g1abcdefgh…wxyz to g1abcd…wxyz for the table; the
// full address stays in the title, the copy target and the links.
func grantsShortAddr(a string) string {
	if len(a) <= 14 {
		return a
	}
	return a[:6] + "…" + a[len(a)-4:]
}

// grantsBalanceGnot renders a bank balance ("1000000ugnot", possibly among
// other coins) as GNOT; "" when it was not read or holds no ugnot.
func grantsBalanceGnot(s string) string {
	for _, c := range strings.Split(strings.Trim(s, `" `), ",") {
		if n, ok := strings.CutSuffix(strings.TrimSpace(c), "ugnot"); ok {
			if v, err := strconv.ParseInt(n, 10, 64); err == nil {
				return gnotString(v)
			}
		}
	}
	return ""
}

const grantsHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex,nofollow">
{{if .Running}}<meta http-equiv="refresh" content="5">{{end}}
<title>Gas grants · gnoscope</title>
<style>
:root{--bg:#0a0a0a;--bg2:#141414;--bg3:#1e1e1e;--fg:#e0e0e0;--fg2:#888;--accent:#4ecdc4;--green:#51cf66;--red:#ff6b6b;--amber:#ffd93d;--border:#2a2a2a;--mono:'SF Mono','Cascadia Code','Fira Code',monospace;color-scheme:dark}
@media (prefers-color-scheme:light){:root{--bg:#f6f6f4;--bg2:#fff;--bg3:#efefec;--fg:#1b1b1b;--fg2:#6b6b6b;--accent:#0e7f78;--green:#2b8a3e;--red:#c92a2a;--amber:#9a6b00;--border:#e0e0dc;color-scheme:light}}
*{box-sizing:border-box}
body{margin:0;font:14px/1.55 var(--mono);background:var(--bg);color:var(--fg);overflow-wrap:anywhere}
a{color:var(--accent);text-decoration:none} a:hover{text-decoration:underline}
.gt{max-width:1240px;margin:0 auto;padding:28px 20px 64px;display:flex;flex-direction:column;gap:22px}
h1{font-size:22px;font-weight:600;margin:0} h2{font-size:16px;font-weight:600;margin:0} h3{font-size:14px;font-weight:600;margin:20px 0 4px}
p{margin:0}
.lede{margin-top:8px;max-width:78ch} .sub{margin-top:8px;font-size:12px;color:var(--fg2)} .muted{color:var(--fg2)}
.sub .btn{margin-left:6px}
.card{background:var(--bg2);border:1px solid var(--border);border-radius:8px;padding:18px;min-width:0}
.kpis{display:grid;grid-template-columns:repeat(auto-fit,minmax(190px,1fr));gap:12px}
.cap{font-size:11px;color:var(--fg2);text-transform:uppercase;letter-spacing:.06em}
.big{font-size:26px;font-weight:600;font-variant-numeric:tabular-nums;margin-top:4px;line-height:1.2}
.big small{font-size:13px;font-weight:400;color:var(--fg2)}
.note{font-size:12px;color:var(--fg2);margin-top:4px}
.card.hl{border-color:var(--accent)} .card.hl .big{color:var(--accent)}
.card.warn{border-color:var(--amber)} .card.warn .big{color:var(--amber)}
.step{display:flex;align-items:baseline;gap:10px;flex-wrap:wrap}
.step .no{font-size:11px;text-transform:uppercase;letter-spacing:.06em;color:var(--accent);border:1px solid var(--accent);border-radius:999px;padding:1px 9px;white-space:nowrap}
.field{display:flex;flex-direction:column;gap:4px;margin-top:16px;max-width:640px}
.field label,.field .lbl{font-weight:600}
.help{font-size:12px;color:var(--fg2)}
input,textarea,select{font:13px var(--mono);color:var(--fg);background:var(--bg);border:1px solid var(--border);border-radius:6px;padding:7px 9px;width:100%;max-width:640px}
input[type=file]{padding:6px}
input:focus-visible,textarea:focus-visible,select:focus-visible,button:focus-visible,summary:focus-visible,.btn:focus-visible{outline:2px solid var(--accent);outline-offset:2px}
.btn,button{font:13px var(--mono);border-radius:6px;padding:7px 14px;cursor:pointer;border:1px solid var(--accent);background:var(--accent);color:var(--bg);display:inline-block;text-decoration:none}
.btn:hover,button:hover{text-decoration:none;filter:brightness(1.1)}
.btn.quiet,button.quiet{background:transparent;color:var(--fg2);border-color:var(--border);padding:3px 10px;font-size:12px}
.btn.quiet:hover,button.quiet:hover{color:var(--fg);border-color:var(--fg2)}
.actions{display:flex;flex-wrap:wrap;gap:10px;align-items:center;margin-top:14px}
details > summary{cursor:pointer}
details.adv{margin-top:16px} details.adv > summary{color:var(--fg2)}
.alert{border:1px solid var(--red);border-left-width:4px;border-radius:8px;background:var(--bg2);padding:12px 16px}
.alert.info{border-color:var(--border);border-left-color:var(--fg2)}
.alert.done{border-color:var(--green)} .alert.done b{color:var(--green)}
td.hash{font-size:12px;min-width:30ch} td.t{white-space:nowrap} td.hash small{display:block;color:var(--fg2)}
.err{color:var(--red)}
.pill{display:inline-block;padding:1px 9px;border-radius:999px;font-size:12px;font-weight:400;border:1px solid var(--border);color:var(--fg2);white-space:nowrap;font-variant-numeric:tabular-nums}
.pill.ok{color:var(--green);border-color:var(--green)} .pill.warn{color:var(--amber);border-color:var(--amber)} .pill.pay{color:var(--accent);border-color:var(--accent);font-weight:600} .pill.bad{color:var(--red);border-color:var(--red)}
.chips{display:flex;flex-wrap:wrap;gap:8px;margin-top:10px}
.chips span{border:1px solid var(--border);border-radius:6px;padding:4px 10px;font-size:12px;color:var(--fg2)}
.chips b{color:var(--fg);margin-left:6px;font-variant-numeric:tabular-nums}
.tools{display:flex;flex-wrap:wrap;gap:8px 12px;align-items:center;margin-top:10px;font-size:12px;color:var(--fg2)}
.tools input[type=number]{width:96px;padding:4px 8px}
.wrap{overflow:auto;max-height:70vh;margin-top:10px;border:1px solid var(--border);border-radius:6px}
.wrap.short{max-height:420px}
table{width:100%;border-collapse:collapse;font-variant-numeric:tabular-nums}
.wrap table{min-width:720px}
th{position:sticky;top:0;z-index:1;background:var(--bg3);text-align:left;font-size:11px;font-weight:600;color:var(--fg2);text-transform:uppercase;letter-spacing:.05em;padding:8px 10px;border-bottom:1px solid var(--border);white-space:nowrap}
th a{color:inherit}
td{padding:7px 10px;border-bottom:1px solid var(--border);vertical-align:top}
tbody tr:hover td{background:var(--bg3)}
td.n,th.n{text-align:right;white-space:nowrap}
.warnbox{border-color:var(--amber)} .warnbox th{color:var(--amber)}
.addr{white-space:nowrap} .links{display:block;font-size:11px;color:var(--fg2);white-space:nowrap}
.build{display:block;font-size:12px;font-weight:600}
td details summary{color:var(--fg2);font-size:12px;white-space:nowrap}
ul.paths{list-style:none;margin:6px 0 0;padding:0;font-size:12px;color:var(--fg2)} ul.paths li{padding:1px 0;white-space:nowrap}
small.p{display:block;font-size:12px;color:var(--fg2)}
#showall{position:absolute;opacity:0;width:1px;height:1px}
#showall:not(:checked) ~ .wrap tr.settled{display:none}
#showall:checked ~ .wrap tr.onlysettled{display:none}
.toggle{cursor:pointer;display:inline-flex;align-items:center;gap:6px}
.toggle .sw{width:28px;height:16px;border-radius:999px;border:1px solid var(--border);background:var(--bg);position:relative;flex:none}
.toggle .sw::after{content:"";position:absolute;top:2px;left:2px;width:10px;height:10px;border-radius:50%;background:var(--fg2);transition:left .12s}
#showall:checked ~ .tools .sw{border-color:var(--accent)} #showall:checked ~ .tools .sw::after{left:14px;background:var(--accent)}
#showall:focus-visible ~ .tools .toggle{outline:2px solid var(--accent);outline-offset:2px}
.fund{display:flex;flex-wrap:wrap;gap:12px 32px;align-items:flex-start;margin-top:14px}
.fund > div{min-width:0}
.fund .big{font-size:34px;color:var(--accent)}
.fund code{display:block;font-size:14px;margin-top:8px;word-break:break-all}
pre{margin:12px 0 0;background:var(--bg);border:1px solid var(--border);border-radius:6px;padding:12px;overflow:auto;max-height:480px;font:12px/1.5 var(--mono);overflow-wrap:normal}
.copy{display:none} .js .copy{display:inline-block}
.js [data-copy]{cursor:copy} .copied::after{content:" ✓ copied";color:var(--green)}
.rules{color:var(--fg2);max-width:90ch;font-size:12px} .rules summary{color:var(--fg);font-size:14px} .rules p{margin-top:8px}
.k-new{fill:var(--accent);background:var(--accent)} .k-topup{fill:var(--amber);background:var(--amber)} .k-settled{fill:var(--fg2);fill-opacity:.55} i.k-settled{background:var(--fg2);opacity:.55}
.k-empty{fill:var(--bg3)}
.kind .cap .sw{display:inline-block;width:9px;height:9px;border-radius:2px;margin-right:6px;vertical-align:baseline}
.kind .big small{font-variant-numeric:tabular-nums}
.glance > summary{list-style:none;display:flex;align-items:center;gap:8px} .glance > summary::-webkit-details-marker{display:none}
.glance > summary::before{content:"▸";color:var(--fg2);font-size:12px} .glance[open] > summary::before{content:"▾"}
.vizgrid{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,340px),1fr));gap:18px 28px;margin-top:14px}
.vizgrid figure{margin:0;min-width:0}
.vizgrid figcaption{font-size:12px;font-weight:600;margin-bottom:8px}
svg.viz{display:block;width:100%;height:auto;overflow:visible}
.viz text{font:12px var(--mono);fill:var(--fg);font-variant-numeric:tabular-nums}
.viz text.s{font-size:11px} .viz text.m{fill:var(--fg2)}
.viz rect.k{stroke:var(--bg2);stroke-width:1}
.viz .ax{stroke:var(--border);stroke-width:1}
.viz .ref{stroke:var(--fg);stroke-width:1.5;stroke-dasharray:4 3}
.pill.t-new{color:var(--accent);border-color:var(--accent)} .pill.t-topup{color:var(--amber);border-color:var(--amber)}
@media (max-width:600px){.gt{padding:18px 12px 48px;gap:16px}.card{padding:14px}.big{font-size:22px}.fund .big{font-size:28px}}
</style></head><body>
<main class="gt">
<header>
<h1>Gnome Tavern gas grants</h1>
<p class="lede">Each builder on the list gets back, in GNOT on <b>{{.PayNet}}</b>, what publishing their working realms cost on <b>{{.SourceNet}}</b>: rounded up to the next 50 GNOT, and never less than 50.</p>
{{with .Snap}}<p class="sub">Measured {{.At.UTC.Format "2006-01-02 15:04 UTC"}} in {{secs .Took}} · {{.Probes}} RPC probes · {{.LatestPackages}} latest of {{.AllPackages}} packages · {{$.PayNet}} send index at height {{$.IndexedHeight}}, chain head {{if $.ChainHead}}{{$.ChainHead}}{{else}}unknown{{end}}. <a class="btn quiet" href="?refresh=1" rel="nofollow">Measure again</a></p>{{end}}
</header>

{{if .Running}}<div class="alert info" role="status">Measuring… {{.Done}} of {{.Total}} probes ({{pct .Done .Total}}%). This page refreshes itself.</div>{{end}}
{{if .Err}}<div class="alert" role="alert"><span class="err">Last measurement failed:</span> {{.Err}}</div>{{end}}
{{if .RefreshNote}}<div class="alert info">{{.RefreshNote}}</div>{{end}}
{{if .IndexStale}}<div class="alert" role="alert"><b class="err">Send index stale: no script.</b> {{.IndexStale}}. Received amounts would be read too low and paid again. Reload once the index has caught up.</div>{{end}}
{{if .Incomplete}}
<div class="alert" role="alert"><b class="err">Incomplete measurement: {{len .Incomplete}} probes failed transiently</b> (rate limit, 5xx or timeout) after retries. Rows marked incomplete are lower bounds, and no script is generated from them. <a href="?refresh=1" rel="nofollow">Measure again</a>
<details><summary>failed probes</summary>{{range .Incomplete}}<small class="p">{{.}}</small>{{end}}</details></div>
{{end}}

{{if eq .Mode "new"}}<div class="alert" role="alert"><b class="err">Mode new: top-ups are skipped.</b> {{if .SkippedTopups}}{{if eq .SkippedTopups 1}}1 address paid before is{{else}}{{.SkippedTopups}} addresses paid before are{{end}} still owed {{num .SkippedTopupGnot}} GNOT and get nothing in this batch. {{end}}The usual mode is topup, which also pays every first grant. <a href="?{{.TopupQuery}}">Switch to topup</a>{{if listed .}} (then load the list again){{end}}.</div>{{end}}
{{if .Complete}}<div class="alert done" role="status"><b>Batch complete: nothing left to pay</b>, {{len .PayRows}} address{{if ne (len .PayRows) 1}}es{{end}} settled, {{gnot .TotalReceived}} GNOT sent. The transactions are listed under Batches sent.</div>
{{template "batches" .}}{{end}}
{{if .Snap}}
<section class="kpis" aria-label="Summary">
<div class="card"><div class="cap">Eligible addresses</div><div class="big">{{len .PayRows}}</div><div class="note">{{if .List}}named by the sheet, with a working realm{{else}}every deployer with a working realm (no sheet loaded){{end}}</div></div>
<div class="card"><div class="cap">Total due</div><div class="big">{{num .TotalDue}} <small>GNOT</small></div><div class="note">measured cost {{gnot .TotalCost}} GNOT</div></div>
<div class="card"><div class="cap">Already received</div><div class="big">{{gnot .TotalReceived}} <small>GNOT</small></div><div class="note">{{if .List}}{{.AlreadyPaid}} addresses paid before{{else}}from the grant senders{{end}}</div></div>
<div class="card hl"><div class="cap">To send now</div><div class="big">{{num .TotalDelta}} <small>GNOT</small></div><div class="note">{{.PositiveDeltas}} payments{{if .TotalWithFees}}, {{gnot .TotalWithFees}} GNOT with fees{{end}} · mode {{.Mode}}</div></div>
<div class="card{{if .Unmatched}} warn{{end}}"><div class="cap">Unmatched rows</div><div class="big">{{if .List}}{{len .Unmatched}}{{else}}<span class="muted">–</span>{{end}}</div><div class="note">{{if .List}}{{if .Unmatched}}sheet rows naming no deployer: not paid{{else}}every sheet row matched{{end}}{{else}}load the sheet in step 1{{end}}</div></div>
{{with .Stats}}
<div class="card kind"><div class="cap"><i class="sw k-new"></i>New</div><div class="big">{{.New.N}} <small>· {{num .New.Pay}} GNOT</small></div><div class="note">nothing received yet, whole grant</div></div>
<div class="card kind"><div class="cap"><i class="sw k-topup"></i>Top-up</div><div class="big">{{.Topup.N}} <small>· {{num .Topup.Pay}} GNOT</small></div><div class="note">{{if .ModeNew}}top-ups are not paid in mode new{{else}}received before, still owed{{end}}</div></div>
<div class="card kind"><div class="cap"><i class="sw k-settled"></i>Settled</div><div class="big">{{.Settled.N}} <small>· 0 GNOT</small></div><div class="note">nothing to pay now, {{gnot .Settled.Received}} GNOT received</div></div>
{{end}}
</section>
{{with .Stats}}
<section class="card" aria-labelledby="glance">
<details class="glance" open><summary><h2 id="glance">Batch at a glance</h2></summary>
<div class="vizgrid">
<figure><figcaption>GNOT to send now, new vs top-up</figcaption>{{.Split}}</figure>
<figure><figcaption>Top 10 addresses by amount to pay</figcaption>{{.Top}}</figure>
<figure><figcaption>Addresses per grant due, by type</figcaption>{{.Due}}</figure>
<figure><figcaption>Addresses per measured publish cost, 50 GNOT minimum dashed</figcaption>{{.Cost}}</figure>
<figure><figcaption>GNOT received per day from the grant senders, last 90 days</figcaption>{{.Daily}}</figure>
</div>
</details>
</section>
{{end}}
{{end}}

<section class="card" aria-labelledby="s1">
<div class="step"><span class="no">Step 1</span><h2 id="s1">Load the screening sheet</h2></div>
{{with .Sheet}}{{with .Copy}}<p class="sub" role="status">Sheet loaded at <b>{{.At.UTC.Format "2006-01-02 15:04:05"}} UTC</b>: {{$.SheetRows}} rows, {{$.SheetPassed}} passed. <a class="btn quiet" href="?{{if $.Query}}{{$.Query}}&{{end}}reload=1" rel="nofollow">Reload sheet</a></p>{{end}}
{{if .Err}}<div class="alert" role="alert" style="margin-top:10px"><b class="err">Review sheet fetch failed{{if .Copy}}, showing the last good copy{{end}}.</b> {{.ErrAt.UTC.Format "15:04"}} UTC: {{.Err}}.{{if .Copy}} The rows below are from the copy fetched {{.Copy.At.UTC.Format "15:04"}} UTC.{{else}} Upload the sheet's CSV export below.{{end}}</div>{{end}}
{{if .ReloadWait}}<p class="sub">The sheet reloads at most once every 30s; showing the copy above. Try again in {{secs .ReloadWait}}.</p>{{end}}
{{else}}{{if .SheetConfigured}}<p class="sub">The uploaded or pasted list overrides the review sheet. <a href="?">Back to the review sheet</a></p>{{end}}{{end}}
<form id="gf" method="post" action="" enctype="multipart/form-data">
<input type="hidden" name="sort" value="{{.Sort}}">{{if .Desc}}<input type="hidden" name="desc" value="1">{{end}}
<div class="field"><label for="listfile">Screening sheet (CSV)</label>
<input id="listfile" name="listfile" type="file" accept=".csv,.txt,text/csv,text/plain">
<span class="help">Export the sheet as CSV and pick the file. Only rows with Status "Passed to next round" count. Replaces the pasted text below. At most 2 MB, 5,000 rows; never logged or cached.</span></div>
<details class="field"{{if .ListText}} open{{end}}><summary class="lbl">…or paste it{{if .ListText}} (a list is loaded){{end}}</summary>
<label for="list" class="help">The sheet's CSV, or plain lines of addresses and gno.land/r or gno.land/p paths. Empty: every creator.</label>
<textarea id="list" name="list" rows="6" spellcheck="false">{{.ListText}}</textarea></details>
<div class="field"><label for="cutoff">Only builds submitted before (UTC, optional)</label>
<input id="cutoff" name="cutoff" type="datetime-local" step="60" value="{{.CutoffInput}}">
<span class="help">Read from the sheet's "Submitted (UTC)" column; a build with no submission time is left out too. Empty: every passed build. The cutoff is part of the list sha256 the script pins.{{if and .List .List.CSV (not .List.HasSubmitted)}} <b class="err">This sheet has no "Submitted (UTC)" column: no cutoff possible.</b>{{end}}</span></div>
<div class="field"><label for="from">Sending gnokey address</label>
<input id="from" name="from" value="{{.From}}" placeholder="g1…" autocomplete="off">
<span class="help">The key that signs the batch on {{.PayNet}}. Needed for steps 3 and 4.</span></div>
<details class="adv"{{if eq .Mode "new"}} open{{end}}><summary>Advanced: funder, grant senders and mode</summary>
<div class="field"><label for="mode">Mode</label>
<select id="mode" name="mode"><option value="topup"{{if eq .Mode "topup"}} selected{{end}}>topup (default): due minus received, rounded up to 50</option><option value="new"{{if eq .Mode "new"}} selected{{end}}>new: only addresses that received nothing yet, whole grant</option></select>
<span class="help err">Leave it on topup. new skips every top-up: an address paid before gets nothing more, even when it is still owed.</span></div>
<div class="field"><label for="funder">Funded from</label>
<input id="funder" name="funder" value="{{.Funder}}">
<span class="help">Informational, written in the script header.</span></div>
<div class="field"><label for="senders">Grant senders</label>
<textarea id="senders" name="senders" rows="3">{{.SendersText}}</textarea>
<span class="help">Sends from these to an address count as received. The sending address is added, and any send in a transaction with memo "Gnome Tavern gas grant" counts whoever signed it.</span></div>
</details>
<div class="actions"><button type="submit">Update</button></div>
{{range .FormErrors}}<p class="err" style="margin-top:8px">{{.}}</p>{{end}}
</form>
</section>
{{if .Snap}}
<section class="card" aria-labelledby="s2">
<div class="step"><span class="no">Step 2</span><h2 id="s2">Review who gets what</h2></div>
{{if .List}}
<h3>Eligibility list: mode {{.Mode}}</h3>
<p class="sub">{{if .List.CSV}}Screening sheet: only rows with Status "Passed to next round" are read{{range $k, $n := .List.Status}}; {{$k}} {{$n}}{{end}}.{{else}}Plain lines of addresses and paths.{{end}} {{if eq .Mode "new"}}Mode new pays the whole grant, only to addresses that received nothing yet.{{else}}Mode topup pays due minus received, rounded up to 50.{{end}}</p>
{{if not .List.Cutoff.IsZero}}<p class="sub"><b>Cutoff: only builds submitted before {{.List.Cutoff.Format "2006-01-02 15:04"}} UTC.</b> {{len .List.Builds}} passed builds kept, {{len .List.Excluded}} left out.</p>
{{if .List.Excluded}}<details class="field"><summary class="lbl">{{len .List.Excluded}} passed builds left out by the cutoff</summary>
<div class="wrap short"><table><thead><tr><th class="n">row</th><th>build</th><th>submitted (UTC)</th></tr></thead><tbody>
{{range .List.Excluded}}<tr><td class="n">{{.Row}}</td><td>{{.Name}}</td><td>{{if .Submitted}}{{.Submitted}}{{else}}<span class="err">none</span>{{end}}</td></tr>{{end}}
</tbody></table></div></details>{{end}}{{end}}
<div class="chips"><span>eligible builds<b>{{total .}}</b></span><span>matched creators<b>{{.Matched}}</b></span><span>already paid (batch 1)<b>{{.AlreadyPaid}}</b></span><span>to pay now<b>{{.PositiveDeltas}}</b></span><span>total, GNOT<b>{{num .TotalDelta}}</b></span><span>with fees, GNOT<b>{{gnot .TotalWithFees}}</b></span><span>unmatched<b>{{len .Unmatched}}</b></span></div>
{{if .Unmatched}}
<h3><span class="pill warn">not paid</span> Unmatched: {{len .Unmatched}} eligible builds name no {{.SourceNet}} deployer</h3>
<p class="sub">None of their paths is a published package and none of their addresses deployed one. They are not paid until the sheet is fixed.</p>
<div class="wrap short warnbox"><table><thead><tr><th class="n">row</th><th>build</th><th>DoraHacks</th><th>paths found</th><th>addresses found</th></tr></thead><tbody>
{{range .Unmatched}}<tr><td class="n">{{.Row}}</td><td>{{.Name}}</td><td>{{if isURL .Page}}<a href="{{.Page}}" rel="noopener noreferrer">{{.Page}}</a>{{else}}{{.Page}}{{end}}</td>
<td>{{range .Paths}}<small class="p">{{.}}</small>{{else}}<span class="muted">none</span>{{end}}</td>
<td>{{range .Addrs}}<small class="p">{{.}}</small>{{end}}{{range .BadAddrs}}<small class="p err">{{.}} (bad checksum)</small>{{end}}</td></tr>
{{end}}</tbody></table></div>
{{end}}{{if .NoWorking}}
<h3><span class="pill">nothing due</span> Matched, nothing due: {{len .NoWorking}} deployers without a working latest realm</h3>
<div class="wrap short"><table><thead><tr><th>address</th><th>builds</th><th class="n">received</th></tr></thead><tbody>
{{range .NoWorking}}<tr><td><span class="addr" title="{{.Addr}}" data-copy="{{.Addr}}">{{short .Addr}}</span></td><td>{{range .Builds}}<small class="p">{{.}}</small>{{end}}</td><td class="n">{{gnot .Received}}</td></tr>{{end}}
</tbody></table></div>
{{end}}{{end}}
{{$settled := settled .Rows}}
<h3>Payouts</h3>
<input type="checkbox" id="showall" aria-label="also show the rows with nothing to pay"{{if .Complete}} checked{{end}}>
<div class="tools">
<label for="min">Only rows paying at least</label> <input id="min" name="min" type="number" step="50" value="{{.Min}}" form="gf"> GNOT <button class="quiet" form="gf" type="submit">Apply</button>
{{if $settled}}<label class="toggle" for="showall"><span class="sw"></span>also show the {{$settled}} rows with nothing to pay</label>{{end}}
</div>
<div class="wrap"><table>
<thead><tr>
<th><a href="{{sortLink . "addr"}}">address{{arrow . "addr"}}</a></th>
<th><a href="{{sortLink . "realms"}}">packages{{arrow . "realms"}}</a></th>
<th class="n"><a href="{{sortLink . "cost"}}">cost, GNOT{{arrow . "cost"}}</a></th>
<th class="n"><a href="{{sortLink . "due"}}">due{{arrow . "due"}}</a></th>
<th class="n"><a href="{{sortLink . "received"}}">received{{arrow . "received"}}</a></th>
<th>type</th>
<th class="n"><a href="{{sortLink . "delta"}}">to pay{{arrow . "delta"}}</a></th>
<th class="n">{{.PayNet}} balance</th>
</tr></thead><tbody>
{{range .Rows}}<tr{{if le .Delta 0}} class="settled"{{end}}>
<td>{{range .Builds}}<span class="build">{{.}}</span>{{end}}<span class="addr" title="{{.Addr}}" data-copy="{{.Addr}}">{{short .Addr}}</span><span class="links"><a href="/address/{{.Addr}}?network={{$.SourceNet}}">{{$.SourceNet}}</a> · <a href="/address/{{.Addr}}?network={{$.PayNet}}">{{$.PayNet}}</a></span></td>
<td><details><summary>{{len .Realms}} package{{if ne (len .Realms) 1}}s{{end}}</summary><ul class="paths">{{range .Realms}}<li>{{.}}</li>{{end}}</ul></details>{{if .Incomplete}}<span class="pill bad">incomplete</span>{{range .Incomplete}}<small class="p err">{{.}} (not measured)</small>{{end}}{{end}}</td>
<td class="n">{{gnot .CostUgnot}}</td>
<td class="n">{{num .Due}}</td>
<td class="n">{{if .Received}}{{gnot .Received}}{{else}}<span class="muted">0</span>{{end}}</td>
<td>{{$k := kind .}}{{if eq $k "new"}}<span class="pill t-new">new</span>{{else if eq $k "topup"}}<span class="pill t-topup">top-up</span>{{else}}<span class="pill">paid</span>{{end}}</td>
<td class="n">{{if gt .Delta 0}}<span class="pill pay">{{num .Delta}}</span>{{else}}<span class="pill ok">paid</span>{{end}}</td>
<td class="n">{{with balance .Balance}}{{.}}{{else}}<span class="muted" title="not read">–</span>{{end}}</td>
</tr>{{else}}<tr><td colspan="8" class="muted">No address matches.</td></tr>{{end}}
{{if and .Rows (eq $settled (len .Rows))}}<tr class="onlysettled"><td colspan="8" class="muted">Nothing to pay in this view: every row is already paid.</td></tr>{{end}}
</tbody></table></div>
</section>

{{if not .Complete}}
<section class="card" aria-labelledby="s3">
<div class="step"><span class="no">Step 3</span><h2 id="s3">Fund the sending key</h2></div>
{{if .Incomplete}}<p class="err" style="margin-top:10px">Script withheld until the measurement is complete.</p>
{{else if .IndexStale}}<p class="err" style="margin-top:10px">Script withheld until the {{.PayNet}} send index is current.</p>
{{else if .SeqMismatch}}<div class="alert" role="alert" style="margin-top:10px"><b class="err">Sending address out of step: no script.</b> {{if .HaveSeq}}Sequence {{.FromSeq}}, {{.FromSent}} transactions indexed. {{end}}{{.SeqMismatch}}. If a batch was just sent, rerun that script file, or reload once the index has caught up.</div>
{{else if .Script}}
<div class="fund">
<div><div class="cap">Amount</div><div class="big">{{.FundGnot}} <small>GNOT</small></div><button type="button" class="quiet copy" data-copy="{{.FundGnot}}">Copy amount</button></div>
<div><div class="cap">To the sending key</div><code>{{.From}}</code><button type="button" class="quiet copy" data-copy="{{.From}}" style="margin-top:6px">Copy address</button></div>
</div>
<p class="sub" style="margin-top:12px">Send {{.FundGnot}} GNOT to {{.From}}: {{.PositiveDeltas}} payments, {{num .TotalDelta}} GNOT, plus fees for {{.Txs}} transactions, mode {{.Mode}}.</p>
{{else}}<p class="muted" style="margin-top:10px">Fill in the sending gnokey address in step 1 to get the amount and the script for every payment.</p>{{end}}
</section>

<section class="card" aria-labelledby="s4">
<div class="step"><span class="no">Step 4</span><h2 id="s4">Download and run the script</h2></div>
{{if and .Script (not .Incomplete) (not .IndexStale) (not .SeqMismatch)}}
<div class="alert done" role="note" style="margin-top:12px"><p><b>This script pays {{.PositiveDeltas}} address{{if ne .PositiveDeltas 1}}es{{end}} {{num .TotalDelta}} GNOT from {{.From}}.</b> It never pays an address twice, stops if anything changed on chain since this page was loaded ({{.LoadedAt.Format "2006-01-02 15:04"}} UTC), asks you to type yes before signing, and is safe to run again after an interruption.</p>
<p class="sub">Mode {{.Mode}}{{with .Sheet}}{{with .Copy}} · sheet loaded at {{.At.UTC.Format "2006-01-02 15:04"}} UTC{{end}}{{end}}{{if .List}}{{if not .List.Cutoff.IsZero}} · builds submitted before {{.List.Cutoff.Format "2006-01-02 15:04"}} UTC{{else}} · no submission cutoff{{end}} · list sha256 {{printf "%.12s" .List.Hash}}…{{end}}</p></div>
<p class="sub">Run it with KEY set to the gnokey key name of {{.From}}. It checks the chain before it signs.</p>
<div class="actions">{{if listed .}}<button form="gf" name="format" value="sh">Download script</button> <button class="quiet" form="gf" name="format" value="csv">Download CSV of the rows to pay</button>{{else}}<a class="btn" href="?{{.Query}}{{with .SheetPin}}&list={{.}}{{end}}&format=sh" rel="nofollow">Download script</a> <a class="btn quiet" href="?{{.Query}}{{with .SheetPin}}&list={{.}}{{end}}&format=csv" rel="nofollow">CSV of the rows to pay</a>{{end}} <button type="button" class="quiet copy" data-copy="#script">Copy script</button></div>
<pre id="script">{{.Script}}</pre>
{{else}}<p class="muted" style="margin-top:10px">The script appears here once step 3 shows an amount.</p>{{end}}
</section>
{{template "batches" .}}
{{end}}
{{end}}

<details class="rules"><summary>How the amounts are computed</summary>
<p>Who is eligible: a build that passed the screening sheet (Status "Passed to next round"), whose deployer address has a working latest realm on <b>{{.SourceNet}}</b>. One grant per address, topped up in steps of 50 GNOT.</p>
<p>A grant is max(50, ceil(cost/50)×50) GNOT for the address's working packages, latest version only; the delta (to pay) is what is still owed, rounded up to 50. Published on <b>{{.SourceNet}}</b>, paid on <b>{{.PayNet}}</b>.</p>
{{with .Snap}}<p>Gas price {{.GasPriceUgnot}} ugnot per {{.GasPriceGas}} gas, storage {{.StoragePrice}} ugnot/byte ({{.StorageSource}}).</p>{{end}}
{{if .List}}<p>List sha256 <code>{{.List.Hash}}</code>, pinned in the script.{{if not .List.Cutoff.IsZero}} It is the sheet's sha256 <code>{{.List.SourceHash}}</code> combined with the cutoff {{.List.Cutoff.Format "2006-01-02 15:04"}} UTC.{{end}}</p>{{end}}
<p>No script is offered while the measurement is incomplete, the {{.PayNet}} send index lags, or the sending key signed something the index has not seen.</p>
</details>
</main>
<script>
document.documentElement.className+=" js";
document.addEventListener("click",function(e){var t=e.target.closest&&e.target.closest("[data-copy]");if(!t||!navigator.clipboard)return;var s=t.getAttribute("data-copy");if(s.charAt(0)==="#"){var el=document.querySelector(s);s=el?el.textContent:""}navigator.clipboard.writeText(s).then(function(){t.classList.add("copied");setTimeout(function(){t.classList.remove("copied")},1400)})});
</script>
</body></html>
{{define "batches"}}
<section class="card" aria-labelledby="sent">
<h2 id="sent">Batches sent</h2>
{{if .Batches}}
<p class="sub">Grant transactions on {{.PayNet}} in the gnoscope send index (from the grant senders, or carrying the memo "Gnome Tavern gas grant"), newest first. The second hash is the form gnokey prints.</p>
<div class="wrap short"><table><thead><tr><th>time</th><th class="n">height</th><th>tx hash</th><th class="n">payments</th><th class="n">GNOT</th><th>status</th><th>from</th></tr></thead><tbody>
{{range .Batches}}<tr><td class="t">{{.Time}}</td><td class="n"><a href="/block/{{.Height}}?network={{$.PayNet}}">{{.Height}}</a></td>
<td class="hash">{{if .Hex}}<a href="/tx/{{.Hex}}?network={{$.PayNet}}" data-copy="{{.Hex}}" title="open in gnoscope">{{.Hex}}</a>{{end}}<small data-copy="{{.B64}}">{{.B64}}</small></td>
<td class="n">{{.Payments}}</td><td class="n">{{gnot .Ugnot}}</td>
<td>{{if .Success}}<span class="pill ok">ok</span>{{else}}<span class="pill bad">failed, nothing paid</span>{{end}}</td>
<td><span class="addr" title="{{.From}}" data-copy="{{.From}}">{{short .From}}</span></td></tr>
{{end}}</tbody></table></div>
{{else}}<p class="muted" style="margin-top:10px">No grant transaction in the {{.PayNet}} send index yet.</p>{{end}}
</section>
{{end}}
`
