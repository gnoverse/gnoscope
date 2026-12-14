package syncer

import (
	"context"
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
