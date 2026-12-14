package syncer

import (
	"context"
	"strconv"
	"testing"

	"github.com/gnoverse/gnoscope/pkg/indexer"
)

// The walked-through cursor is the indexer tip read before a walk that
// succeeded: written only then, and never lowered.
func TestCallsWalkedThroughCursor(t *testing.T) {
	const when = "2026-12-11T10:00:00Z"
	for _, tc := range []struct {
		name     string
		prior    int // 0: no cursor stored
		tip      int
		tipFails bool
		walkFail bool
		sendFail bool // InsertBankSend fails: logged and skipped by the walk
		memoFail bool // UpsertTxMemos fails
		want     int
		wantOK   bool
	}{
		{"send write fails: no cursor", 0, 5000, false, false, true, false, 0, false},
		{"send write fails: prior cursor kept", 4000, 5000, false, false, true, false, 4000, true},
		{"memo write fails: no cursor", 0, 5000, false, false, false, true, 0, false},
		{"quiet chain: cursor at tip far above last send", 0, 5000, false, false, false, false, 5000, true},
		{"tip unreadable: no cursor", 0, 5000, true, false, false, false, 0, false},
		{"walk fails: no cursor", 0, 5000, false, true, false, false, 0, false},
		{"walk fails: prior cursor kept", 4000, 5000, false, true, false, false, 4000, true},
		{"tip went backwards: never lowered", 6000, 5000, false, false, false, false, 6000, true},
		{"tip advances: raised", 4000, 5000, false, false, false, false, 5000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, fake, db := newTestSyncer(t, "gnoland1")
			send := indexer.Send(100, when, "g1from", "g1to", "1ugnot")
			send.Memo = "Gnome Tavern gas grant"
			fake.Add(send)
			for table, on := range map[string]bool{"bank_sends": tc.sendFail, "tx_memos": tc.memoFail} {
				if on {
					if _, err := db.SQL().Exec(`CREATE TRIGGER fail_` + table + ` BEFORE INSERT ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
						t.Fatal(err)
					}
				}
			}
			fake.SetLatestHeight(tc.tip)
			if tc.prior > 0 {
				if err := db.SetCallsWalkedThrough("gnoland1", tc.prior); err != nil {
					t.Fatal(err)
				}
			}
			fake.TipFailing = tc.tipFails
			if tc.walkFail {
				fake.GQLError = "walk broke"
			}
			err := sy.syncCalls(context.Background())
			if tc.walkFail != (err != nil) {
				t.Fatalf("syncCalls err = %v, walkFail = %v", err, tc.walkFail)
			}
			got, ok, err := db.CallsWalkedThrough("gnoland1")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("cursor = %d, %v; want %d, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// The floor is in sync_state as soon as the write failed, not only once the
// walk ended: a walk killed after the failure (here a panic from the hook, as
// a dying process) must still leave it, or the next walk resumes from the
// highest stored row, runs clean and never re-reads the dropped send.
func TestCallsRewalkFloorSurvivesAbortedWalk(t *testing.T) {
	const when = "2026-12-11T10:00:00Z"
	for _, tc := range []struct {
		name   string
		table  string
		failAt int
	}{
		{"send write fails, walk killed", "bank_sends", 100},
		{"memo write fails, walk killed", "tx_memos", 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, fake, db := newTestSyncer(t, "gnoland1")
			// failAt fails, 200 is stored above it, 300 fails too and the
			// process dies there: the resume height is then 200, past failAt.
			for _, h := range []int{100, 200, 300} {
				send := indexer.Send(h, when, "g1from", "g1to", "1ugnot")
				send.Memo = "Gnome Tavern gas grant"
				fake.Add(send)
			}
			fake.SetLatestHeight(400)
			trigger := `CREATE TRIGGER fail_once BEFORE INSERT ON ` + tc.table +
				` WHEN NEW.block_height IN (` + strconv.Itoa(tc.failAt) + `, 300) BEGIN SELECT RAISE(ABORT, 'disk full'); END`
			if _, err := db.SQL().Exec(trigger); err != nil {
				t.Fatal(err)
			}
			type killed struct{}
			nFail := 0
			afterWriteFailureHook = func() {
				if nFail++; nFail == 2 {
					panic(killed{})
				}
			}
			t.Cleanup(func() { afterWriteFailureHook = nil })
			func() {
				defer func() {
					if r := recover(); r == nil {
						t.Fatal("walk was not killed: no write failed")
					} else if _, ok := r.(killed); !ok {
						panic(r)
					}
				}()
				_ = sy.syncCalls(context.Background())
			}()
			afterWriteFailureHook = nil
			floor, ok, err := db.CallsRewalkFloor("gnoland1")
			if err != nil || !ok || floor != tc.failAt-1 {
				t.Fatalf("floor after the killed walk = %d, %v, %v; want %d", floor, ok, err, tc.failAt-1)
			}
			if _, walked, _ := db.CallsWalkedThrough("gnoland1"); walked {
				t.Fatal("walked-through cursor set by a killed walk")
			}
			// Next run: failure gone. It must start at the floor and re-read
			// the dropped row, not resume above it.
			if _, err := db.SQL().Exec(`DROP TRIGGER fail_once`); err != nil {
				t.Fatal(err)
			}
			if err := sy.syncCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM `+tc.table+` WHERE block_height = ?`, tc.failAt).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("%s rows at %d after the next walk = %d, want 1", tc.table, tc.failAt, n)
			}
			if _, ok, _ := db.CallsRewalkFloor("gnoland1"); ok {
				t.Error("floor still set after a clean walk passed it")
			}
		})
	}
}

// A failed write whose floor cannot be persisted keeps the walked-through
// cursor where it was: nothing vouches for the dropped send.
func TestCallsRewalkFloorPersistFails(t *testing.T) {
	const when = "2026-12-11T10:00:00Z"
	sy, fake, db := newTestSyncer(t, "gnoland1")
	send := indexer.Send(100, when, "g1from", "g1to", "1ugnot")
	send.Memo = "Gnome Tavern gas grant"
	fake.Add(send)
	fake.SetLatestHeight(300)
	for _, q := range []string{
		`CREATE TRIGGER fail_send BEFORE INSERT ON bank_sends BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
		`CREATE TRIGGER fail_floor_ins BEFORE INSERT ON sync_state WHEN NEW.key LIKE 'calls_rewalk_floor:%' BEGIN SELECT RAISE(ABORT, 'disk full'); END`,
	} {
		if _, err := db.SQL().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := sy.syncCalls(context.Background()); err == nil {
		t.Fatal("syncCalls = nil, want the floor write error")
	}
	if _, walked, _ := db.CallsWalkedThrough("gnoland1"); walked {
		t.Fatal("walked-through cursor advanced although the floor was not stored")
	}
}

// A send or memo write that fails below a later row that succeeded leaves a
// re-walk floor: the next walk starts below the failed height instead of the
// highest stored row, and the floor goes only once a clean walk passed it.
func TestCallsRewalkFloor(t *testing.T) {
	const when = "2026-12-11T10:00:00Z"
	for _, tc := range []struct {
		name      string
		table     string // table whose inserts fail at failAt on the first walk
		failAt    int
		priorFlr  int  // 0: no floor stored before the first walk
		fixed     bool // the failure is gone for the second walk
		wantFloor int  // after the first walk
		wantAfter bool // a floor still exists after the second walk
	}{
		{"send at 100 fails, 200 stored: floor 99, refetched and cleared", "bank_sends", 100, 0, true, 99, false},
		{"memo at 100 fails, 200 stored: floor 99, refetched and cleared", "tx_memos", 100, 0, true, 99, false},
		{"send at 200 fails: a lower prior floor is kept", "bank_sends", 200, 50, true, 50, false},
		{"still failing: floor kept", "bank_sends", 100, 0, false, 99, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, fake, db := newTestSyncer(t, "gnoland1")
			for _, h := range []int{100, 200} {
				send := indexer.Send(h, when, "g1from", "g1to", "1ugnot")
				send.Memo = "Gnome Tavern gas grant"
				fake.Add(send)
			}
			fake.SetLatestHeight(300)
			if tc.priorFlr > 0 {
				if err := db.LowerCallsRewalkFloor("gnoland1", tc.priorFlr); err != nil {
					t.Fatal(err)
				}
			}
			trigger := `CREATE TRIGGER fail_once BEFORE INSERT ON ` + tc.table +
				` WHEN NEW.block_height = ` + strconv.Itoa(tc.failAt) + ` BEGIN SELECT RAISE(ABORT, 'disk full'); END`
			if _, err := db.SQL().Exec(trigger); err != nil {
				t.Fatal(err)
			}
			if err := sy.syncCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			floor, ok, err := db.CallsRewalkFloor("gnoland1")
			if err != nil || !ok || floor != tc.wantFloor {
				t.Fatalf("floor after the failed walk = %d, %v, %v; want %d", floor, ok, err, tc.wantFloor)
			}
			if h, _ := db.LastCallOrSendHeight(context.Background(), "gnoland1"); tc.failAt == 100 && (h == nil || *h != 200) {
				t.Fatalf("last stored height = %v, want 200: the case needs a stored row above the failed one", h)
			}
			if tc.fixed {
				if _, err := db.SQL().Exec(`DROP TRIGGER fail_once`); err != nil {
					t.Fatal(err)
				}
			}
			if err := sy.syncCalls(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, ok, _ := db.CallsRewalkFloor("gnoland1"); ok != tc.wantAfter {
				t.Errorf("floor after the second walk present = %v, want %v", ok, tc.wantAfter)
			}
			var n int
			q := `SELECT COUNT(*) FROM ` + tc.table + ` WHERE block_height = ?`
			if err := db.SQL().QueryRow(q, tc.failAt).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if tc.fixed && n != 1 {
				t.Errorf("%s rows at %d after the re-walk = %d, want 1: the failed row was never fetched again", tc.table, tc.failAt, n)
			}
			_, walked, _ := db.CallsWalkedThrough("gnoland1")
			if walked != tc.fixed {
				t.Errorf("walked-through cursor set = %v, want %v", walked, tc.fixed)
			}
		})
	}
}
