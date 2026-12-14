package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gnoverse/gnoscope/pkg/analyzer"
	"github.com/gnoverse/gnoscope/pkg/indexer"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// afterWriteFailureHook, when a test sets it, runs right after the calls walk
// recorded a send or memo write failure. Tests stop the walk there, as a
// process killed mid-walk would. Always nil in production.
var afterWriteFailureHook func()

type Syncer struct {
	client      *indexer.Client
	db          *store.DB
	analyzer    *analyzer.Analyzer
	networkID   string
	proposerIDs map[string]int64 // address -> interned id, memoised across passes

	// Block paging budget. Fields rather than constants so a test can bound a
	// pass to a handful of blocks: the paging behaviour under test is about the
	// budget being respected, not about its production size, and seeding 100k
	// real blocks to observe it is not a unit test.
	blockPageSize     int
	blockPagesPerPass int

	// blockHistoryDays caps how far back syncBlocks backfills. See the flag of
	// the same name in main.go for the sentinels. The zero value means
	// unlimited, so a Syncer built without setting it behaves exactly as it did
	// before the cap existed.
	blockHistoryDays int

	// onSourceRepaired is told which paths the one-off source repair
	// rewrote. See SetOnSourceRepaired.
	onSourceRepaired func(network string, paths []string)

	// The submission-source backfill's budget, fields for the same reason
	// the block paging budget is: a test bounds a pass to a few submissions.
	subsrcBatch, subsrcBatchesPerPass int
	subsrcPause                       time.Duration
}

func NewSyncer(client *indexer.Client, db *store.DB, analyzer *analyzer.Analyzer, networkID string) *Syncer {
	return &Syncer{
		client: client, db: db, analyzer: analyzer, networkID: networkID,
		blockPageSize: defaultBlockPageSize, blockPagesPerPass: defaultBlockPagesPerPass,
		subsrcBatch: defaultSubsrcBatch, subsrcBatchesPerPass: defaultSubsrcBatchesPerPass, subsrcPause: defaultSubsrcPause,
	}
}

// SetBlockHistoryDays caps how far back the block backfill reaches. Zero or
// less means "no cap", the same reading the field has always had.
//
// A setter rather than a constructor argument: every caller but one wants the
// default, and threading it through NewSyncer would put a parameter nobody
// reads at every call site.
func (s *Syncer) SetBlockHistoryDays(days int) { s.blockHistoryDays = days }

// fingerprintKeyPrefix namespaces the stored chain fingerprint per network.
const fingerprintKeyPrefix = "chain_fingerprint:"

// SyncAll fetches all data from the indexer and processes it.
//
// It stands down as a whole pass when the client's breaker is open, rather than
// letting each of its eighteen passes walk into the breaker on its own.
//
// Both halves of that matter. The passes below do respect the breaker already,
// because every one of them goes through Client.query, which short-circuits on
// ErrUnavailable; what they did not do was respect it *collectively*. A network
// rate limited for five minutes produced ten ticks of eighteen failed passes
// each, every one of them logging its own line, and the first pass after the
// cooldown spent a real request discovering the upstream was still angry.
// Honouring the server's own number (see pkg/indexer/ratelimit.go) is what
// makes that first request land outside the penalty window instead of inside
// it, and this is what keeps the other seventeen quiet in the meantime.
func (s *Syncer) SyncAll(ctx context.Context) error {
	if until, paused := s.client.PausedUntil(); paused {
		return fmt.Errorf("%w: standing down for another %s",
			indexer.ErrUnavailable, time.Until(until).Round(time.Second))
	}
	if err := s.checkChainReset(ctx); err != nil {
		return fmt.Errorf("check chain reset: %w", err)
	}
	s.warnOnHeightRegression(ctx)
	s.syncBlocks(ctx)
	s.backfillBlockTimes(ctx)
	s.backfillTransactions(ctx)
	s.backfillValopers(ctx)
	s.backfillTokenTransfers(ctx)
	s.backfillMessageArgs(ctx)
	s.backfillSessions(ctx)
	s.syncUsers(ctx)
	if err := s.syncPackages(ctx); err != nil {
		return fmt.Errorf("sync packages: %w", err)
	}
	// After syncPackages, so everything below the package cursor has a row
	// to attach files to. Not fatal, like the other backfills: an indexer
	// having a bad minute costs a retry on the next pass.
	if s.backfillSubmissionSource(ctx) {
		s.repairSubmissionSource()
	}
	if err := s.syncCalls(ctx); err != nil {
		return fmt.Errorf("sync calls: %w", err)
	}
	if err := s.syncMsgRuns(ctx); err != nil {
		return fmt.Errorf("sync msg runs: %w", err)
	}
	// After syncCalls, which records the legs above its own cursor as it walks.
	// This one closes the history below it, once, and then stops asking.
	//
	// Not fatal to the pass: a chain whose indexer cannot answer, or an indexer
	// having a bad minute, must not stop packages and calls from syncing. It
	// logs and returns, and the next pass resumes from the stored cursor.
	s.backfillCoinTransfers(ctx)
	// Last: both fold rows the passes above have just written.
	if err := s.syncTransferEdges(); err != nil {
		return fmt.Errorf("sync transfer edges: %w", err)
	}
	if err := s.syncCallerEdges(); err != nil {
		return fmt.Errorf("sync caller edges: %w", err)
	}
	return nil
}

// syncTransferEdges folds newly-synced bank_sends rows into transfer_edges.
//
// Unlike every other pass this reads local SQLite rather than walking the
// indexer: bank_sends is already populated by syncCalls, so there is no fetch
// to make, only a local GROUP BY. No ctx for the same reason — there is no
// round trip to cancel.
func (s *Syncer) syncTransferEdges() error {
	last, _, err := s.db.TransferEdgesLastHeight(s.networkID)
	if err != nil {
		return fmt.Errorf("transfer edges cursor: %w", err)
	}
	rows, err := s.db.RollupBankSendsSince(s.networkID, last)
	if err != nil {
		return fmt.Errorf("rollup bank sends: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	if err := s.db.UpsertTransferEdges(s.networkID, rows); err != nil {
		return fmt.Errorf("upsert transfer edges: %w", err)
	}
	log.Printf("[%s] syncTransferEdges: rolled up %d edges", s.networkID, len(rows))
	return nil
}

// syncCallerEdges folds newly-synced calls rows into caller_edges. Same
// local-read shape as syncTransferEdges.
func (s *Syncer) syncCallerEdges() error {
	last, _, err := s.db.CallerEdgesLastHeight(s.networkID)
	if err != nil {
		return fmt.Errorf("caller edges cursor: %w", err)
	}
	rows, err := s.db.RollupCallsSince(s.networkID, last)
	if err != nil {
		return fmt.Errorf("rollup calls: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	if err := s.db.UpsertCallerEdges(s.networkID, rows); err != nil {
		return fmt.Errorf("upsert caller edges: %w", err)
	}
	log.Printf("[%s] syncCallerEdges: rolled up %d edges", s.networkID, len(rows))
	return nil
}

// upsertTx returns false when the memo write failed: the grants page reads
// tx_memos, so a walk that lost one must not vouch for its height.
func (s *Syncer) upsertTx(tx indexer.Transaction, blockTime string) bool {
	gasFee := 0
	if tx.GasFee != nil {
		gasFee = tx.GasFee.Amount
	}
	s.db.UpsertTransaction(s.networkID, tx.Hash, tx.BlockHeight, blockTime, tx.GasUsed, tx.GasWanted, gasFee, tx.Success)
	// The memo goes to its own table, and only when there is one. It has been
	// selected from the indexer since long before anything read it (see
	// txFieldsTemplate); this is the forward half of filling tx_memos, and
	// backfillSessions' sweep is the half that covers history.
	if tx.Memo != "" {
		if err := s.db.UpsertTxMemos(s.networkID, []store.TxMemoRow{{
			Hash: tx.Hash, Memo: tx.Memo, BlockHeight: tx.BlockHeight, BlockTime: blockTime,
		}}); err != nil {
			log.Printf("[%s] tx memo %s: %v", s.networkID, tx.Hash, err)
			return false
		}
	}
	return true
}

// fetchBlockTimes fetches block times from the indexer for all unique heights in txs.
func (s *Syncer) fetchBlockTimes(ctx context.Context, txs []indexer.Transaction) map[int]string {
	seen := make(map[int]bool)
	for _, tx := range txs {
		seen[tx.BlockHeight] = true
	}
	if len(seen) == 0 {
		return nil
	}
	heights := make([]int, 0, len(seen))
	for h := range seen {
		heights = append(heights, h)
	}
	m, err := s.client.GetBlocksByHeights(ctx, heights)
	if err != nil {
		log.Printf("[%s] fetchBlockTimes: %v", s.networkID, err)
		return nil
	}
	return m
}

// txPageFetcher fetches one page of transactions above a cursor, reporting
// whether more remain. See Client.transactionsFromHeight.
type txPageFetcher func(context.Context, *int) ([]indexer.Transaction, bool, error)

// walkTransactions feeds every transaction above cursor to process, one indexer
// page at a time.
//
// The indexer truncates a response at its element cap and says so, which makes
// the cap the page size: each page is the contiguous next stretch above the
// cursor, and the last row's height is where the following page starts. Threading
// the cursor through this loop rather than re-deriving it from stored rows each
// pass is what guarantees progress — a page whose rows land in none of the tables
// a cursor is derived from would otherwise be fetched forever.
func walkTransactions(
	ctx context.Context,
	cursor *int,
	fetch txPageFetcher,
	process func([]indexer.Transaction),
) error {
	for {
		txs, truncated, err := fetch(ctx, cursor)
		if err != nil {
			return err
		}
		if len(txs) == 0 {
			return nil
		}

		process(txs)

		if !truncated {
			return nil
		}
		next := txs[len(txs)-1].BlockHeight
		cursor = &next
	}
}

func (s *Syncer) syncPackages(ctx context.Context) error {
	// The cursor is the newest submission, not the newest package row. A
	// failed submission writes no package row (see ProcessPackage), so a
	// cursor derived from packages would sit below it and fetch the same page
	// again on every pass for as long as it stayed the newest deploy.
	lastHeight, err := s.getLastBlockHeight(ctx, "package_submissions")
	if err != nil {
		return err
	}

	count := 0
	err = walkTransactions(ctx, lastHeight, s.client.GetAllPackages, func(txs []indexer.Transaction) {
		times := s.fetchBlockTimes(ctx, txs)
		for _, tx := range txs {
			bt := times[tx.BlockHeight]
			s.upsertTx(tx, bt)
			for msgIndex, msg := range tx.Messages {
				if msg.Value.Typename == "MsgAddPackage" && msg.Value.Package != nil {
					if err := s.analyzer.ProcessPackage(
						s.networkID,
						msg.Value.Package,
						msg.Value.Creator,
						tx.Hash,
						tx.BlockHeight,
						msgIndex,
						bt,
						msg.Value.Send,
						tx.Success,
					); err != nil {
						log.Printf("[%s] process package %s: %v", s.networkID, msg.Value.Package.Path, err)
						continue
					}
					count++
				}
			}
		}
	})
	log.Printf("[%s] synced %d packages", s.networkID, count)
	return err
}

// backfillBatch bounds how many block heights are repaired per sync pass. The
// work is spread across passes rather than done in one burst so a large gap
// cannot stall startup or hammer a public indexer.
const backfillBatch = 200

// Transaction repair is one indexer request per block, so it moves in smaller steps.
const (
	backfillTxBatch     = 100
	backfillConcurrency = 10
	// backfillArgsBatch is larger than backfillTxBatch because it is a batch of
	// *candidate heights* rather than of consecutive blocks: the query behind
	// it has already dropped every height with nothing to fill, so each fetch
	// here does work. Mainnet's 32,774 calls sit in a few thousand distinct
	// blocks out of 430,000, so this walks the history that matters in tens of
	// passes rather than in four thousand.
	backfillArgsBatch = 400
)

// backfillBlockTimes fills in block_time for rows written before that column
// existed.
//
// Incremental sync only moves forward from the cursor, so historical rows would
// otherwise never get a timestamp. That matters twice over: rows without a
// timestamp cannot be ordered against another chain's rows in a merged view, and
// list endpoints have to ask the indexer for block times at request time instead
// of reading what is already stored.
//
// Best-effort by design — failures are logged and retried on the next pass
// rather than failing the sync.
func (s *Syncer) backfillBlockTimes(ctx context.Context) {
	heights, err := s.db.HeightsMissingBlockTime(s.networkID, backfillBatch)
	if err != nil {
		log.Printf("[%s] backfill: %v", s.networkID, err)
		return
	}
	if len(heights) == 0 {
		return
	}

	times, err := s.client.GetBlockTimesForHeights(ctx, heights)
	if err != nil {
		log.Printf("[%s] backfill: fetching %d block times: %v", s.networkID, len(heights), err)
		return
	}
	if len(times) == 0 {
		return
	}

	updated, err := s.db.SetBlockTimes(s.networkID, times)
	if err != nil {
		log.Printf("[%s] backfill: %v", s.networkID, err)
		return
	}
	log.Printf("[%s] backfilled block_time on %d rows across %d blocks", s.networkID, updated, len(times))
}

// backfillTransactions fills in transaction rows for history that predates the
// transactions table.
//
// Event tables record what happened, but gas and fee figures live only on the
// transaction row. Without this, all-time gas totals computed from local storage
// silently under-report — on a live instance, 37 transactions out of 2738.
//
// Gas cannot be reconstructed from what is already stored, so the rows have to
// come back from the indexer. Bounded per pass, newest first, same as the
// block_time repair.
func (s *Syncer) backfillTransactions(ctx context.Context) {
	heights, err := s.db.HeightsMissingTransactions(s.networkID, backfillTxBatch)
	if err != nil {
		log.Printf("[%s] transaction backfill: %v", s.networkID, err)
		return
	}
	if len(heights) == 0 {
		return
	}

	// One request per block, run concurrently: sequential fetches made a large
	// gap take the better part of an hour to close.
	type blockTxs struct {
		txs []indexer.Transaction
		err error
	}
	results := make([]blockTxs, len(heights))
	var wg sync.WaitGroup
	sem := make(chan struct{}, backfillConcurrency)
	for i, h := range heights {
		wg.Add(1)
		go func(i, h int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			txs, err := s.client.GetTransactionsByBlock(ctx, h)
			results[i] = blockTxs{txs: txs, err: err}
		}(i, h)
	}
	wg.Wait()

	var all []indexer.Transaction
	for _, r := range results {
		if r.err != nil {
			// An unhealthy indexer: keep what we have and retry the rest next pass.
			log.Printf("[%s] transaction backfill: %v", s.networkID, r.err)
			break
		}
		all = append(all, r.txs...)
	}
	if len(all) == 0 {
		return
	}

	blockTimes := s.fetchBlockTimes(ctx, all)
	rows := make([]store.TxRow, 0, len(all))
	for _, tx := range all {
		gasFee := 0
		if tx.GasFee != nil {
			gasFee = tx.GasFee.Amount
		}
		rows = append(rows, store.TxRow{
			Hash:        tx.Hash,
			BlockHeight: tx.BlockHeight,
			BlockTime:   blockTimes[tx.BlockHeight],
			GasUsed:     tx.GasUsed,
			GasWanted:   tx.GasWanted,
			GasFee:      gasFee,
			Success:     tx.Success,
		})
	}
	if err := s.db.UpsertTransactions(s.networkID, rows); err != nil {
		log.Printf("[%s] transaction backfill: %v", s.networkID, err)
		return
	}
	log.Printf("[%s] backfilled %d transactions across %d blocks", s.networkID, len(rows), len(heights))
}

// chainFingerprint identifies a specific chain instance by its first block.
// The chain ID alone is not enough: a reset network keeps its chain ID and comes
// back with a different block 1, which is exactly what portal-loop and staging
// style networks do.
func (s *Syncer) chainFingerprint(ctx context.Context) (string, error) {
	block, err := s.client.GetBlock(ctx, 1)
	if err != nil {
		return "", err
	}
	if block == nil {
		return "", errors.New("block 1 not found")
	}
	if block.Hash == "" {
		return "", errors.New("block 1 has no hash")
	}
	return block.ChainID + ":" + block.Hash, nil
}

// checkChainReset wipes locally stored data when the indexer is no longer serving
// the chain that data came from.
//
// Sync cursors are derived from the highest stored block height, so after a reset
// to a lower height the cursor sits above the new tip permanently: every pass asks
// for blocks that do not exist yet, stores nothing, and reports success. The
// network silently freezes while continuing to serve pre-reset rows whose heights
// and tx hashes no longer refer to anything on that chain.
//
// Detection is by fingerprint rather than by height comparison on purpose. A
// lagging indexer replica also reports a tip below what we have stored, and
// wiping a large chain because a replica was behind would be far worse than the
// bug being fixed.
func (s *Syncer) checkChainReset(ctx context.Context) error {
	key := fingerprintKeyPrefix + s.networkID

	current, err := s.chainFingerprint(ctx)
	if err != nil {
		// Never wipe on uncertainty: an unreachable indexer or a pruned block 1
		// is not evidence of a reset.
		log.Printf("[%s] chain fingerprint unavailable, skipping reset check: %v", s.networkID, err)
		return nil
	}

	stored, err := s.db.GetSyncState(key)
	if err != nil {
		return fmt.Errorf("read chain fingerprint: %w", err)
	}

	switch stored {
	case "":
		// First sync for this network, or a database predating this check.
		return s.db.SetSyncState(key, current)
	case current:
		return nil
	}

	log.Printf("[%s] CHAIN RESET DETECTED: stored chain %q is no longer served (indexer now serves %q); discarding local data for this network",
		s.networkID, stored, current)

	// Before the rows, and unconditionally. The response cache holds block
	// answers keyed by height with no expiry, because a finalised block cannot
	// change — but a reset chain comes back with *different* blocks at the same
	// heights, so every one of those answers is now about a chain that no
	// longer exists. Left in place they would be served to the re-sync with
	// total confidence and nothing anywhere saying so: the same shape as a
	// stale node defining a pool's identity, which #525 recorded one layer
	// down. The cache is shared with this network's serve client, so this one
	// call covers the pages as well as the sync loop. See ResponseCache.Purge.
	s.client.PurgeCache()

	deleted, err := s.db.DeleteNetworkData(s.networkID)
	if err != nil {
		return fmt.Errorf("discard data after chain reset: %w", err)
	}
	// The proposer memo now points at deleted rows. Keeping it would write every
	// subsequent block with a dangling proposer_id, and GetBlockProposers joins
	// on that id, so those blocks would silently vanish from the aggregate.
	s.proposerIDs = nil
	log.Printf("[%s] removed %d rows, re-syncing from the new genesis", s.networkID, deleted)

	return s.db.SetSyncState(key, current)
}

// warnOnHeightRegression reports the lagging-replica case: the same chain, but an
// indexer tip below what is already stored, so sync cannot advance until it
// catches up. Not an error, and deliberately not a reason to discard data.
func (s *Syncer) warnOnHeightRegression(ctx context.Context) {
	remote, err := s.client.LatestBlockHeight(ctx)
	if err != nil {
		return
	}
	stored, err := s.db.MaxBlockHeight(s.networkID)
	if err != nil || stored == 0 {
		return
	}
	if remote < stored {
		log.Printf("[%s] indexer tip %d is below stored height %d on the same chain; sync will not advance until the indexer catches up",
			s.networkID, remote, stored)
	}
}

// Page size measured against the live indexer: 5,000 blocks in ~500ms / 684KB.
// The per-pass budget bounds one SyncAll pass to ~100k blocks (~10s) so a full
// 3.3M-block backfill spreads over ~33 passes instead of stalling package,
// call and msg-run syncing behind a single 5-6 minute run.
const (
	defaultBlockPageSize     = 5000
	defaultBlockPagesPerPass = 20
)

// blocksBackfillDepthKey namespaces the -block-history-days value the backfill
// stopped at, when it stopped because of the cap. See markBackfillDone and
// shouldResumeBackfill.
func blocksBackfillDepthKey(network string) string {
	return "blocks_backfill_depth:" + network
}

// blockHistoryCutoff is the oldest block time worth backfilling, and whether a
// cutoff applies at all. See main.go's -block-history-days.
func (s *Syncer) blockHistoryCutoff() (time.Time, bool) {
	if s.blockHistoryDays <= 0 {
		return time.Time{}, false
	}
	return time.Now().UTC().AddDate(0, 0, -s.blockHistoryDays), true
}

// syncBlocks keeps the blocks table current and backfills history.
//
// Two cursors, both derived from the table itself: head sync walks forward from
// MAX(height) to the tip, backfill walks backward from MIN(height). Because the
// table always holds a contiguous height range, neither cursor can be fooled by
// a gap — nothing may insert blocks outside that range.
//
// Backward rather than forward: filling oldest-first would leave the dashboard's
// default 90d window empty until the backfill nearly finished.
func (s *Syncer) syncBlocks(ctx context.Context) {
	// A negative depth declines block persistence outright: no seeding, no head
	// sync, no backfill. The block charts then render empty, which is the
	// operator's stated choice.
	if s.blockHistoryDays < 0 {
		return
	}

	tip, err := s.client.LatestBlockHeight(ctx)
	if err != nil {
		log.Printf("[%s] syncBlocks: tip: %v", s.networkID, err)
		return
	}

	minH, maxH, ok, err := s.db.BlockHeightBounds(s.networkID)
	if err != nil {
		log.Printf("[%s] syncBlocks: bounds: %v", s.networkID, err)
		return
	}

	// One budget shared across seeding, head sync, and backfill: the point of
	// bounding a pass is a cap on total blocks fetched, not just on the
	// backfill loop, so every phase below draws from the same pagesLeft.
	pagesLeft := s.blockPagesPerPass

	if !ok {
		// Seed at the tip so recent windows populate immediately.
		from := tip - s.blockPageSize + 1
		if from < 1 {
			from = 1
		}
		if !s.fetchBlockPage(ctx, from, tip) {
			return
		}
		pagesLeft--
		minH, maxH, ok, err = s.db.BlockHeightBounds(s.networkID)
		if err != nil || !ok {
			return
		}
	}

	// Head sync: catch up to the tip.
	if maxH < tip && pagesLeft > 0 {
		to := maxH + s.blockPageSize
		if to > tip {
			to = tip
		}
		s.fetchBlockPage(ctx, maxH+1, to)
		pagesLeft--
	}

	// Backfill: walk down until genesis or an empty page, bounded per pass.
	if done, _ := s.db.GetSyncState(store.BlocksBackfillDoneKey(s.networkID)); done == "1" {
		if !s.shouldResumeBackfill() {
			return
		}
		// The operator raised -block-history-days (including to 0, unlimited)
		// past the depth this backfill stopped at. Clear the flag and fall
		// through into the same pass instead of waiting for the next one, so
		// resuming doesn't cost an extra 30s cycle.
		log.Printf("[%s] syncBlocks: -block-history-days raised past the recorded cap, resuming backfill", s.networkID)
		if err := s.db.SetSyncState(store.BlocksBackfillDoneKey(s.networkID), ""); err != nil {
			log.Printf("[%s] syncBlocks: clear backfill done flag: %v", s.networkID, err)
			return
		}
	}
	cutoff, capped := s.blockHistoryCutoff()
	if capped {
		// Checked before the first page as well as after each one, so a pass
		// that starts already past the cutoff (e.g. the operator lowered the
		// depth between restarts) terminates instead of fetching one more page.
		if oldest, ok, err := s.db.OldestBlockTime(s.networkID); err == nil && ok && oldest.Before(cutoff) {
			s.markBackfillDone("history cap reached", minH, s.blockHistoryDays)
			return
		}
	}
	reachedFloor := false
	reachedCap := false
	for i := 0; i < pagesLeft && minH > 1; i++ {
		to := minH - 1
		from := to - s.blockPageSize + 1
		if from < 1 {
			from = 1
		}
		if !s.fetchBlockPage(ctx, from, to) {
			return
		}
		newMin, _, ok, err := s.db.BlockHeightBounds(s.networkID)
		if err != nil || !ok {
			return
		}
		if newMin >= minH {
			// The page returned nothing new. That alone doesn't distinguish "the
			// indexer prunes below here" from "a replica still catching up (or a
			// load balancer fronting a partially-populated node) served an empty
			// range this once" — both come back as an empty getBlocks: [] with
			// HTTP 200. Marking done on the wrong one is worse than not marking
			// it at all: the coverage endpoint would then report complete: true
			// while history is actually missing, silently and permanently, since
			// nothing ever revisits a range once backfill has passed it.
			//
			// Confirm with a direct probe at the boundary height. A retry here
			// costs one query and, on a genuinely pruned floor, would come back
			// empty again anyway.
			block, perr := s.client.GetBlock(ctx, minH-1)
			if perr != nil {
				log.Printf("[%s] syncBlocks: floor probe at height %d failed: %v; retrying next pass", s.networkID, minH-1, perr)
				return
			}
			if block != nil {
				log.Printf("[%s] syncBlocks: empty page %d-%d but probe found height %d; treating as transient, retrying next pass", s.networkID, from, to, minH-1)
				return
			}
			reachedFloor = true
			break
		}
		minH = newMin
		if capped {
			oldest, ok, err := s.db.OldestBlockTime(s.networkID)
			if err == nil && ok && oldest.Before(cutoff) {
				reachedCap = true
				break
			}
		}
	}
	// A several-hundred-megabyte backfill that logs only failures gives an
	// operator no way to tell "still working" from "silently stopped" short of
	// reading sync_state out of SQLite. One line per pass is cheap.
	log.Printf("[%s] syncBlocks: backfill at height %d (tip %d)", s.networkID, minH, tip)
	switch {
	case reachedCap:
		s.markBackfillDone(fmt.Sprintf("history cap of %dd reached", s.blockHistoryDays), minH, s.blockHistoryDays)
	case reachedFloor:
		s.markBackfillDone("pruned floor confirmed by probe", minH, 0)
	case minH <= 1:
		s.markBackfillDone("reached genesis", minH, 0)
	}
}

// markBackfillDone marks the block backfill as finished and records the depth
// it stopped at.
//
// depth is the configured -block-history-days value when the stop reason was
// the history cap, and 0 for every other reason (genesis reached, or a pruned
// floor confirmed by probe): those two have nothing deeper to fetch no matter
// what -block-history-days is set to, so recording 0 clears any cap depth left
// over from an earlier, shallower run and keeps shouldResumeBackfill from
// trying to resume a backfill that cannot go any further.
func (s *Syncer) markBackfillDone(reason string, floor, depth int) {
	if err := s.db.SetSyncState(store.BlocksBackfillDoneKey(s.networkID), "1"); err != nil {
		log.Printf("[%s] syncBlocks: mark done: %v", s.networkID, err)
		return
	}
	depthVal := ""
	if depth > 0 {
		depthVal = strconv.Itoa(depth)
	}
	if err := s.db.SetSyncState(blocksBackfillDepthKey(s.networkID), depthVal); err != nil {
		log.Printf("[%s] syncBlocks: record backfill depth: %v", s.networkID, err)
	}
	log.Printf("[%s] syncBlocks: backfill done (%s), floor height %d", s.networkID, reason, floor)
}

// shouldResumeBackfill reports whether a backfill previously marked done
// should resume because the operator raised -block-history-days past the
// depth it stopped at (including raising it to 0, meaning unlimited).
//
// Only a cap-terminated backfill ever records a depth (see markBackfillDone):
// one that stopped at genesis or a confirmed pruned floor has nothing deeper
// to fetch regardless of how the flag changes, so a missing or zero recorded
// depth means "do not resume" — there is nothing to resume.
func (s *Syncer) shouldResumeBackfill() bool {
	recorded, err := s.db.GetSyncState(blocksBackfillDepthKey(s.networkID))
	if err != nil || recorded == "" {
		return false
	}
	recordedDepth, err := strconv.Atoi(recorded)
	if err != nil || recordedDepth <= 0 {
		return false
	}
	if s.blockHistoryDays == 0 {
		return true // unlimited is deeper than any finite recorded cap
	}
	return s.blockHistoryDays > recordedDepth
}

// proposerID returns the interned id for an address, memoised in the syncer so
// a 5,000-block page costs one query per *distinct* proposer instead of two per
// block. gno.land runs a handful of validators, so the map stays tiny.
func (s *Syncer) proposerID(address string) (int64, error) {
	if s.proposerIDs == nil {
		s.proposerIDs = make(map[string]int64)
	}
	if id, ok := s.proposerIDs[address]; ok {
		return id, nil
	}
	id, err := s.db.InternProposer(s.networkID, address)
	if err != nil {
		return 0, err
	}
	s.proposerIDs[address] = id
	return id, nil
}

// fetchBlockPage stores one height range. Returns false when the page failed,
// so the caller stops and retries next pass rather than spinning.
//
// The whole page is written in one UpsertBlocks call: per-row writes would hold
// and release the write lock 5,000 times, and the comment on UpsertTransactions
// records that read requests already queue behind a per-row backfill of a
// hundred rows.
//
// A page is all-or-nothing: if any row's proposer lookup fails, the page is
// abandoned rather than written with that row missing. Writing the rest would
// leave a silent hole in the stored range that no later pass ever revisits —
// head sync only extends above MAX(height) and backfill only extends below
// MIN(height), so a gap in the middle is permanent and undetectable. Retrying
// the whole page next pass costs nothing (UpsertBlocks is idempotent) and
// keeps the contiguous-range invariant the two cursors depend on.
func (s *Syncer) fetchBlockPage(ctx context.Context, from, to int) bool {
	blocks, err := s.client.GetBlocksInRange(ctx, from, to)
	if err != nil {
		log.Printf("[%s] syncBlocks: range %d-%d: %v", s.networkID, from, to, err)
		return false
	}
	if len(blocks) == 0 {
		return true
	}

	rows := make([]store.BlockRow, 0, len(blocks))
	for _, b := range blocks {
		var pid int64
		if b.ProposerAddressRaw != "" {
			pid, err = s.proposerID(b.ProposerAddressRaw)
			if err != nil {
				log.Printf("[%s] syncBlocks: intern proposer for range %d-%d: %v", s.networkID, from, to, err)
				return false
			}
		}
		rows = append(rows, store.BlockRow{Height: b.Height, Time: b.Time, ProposerID: pid, NumTxs: b.NumTxs})
	}
	if err := s.db.UpsertBlocks(s.networkID, rows); err != nil {
		log.Printf("[%s] syncBlocks: upsert range %d-%d: %v", s.networkID, from, to, err)
		return false
	}
	return true
}

func (s *Syncer) getLastBlockHeight(ctx context.Context, tableName string) (*int, error) {
	return s.db.LastBlockHeight(ctx, tableName, s.networkID)
}

func (s *Syncer) getLastRecentTransactionBlockHeight(ctx context.Context) (*int, error) {
	return s.db.LastCallOrSendHeight(ctx, s.networkID)
}

// valopersMarker identifies the validator registration realm.
//
// Matched as a substring rather than a fixed path so a move between realms
// (gnops → gov, or a versioned path) does not silently stop recording. The word
// is specific enough that a false match is unlikely.
const valopersMarker = "valopers"

// looksLikeAddress reports whether s is a gno bech32 account address.
func looksLikeAddress(s string) bool {
	return strings.HasPrefix(s, "g1") && len(s) == 40
}

// valoperSubject reads the validator address and moniker out of a valopers call.
//
// The argument layout differs per function, and taking args[0] as the moniker —
// which is what the frontend used to do — is right for exactly one of them:
//
//	Register(moniker, description, serverType, address, pubkey)
//	UpdateMoniker(address, newMoniker)
//	UpdateDescription(address, description)
//	UpdateKeepRunning / UpdateServerType / UpdateSigningKey(address, value)
//	DeleteFromAuthList(address, address)
//
// So for everything except Register and UpdateMoniker, args[0] is an address,
// and the old code recorded addresses as names. It also keyed on the caller,
// which is wrong twice over: Register carries the validator address in its
// arguments, and an admin can update an entry that is not their own.
//
// moniker is empty when the call does not set a name — most of them do not.
func valoperSubject(msg indexer.TxMessage) (address, moniker string) {
	args := msg.Value.Args
	switch msg.Value.Func {
	case "Register":
		if len(args) > 0 {
			moniker = args[0]
		}
		// The address is an argument, but fall back to the caller for a shorter
		// call than the current ABI.
		if len(args) > 3 && looksLikeAddress(args[3]) {
			address = args[3]
		} else {
			address = msg.Value.Caller
		}
	case "UpdateMoniker":
		if len(args) > 1 {
			moniker = args[1]
		}
		fallthrough
	default:
		if address == "" {
			if len(args) > 0 && looksLikeAddress(args[0]) {
				address = args[0]
			} else {
				address = msg.Value.Caller
			}
		}
	}
	return address, moniker
}

// recordValoper stores a validator registration when a call is one.
//
// Best effort: this feeds a display nicety, and losing one must not interrupt a
// sync pass.
func (s *Syncer) recordValoper(tx indexer.Transaction, msg indexer.TxMessage, blockTime string) {
	if !strings.Contains(msg.Value.PkgPath, valopersMarker) {
		return
	}
	address, moniker := valoperSubject(msg)
	if address == "" {
		return
	}
	if err := s.db.InsertValoperRegistration(
		s.networkID, tx.Hash, tx.BlockHeight, blockTime,
		msg.Value.Caller, msg.Value.Func, address, moniker, tx.Success,
	); err != nil {
		log.Printf("[%s] record valoper: %v", s.networkID, err)
	}
}

// backfillValoperBatch bounds how many historical registrations are repaired per
// pass. Each is one keyed request, and there are only ever a few hundred in
// total, so this closes quickly.
const backfillValoperBatch = 50

// backfillValopers recovers monikers for valopers calls stored before
// registrations were recorded.
//
// The call rows have everything except the moniker, which lives only in the
// call's arguments. Those are recoverable one transaction at a time by hash,
// which is a keyed lookup — unlike filtering all of history by pkg_path, which
// costs ~30s on a busy chain however little it returns.
func (s *Syncer) backfillValopers(ctx context.Context) {
	hashes, err := s.db.ValoperCallsMissingRegistration(s.networkID, backfillValoperBatch)
	if err != nil {
		log.Printf("[%s] valoper backfill: %v", s.networkID, err)
		return
	}
	if len(hashes) == 0 {
		return
	}

	recorded := 0
	for _, h := range hashes {
		tx, err := s.client.GetTransactionByHash(ctx, h)
		if err != nil {
			// Keep what we have and retry the rest next pass.
			log.Printf("[%s] valoper backfill: %v", s.networkID, err)
			break
		}
		if tx == nil {
			continue
		}
		for _, msg := range tx.Messages {
			if msg.Value.Typename != "MsgCall" {
				continue
			}
			if !strings.Contains(msg.Value.PkgPath, valopersMarker) {
				continue
			}
			s.recordValoper(*tx, msg, tx.BlockTime)
			recorded++
		}
	}
	if recorded > 0 {
		log.Printf("[%s] backfilled %d valoper registrations", s.networkID, recorded)
	}
}

// recordStorageEvents persists a transaction's storage deposits and unlocks,
// returning how many it stored.
//
// Piggybacked on the call walk rather than given its own pass: txFieldsLight
// already selects these events, so they arrive with every transaction the
// syncer fetches and were simply being dropped. A separate pass would re-fetch
// the same transactions to read a field already in hand.
//
// Failures are logged and skipped rather than aborting the walk. A storage row
// is derived detail — losing one costs a number on a page, where abandoning the
// pass costs every call and send behind it.
// backfillTokenTransfers walks the history the token ledger never saw.
//
// recordTokenTransfers rides the sync walk, and its comment says that is why it
// "needs no separate backfill pass". That holds for a database built from
// genesis by a binary that already had the feature. Sync resumes from the
// highest stored height, so on a database that already existed the ledger can
// only ever fill from the moment the feature shipped, and TokenSummaries then
// presents that window as an exact supply: a holder who last moved tokens
// before the cutoff is invisible, and a token minted before it has a supply of
// whatever moved after.
//
// Same shape as the other repairs: a bounded batch per pass, a cursor that
// survives restarts, and a stop condition that is reached rather than guessed.
// The events are already selected by the sync query, so this is a re-walk and
// not a new field.
func (s *Syncer) backfillTokenTransfers(ctx context.Context) {
	from, to, more, err := s.db.TokenBackfillRange(s.networkID, backfillTxBatch)
	if err != nil {
		log.Printf("[%s] token transfer backfill: %v", s.networkID, err)
		return
	}
	if !more {
		return
	}

	type blockTxs struct {
		txs []indexer.Transaction
		err error
	}
	heights := make([]int, 0, to-from)
	for h := from; h < to; h++ {
		heights = append(heights, h)
	}
	results := make([]blockTxs, len(heights))
	var wg sync.WaitGroup
	sem := make(chan struct{}, backfillConcurrency)
	for i, h := range heights {
		wg.Add(1)
		go func(i, h int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			txs, err := s.client.GetTransactionsByBlock(ctx, h)
			results[i] = blockTxs{txs: txs, err: err}
		}(i, h)
	}
	wg.Wait()

	// The cursor only advances over heights that actually answered. An
	// unhealthy indexer must cost a retry, never a silent hole in the ledger
	// that nothing will ever come back for.
	// Collect first, then resolve block times in one pass, because that is
	// where the canonical walk gets them: tx.BlockTime is not populated by
	// GetTransactionsByBlock, and a row written with an empty block_time would
	// land in the ledger and break the very window the page states.
	var answered []indexer.Transaction
	done := from
	for i, r := range results {
		if r.err != nil {
			log.Printf("[%s] token transfer backfill at %d: %v", s.networkID, heights[i], r.err)
			break
		}
		answered = append(answered, r.txs...)
		done = heights[i] + 1
	}
	stored := 0
	if len(answered) > 0 {
		times := s.fetchBlockTimes(ctx, answered)
		for _, tx := range answered {
			stored += s.recordTokenTransfers(tx, times[tx.BlockHeight])
		}
	}
	if done == from {
		return // nothing answered; leave the cursor alone and retry next pass
	}
	if err := s.db.SetTokenBackfillCursor(s.networkID, done); err != nil {
		log.Printf("[%s] token transfer backfill cursor: %v", s.networkID, err)
		return
	}
	log.Printf("[%s] token transfer backfill: %d..%d, %d transfer(s) recovered",
		s.networkID, from, done-1, stored)
}

// recordTokenTransfers stores the GRC20 Transfer events in a transaction.
//
// Rides the walk syncCalls already does: the events are in the payload being
// iterated, with `attrs` already selected, so this costs no extra query and
// needs no separate backfill pass.
//
// Only Transfer is stored. Approval says what an address is *allowed* to move,
// which changes no balance and would inflate every count it appeared in.
//
// ⚠️ The token is the `token` attribute, never ev.PkgPath. Every GRC20 event on
// the chain reports the library path (gno.land/p/nt/grc20/v0) there, so keying
// on it would collapse every asset on the chain into one.
func (s *Syncer) recordTokenTransfers(tx indexer.Transaction, blockTime string) int {
	if tx.Response == nil || !tx.Success {
		// A failed transaction moved nothing. Its events are still reported,
		// and counting them would invent supply.
		return 0
	}
	stored := 0
	for i, ev := range tx.Response.Events {
		if ev.Typename != "GnoEvent" || ev.Type != "Transfer" {
			continue
		}
		var t store.TokenTransfer
		for _, attr := range ev.Attrs {
			switch attr.Key {
			case "token":
				t.Token = attr.Value
			case "from":
				t.From = attr.Value
			case "to":
				t.To = attr.Value
			case "value":
				t.Value = store.ParseTokenValue(attr.Value)
			}
		}
		if t.Token == "" {
			// A Transfer without a token attribute is not one this ledger can
			// attribute, and a row keyed on "" would pool every such event into
			// a token that does not exist.
			continue
		}
		t.BlockHeight, t.BlockTime = tx.BlockHeight, blockTime
		if err := s.db.InsertTokenTransfer(s.networkID, tx.Hash, i, t); err != nil {
			log.Printf("[%s] store token transfer: %v", s.networkID, err)
			continue
		}
		stored++
	}
	return stored
}

func (s *Syncer) recordStorageEvents(tx indexer.Transaction, blockTime string) int {
	if tx.Response == nil {
		return 0
	}
	stored := 0
	for i, ev := range tx.Response.Events {
		var kind string
		var fee int
		switch ev.Typename {
		case "StorageDepositEvent":
			kind = "deposit"
			if ev.FeeDelta != nil {
				fee = ev.FeeDelta.Amount
			}
		case "StorageUnlockEvent":
			kind = "unlock"
			// Signed, so that summing the column answers "what did storage
			// cost" without every reader having to know which kinds subtract.
			if ev.FeeRefund != nil {
				fee = -ev.FeeRefund.Amount
			}
		default:
			continue
		}
		// bytes_delta is stored exactly as the chain emits it, which means
		// negative for an unlock: keeper.go sets BytesDelta to the realm's
		// signed storage diff, and gnovm/stdlibs/chain/emit_event.go says so on
		// the field. Negating it here would make SUM(bytes_delta) add freed
		// bytes to used ones, and every aggregate over this table assumes the
		// sign is the chain's (GetStorageDeltaTimeSeries splits on > 0 and < 0).
		// TestStorageBytesAndFeeAgree pins the invariant that catches a flip.
		bytesDelta := ev.BytesDelta
		// The event index is over all events, not over storage events only:
		// it has to stay stable across passes, and filtering first would
		// renumber rows whenever the event list changed shape.
		if err := s.db.InsertStorageEvent(s.networkID, tx.Hash, i, ev.PkgPath,
			tx.BlockHeight, blockTime, kind, bytesDelta, fee); err != nil {
			log.Printf("[%s] store storage event: %v", s.networkID, err)
			continue
		}
		stored++
	}
	return stored
}

func (s *Syncer) syncCalls(ctx context.Context) error {
	lastHeight, err := s.getLastRecentTransactionBlockHeight(ctx)
	if err != nil {
		return fmt.Errorf("last synced call height: %w", err)
	}
	// A send or memo whose write failed sits below rows that did get stored,
	// so the highest stored row alone would resume past it for good. An
	// earlier walk left a floor for that: start there when it is lower.
	floor, hasFloor, err := s.db.CallsRewalkFloor(s.networkID)
	if err != nil {
		return fmt.Errorf("calls re-walk floor: %w", err)
	}
	if hasFloor && lastHeight != nil && floor < *lastHeight {
		f := floor
		lastHeight = &f
	}

	// The tip as of *before* the walk: anything the indexer holds at or below
	// it is above lastHeight and reached by the walk, so a nil walk proves the
	// index complete through it even when no row lands near it (a quiet chain).
	// Read after the walk it could include blocks that arrived mid-walk and
	// were never fetched. A failed read writes nothing: never claim more than
	// was walked.
	tip, tipErr := s.client.LatestBlockHeight(ctx)
	if tipErr != nil {
		log.Printf("[%s] calls walk: tip unreadable, walked-through cursor not advanced: %v", s.networkID, tipErr)
	}

	callCount, sendCount, storageCount, transferCount, coinCount := 0, 0, 0, 0, 0
	sessionCount := 0
	// writeErrs counts sends and memos the walk saw but could not store. The
	// walk goes on, but the walked-through cursor is then not advanced: it
	// would vouch for heights whose sends are missing, and /grants would read
	// what they paid as never received.
	// failedAt is the lowest height among them: the next walk restarts below it.
	// The floor is persisted at each failure, not after the walk: a process
	// that dies later in this walk must still leave it in sync_state, or the
	// next walk resumes from the highest stored row above the failed one, runs
	// clean, advances the walked-through cursor and never re-reads the send.
	// LowerCallsRewalkFloor only lowers, so repeated calls are safe. When that
	// write itself fails, writeErrs > 0 already keeps the cursor where it is,
	// and the floor is tried once more after the walk.
	writeErrs, failedAt := 0, 0
	var floorErr error
	failed := func(h int) {
		if writeErrs == 0 || h < failedAt {
			failedAt = h
		}
		writeErrs++
		if ferr := s.db.LowerCallsRewalkFloor(s.networkID, h-1); ferr != nil {
			log.Printf("[%s] calls re-walk floor at %d not stored: %v", s.networkID, h-1, ferr)
			floorErr = ferr
		}
		if afterWriteFailureHook != nil {
			afterWriteFailureHook()
		}
	}
	err = walkTransactions(ctx, lastHeight, s.client.GetTransactionsFromHeight, func(txs []indexer.Transaction) {
		times := s.fetchBlockTimes(ctx, txs)
		for _, tx := range txs {
			bt := times[tx.BlockHeight]
			if !s.upsertTx(tx, bt) {
				failed(tx.BlockHeight)
			}
			storageCount += s.recordStorageEvents(tx, bt)
			transferCount += s.recordTokenTransfers(tx, bt)
			coinCount += s.recordCoinTransfers(tx, bt)
			sessionCount += s.recordSessions(tx, bt)
			for i, msg := range tx.Messages {
				switch msg.Value.Typename {
				case "MsgCall":
					if err := s.analyzer.ProcessCall(
						s.networkID,
						tx.Hash, tx.BlockHeight, i,
						bt,
						msg.Value.Caller,
						msg.Value.PkgPath,
						msg.Value.Func,
						msg.Value.Args,
						msg.Value.Send,
						tx.Success,
					); err != nil {
						log.Printf("[%s] process call: %v", s.networkID, err)
						continue
					}
					callCount++
					// The call row now keeps a bounded *preview* of the args
					// (see BuildArgsPreview), which is for reading and cannot
					// be parsed back. valoper_registrations still takes the
					// moniker from the raw list here, where it is exact.
					s.recordValoper(tx, msg, bt)
				case "BankMsgSend":
					if err := s.db.InsertBankSend(
						s.networkID,
						tx.Hash, tx.BlockHeight,
						bt,
						msg.Value.FromAddress,
						msg.Value.ToAddress,
						msg.Value.Amount,
						tx.Success,
					); err != nil {
						log.Printf("[%s] process send: %v", s.networkID, err)
						failed(tx.BlockHeight)
						continue
					}
					sendCount++
				}
			}
		}
	})
	log.Printf("[%s] synced %d calls, %d sends, %d storage events, %d token transfers, %d coin transfers, %d session grants",
		s.networkID, callCount, sendCount, storageCount, transferCount, coinCount, sessionCount)
	// Already stored by failed(); retried here only when that write failed,
	// even when the walk then broke: the rows stored above the failed one
	// already lift the resume height past it.
	if floorErr != nil {
		if ferr := s.db.LowerCallsRewalkFloor(s.networkID, failedAt-1); ferr != nil {
			return fmt.Errorf("calls re-walk floor: %w", ferr)
		}
	}
	if err != nil {
		return fmt.Errorf("walk transactions: %w", err)
	}
	if writeErrs > 0 {
		log.Printf("[%s] calls walk: %d send or memo writes failed from height %d, walked-through cursor not advanced, next walk restarts there", s.networkID, writeErrs, failedAt)
		return nil
	}
	// A clean walk from lastHeight passed any floor at or above it.
	if hasFloor {
		if err := s.db.ClearCallsRewalkFloor(s.networkID, lastHeight); err != nil {
			return fmt.Errorf("clear calls re-walk floor: %w", err)
		}
	}
	if tipErr == nil && tip > 0 {
		if err := s.db.SetCallsWalkedThrough(s.networkID, tip); err != nil {
			return fmt.Errorf("calls walked-through cursor: %w", err)
		}
	}
	return nil
}

func (s *Syncer) syncMsgRuns(ctx context.Context) error {
	lastHeight, err := s.getLastBlockHeight(ctx, "msg_runs")
	if err != nil {
		return err
	}

	count := 0
	err = walkTransactions(ctx, lastHeight, s.client.GetMsgRunTransactions, func(txs []indexer.Transaction) {
		times := s.fetchBlockTimes(ctx, txs)
		for _, tx := range txs {
			bt := times[tx.BlockHeight]
			s.upsertTx(tx, bt)
			for _, msg := range tx.Messages {
				if msg.Value.Typename == "MsgRun" && msg.Value.Package != nil {
					if err := s.analyzer.ProcessMsgRun(
						s.networkID,
						tx.Hash, tx.BlockHeight,
						bt,
						msg.Value.Caller,
						msg.Value.Package.Files,
						msg.Value.Send,
						tx.Success,
					); err != nil {
						log.Printf("[%s] process msgrun: %v", s.networkID, err)
						continue
					}
					count++
				}
			}
		}
	})
	log.Printf("[%s] synced %d msg_runs", s.networkID, count)
	return err
}

// The historical backfill's budget: how many height windows one sync pass walks,
// and how wide a window is.
//
// Sized against the rate limit, not against the work. An unbounded page (ask for
// everything above the cursor, take what the element cap returns) is a
// 10,000-row response every time, and running those back to back earned a **403
// Forbidden** from `indexer.gno.land` within about two minutes, from this
// container and from val1 alike (2026-09-23). Because the breaker is per-client
// and the syncer has one, that 403 stops packages and calls syncing too: a
// backfill nobody is waiting on must not be able to take the live sync down.
//
// 20,000 blocks over mainnet's ~250,000 is about 13 windows, so four per pass
// finishes in roughly four passes, two minutes at the 30s interval, in requests
// small enough to disappear into the traffic the syncer already makes.
const (
	coinBackfillWindowsPerPass = 4
	coinBackfillWindowBlocks   = 20000
)

// recordCoinTransfers stores the native transfer legs in a transaction.
//
// Rides the walk syncCalls already does, exactly as recordTokenTransfers does
// for GRC20: the events are in the payload being iterated, so this costs no
// extra query and no separate pass. The shared field template carries the
// TransferEvent fragment now (gated on the type being defined), which is what
// makes them visible here at all; before that they were fetched only by the
// defi tab's own per-request walk.
func (s *Syncer) recordCoinTransfers(tx indexer.Transaction, blockTime string) int {
	if tx.Response == nil || !tx.Success {
		// A reverted transaction still reports its events, and counting those
		// would invent transfers that never settled. Same rule as the token
		// ledger, and the same reason CoinFlows filters success: true.
		return 0
	}
	stored := 0
	for i, ev := range tx.Response.Events {
		if ev.Typename != "TransferEvent" {
			continue
		}
		if ev.From == "" && ev.To == "" {
			// Neither end named is not a leg anyone can attribute. An empty
			// *single* end is meaningful (the chain itself: a fee collector, a
			// genesis allocation) and is kept.
			continue
		}
		if err := s.db.InsertCoinTransfer(s.networkID, tx.Hash, i, store.CoinTransfer{
			From:        ev.From,
			To:          ev.To,
			Coins:       ev.Coins,
			Ugnot:       store.ParseUgnot(ev.Coins),
			BlockHeight: tx.BlockHeight,
			BlockTime:   blockTime,
		}); err != nil {
			log.Printf("[%s] store coin transfer: %v", s.networkID, err)
			continue
		}
		stored++
	}
	return stored
}

// backfillCoinTransfers walks the history the live pass will never revisit.
//
// The live half rides syncCalls, whose cursor is the highest height already in
// `calls` or `bank_sends`, so on an existing database it starts at the tip and
// everything below it stays invisible. That is precisely how the GRC20 ledger
// shipped, and why /tokens reported a truncated supply as exact on every
// deployment that predated it. This table does not get to repeat it.
//
// Cursor-driven and resumable: one bounded chunk per pass, the reached height
// persisted, and a done marker so a finished chain stops asking. Overlap with
// the live half is harmless and expected, because the insert is INSERT OR IGNORE
// on (network, tx_hash, event_idx).
//
// No target height is recorded. The walk simply runs to the tip, and the live
// pass covers the tip forward, so their union has no gap at any interleaving.
func (s *Syncer) backfillCoinTransfers(ctx context.Context) {
	done, err := s.db.GetSyncState(store.CoinBackfillDoneKey(s.networkID))
	if err != nil {
		log.Printf("[%s] coin backfill: read done marker: %v", s.networkID, err)
		return
	}
	if done == "1" {
		return
	}

	// The tip is the finish line, read once per pass. A window walk needs an end
	// to stop at, and deriving one from the rows would stop early on any stretch
	// of chain where nobody moved a coin.
	tip, err := s.client.LatestBlockHeight(ctx)
	if err != nil {
		if errors.Is(err, indexer.ErrNoTransferEvents) {
			s.markCoinBackfillDone("indexer does not define TransferEvent")
			return
		}
		log.Printf("[%s] coin backfill: tip: %v", s.networkID, err)
		return
	}

	cursor := 0
	if raw, err := s.db.GetSyncState(store.CoinBackfillCursorKey(s.networkID)); err == nil && raw != "" {
		if h, convErr := strconv.Atoi(raw); convErr == nil {
			cursor = h
		}
	}

	windows, stored := 0, 0
	for windows < coinBackfillWindowsPerPass {
		if cursor >= tip {
			s.markCoinBackfillDone(fmt.Sprintf("reached the tip at height %d", tip))
			break
		}
		// Half-open, exclusive at both ends the way the indexer reads gt/lt, so
		// `before` is one past the last height this window covers.
		before := min(cursor+coinBackfillWindowBlocks+1, tip+1)
		txs, truncated, err := s.client.CoinTransferWindow(ctx, cursor, before)
		if err != nil {
			if errors.Is(err, indexer.ErrNoTransferEvents) {
				// Not a failure and not worth retrying every 30 seconds: this
				// chain's indexer cannot answer the question at all. Marking it
				// done stops the asking; a later indexer upgrade is a manual
				// clear of the key, the same as any other backfill marker.
				s.markCoinBackfillDone("indexer does not define TransferEvent")
			} else {
				// Everything else is transient, and the cursor is already
				// stored: the next pass picks up exactly where this one stopped.
				log.Printf("[%s] coin backfill: %v", s.networkID, err)
			}
			return
		}

		if len(txs) > 0 {
			times := s.fetchBlockTimes(ctx, txs)
			for _, tx := range txs {
				stored += s.recordCoinTransfers(tx, times[tx.BlockHeight])
			}
		}

		// A truncated window is not finished, so resume inside it rather than
		// jumping to its end: skipping here would lose every leg above the cut
		// permanently, because nothing ever revisits a height below the cursor.
		next := before - 1
		if truncated && len(txs) > 0 {
			next = txs[len(txs)-1].BlockHeight
		}
		if next <= cursor {
			// No forward progress is possible, which means one block holds more
			// matching transactions than a query can return. Stopping beats
			// looping on it forever.
			log.Printf("[%s] coin backfill: stuck at height %d, stopping", s.networkID, cursor)
			return
		}
		cursor = next
		if err := s.db.SetSyncState(store.CoinBackfillCursorKey(s.networkID), strconv.Itoa(cursor)); err != nil {
			log.Printf("[%s] coin backfill: save cursor: %v", s.networkID, err)
			return
		}
		windows++
	}
	if stored > 0 {
		log.Printf("[%s] coin backfill: %d legs over %d window(s), at height %d of %d",
			s.networkID, stored, windows, cursor, tip)
	}
}

func (s *Syncer) markCoinBackfillDone(reason string) {
	if err := s.db.SetSyncState(store.CoinBackfillDoneKey(s.networkID), "1"); err != nil {
		log.Printf("[%s] coin backfill: mark done: %v", s.networkID, err)
		return
	}
	log.Printf("[%s] coin backfill: done, %s", s.networkID, reason)
}

// backfillMessageArgs fills calls.args, calls.send, msg_runs.send and
// package_submissions.send on the history that was synced before those columns
// existed.
//
// Unlike recordStorageEvents and recordTokenTransfers, this cannot ride the
// forward walk alone. The fields come off the same message payload the walk
// already fetches, so new rows are complete the moment this ships; but sync
// resumes from the highest stored height and never revisits, so every row
// already in the database would keep an empty args forever. On the instance
// this was written for that is the entire visible history of every account.
//
// Walks backwards from the tip on purpose: see ArgsBackfillRange. Each batch
// makes the most-read pages better immediately rather than after the whole
// chain is done.
//
// Idempotent by construction. It UPDATEs rows by primary key and never
// inserts, so a batch replayed after a crash writes the same values, a row the
// sync has since rewritten is left correct, and the sync cursor (derived from
// MAX(block_height)) cannot move as a side effect.
func (s *Syncer) backfillMessageArgs(ctx context.Context) {
	heights, err := s.db.ArgsBackfillHeights(s.networkID, backfillArgsBatch)
	if err != nil {
		log.Printf("[%s] args backfill: %v", s.networkID, err)
		return
	}
	if len(heights) == 0 {
		return // every height below the cursor is done
	}

	type blockTxs struct {
		txs []indexer.Transaction
		err error
	}
	results := make([]blockTxs, len(heights))
	var wg sync.WaitGroup
	sem := make(chan struct{}, backfillConcurrency)
	for i, h := range heights {
		wg.Add(1)
		go func(i, h int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			txs, err := s.client.GetTransactionsByBlock(ctx, h)
			results[i] = blockTxs{txs: txs, err: err}
		}(i, h)
	}
	wg.Wait()

	// The cursor only moves over heights that actually answered, and the
	// heights run newest-first, so a failure halfway leaves the older half for
	// the next pass instead of skipping it. An indexer having a bad minute must
	// cost a retry, never a hole nothing comes back for.
	done, processed := -1, 0
	filled := 0
	for i, r := range results {
		if r.err != nil {
			log.Printf("[%s] args backfill at %d: %v", s.networkID, heights[i], r.err)
			break
		}
		for _, tx := range r.txs {
			filled += s.fillMessageArgs(tx)
		}
		done, processed = heights[i], processed+1
	}
	if done < 0 {
		return // nothing answered; leave the cursor alone and retry next pass
	}
	if err := s.db.SetArgsBackfillCursor(s.networkID, done); err != nil {
		log.Printf("[%s] args backfill cursor: %v", s.networkID, err)
		return
	}
	log.Printf("[%s] args backfill: %d..%d, %d of %d height(s), %d message(s) filled",
		s.networkID, done, heights[0], processed, len(heights), filled)
}

// fillMessageArgs updates one transaction's already-stored message rows,
// returning how many it touched.
//
// A message whose row is absent updates nothing and is not an error: the walk
// covers blocks, and a block can hold a message type this database does not
// record.
func (s *Syncer) fillMessageArgs(tx indexer.Transaction) int {
	n := 0
	for i, msg := range tx.Messages {
		var err error
		switch msg.Value.Typename {
		case "MsgCall":
			err = s.db.UpdateCallArgsAndSend(s.networkID, tx.Hash, i,
				store.BuildArgsPreview(msg.Value.Args), msg.Value.Send)
		case "MsgAddPackage":
			err = s.db.UpdatePackageSubmissionSend(s.networkID, tx.Hash, i, msg.Value.Send)
		case "MsgRun":
			// Keyed on caller rather than msg_index: msg_runs uniques on
			// (network, tx_hash, caller), so that is the row that exists.
			err = s.db.UpdateMsgRunSend(s.networkID, tx.Hash, msg.Value.Caller, msg.Value.Send)
		default:
			continue
		}
		if err != nil {
			log.Printf("[%s] args backfill %s#%d: %v", s.networkID, tx.Hash, i, err)
			continue
		}
		n++
	}
	return n
}
