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
		want     int
		wantOK   bool
	}{
		{"quiet chain: cursor at tip far above last send", 0, 5000, false, false, 5000, true},
		{"tip unreadable: no cursor", 0, 5000, true, false, 0, false},
		{"walk fails: no cursor", 0, 5000, false, true, 0, false},
		{"walk fails: prior cursor kept", 4000, 5000, false, true, 4000, true},
		{"tip went backwards: never lowered", 6000, 5000, false, false, 6000, true},
		{"tip advances: raised", 4000, 5000, false, false, 5000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, fake, db := newTestSyncer(t, "gnoland1")
			fake.Add(indexer.Send(100, when, "g1from", "g1to", "1ugnot"))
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
