package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"html"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gnoverse/gnoscope/pkg/grants"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// The /grants redesign (2026-12-15) changed markup only. These pin the contract
// Ryan's batch 2 run depends on: every form field and query parameter the page
// had before, the script shown being the script served, and the golden script.

// grantsGoldenSHA256 is testdata/script.golden as of the redesign. A change
// here is a change to the generated script, not to the page.
const grantsGoldenSHA256 = "8200e9f850522025e3650ea246607537609bbca962430c35f3d78ff09e498156"

func TestGrantsGoldenUnchanged(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "grants", "testdata", "script.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != grantsGoldenSHA256 {
		t.Errorf("script.golden sha256 = %x, want %s", sum, grantsGoldenSHA256)
	}
}

var grantsPreRe = regexp.MustCompile(`(?s)<pre id="script">(.*?)</pre>`)

func TestGrantsPageContract(t *testing.T) {
	a, list := grantsListSetup(t)
	fields := []string{
		`name="sort"`, `name="desc"`, `name="list"`, `name="listfile"`, `name="mode"`,
		`name="min"`, `name="from"`, `name="funder"`, `name="senders"`,
		`id="gf" method="post" action="" enctype="multipart/form-data"`,
		`<option value="new"`, `<option value="topup"`,
		`href="?refresh=1" rel="nofollow"`,
	}
	for _, tc := range []struct {
		name   string
		page   func() string
		sh     func() string
		extras []string
	}{
		{
			name: "GET, no list",
			page: func() string {
				rec := httptest.NewRecorder()
				a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
				return rec.Body.String()
			},
			sh: func() string {
				rec := httptest.NewRecorder()
				a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
				return rec.Body.String()
			},
			extras: []string{"?sort=addr&amp;desc=1", "?sort=delta&amp;desc=0", "format=sh", "format=csv", " GNOT to " + grantFrom},
		},
		{
			name: "POST, with the sheet",
			page: func() string {
				return grantsPost(t, a, map[string]string{"from": grantFrom, "list": list, "mode": "topup"}, "").Body.String()
			},
			sh: func() string {
				return grantsPost(t, a, map[string]string{"from": grantFrom, "list": list, "mode": "topup", "format": "sh"}, "").Body.String()
			},
			extras: []string{`form="gf" name="format" value="sh"`, `form="gf" name="format" value="csv"`, "Eligibility list: mode topup", "unmatched<b>4</b>"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := tc.page()
			for _, want := range append(fields, tc.extras...) {
				if !strings.Contains(page, want) {
					t.Errorf("page lacks %q", want)
				}
			}
			m := grantsPreRe.FindStringSubmatch(page)
			if m == nil {
				t.Fatal("page shows no script")
			}
			if got, want := html.UnescapeString(m[1]), tc.sh(); got != want {
				t.Errorf("script on the page differs from format=sh:\n%s\n---\n%s", got, want)
			}
		})
	}
}

func TestGrantsDisplayHelpers(t *testing.T) {
	for _, tc := range []struct{ fn, in, want string }{
		{"short", grantA, grantA[:6] + "…" + grantA[len(grantA)-4:]},
		{"short", "g1short", "g1short"},
		{"balance", "1000000ugnot", "1.00"},
		{"balance", `"1234560000ugnot"`, "1,234.56"},
		{"balance", "5foo,250000ugnot", "0.25"},
		{"balance", "", ""},
		{"balance", "unknown", ""},
	} {
		got := grantsShortAddr(tc.in)
		if tc.fn == "balance" {
			got = grantsBalanceGnot(tc.in)
		}
		if got != tc.want {
			t.Errorf("%s(%q) = %q, want %q", tc.fn, tc.in, got, tc.want)
		}
	}
}

// Batch 2 (2026-12-16) was downloaded in mode new by mistake: the mode select
// sat in the main form. It now lives in the advanced disclosure, topup first
// and selected by default, and mode new says what it leaves out.
func TestGrantsModeTucked(t *testing.T) {
	a, list := grantsListSetup(t)
	advRe := regexp.MustCompile(`(?s)<details class="adv"[^>]*>(.*?)</details>`)
	for _, tc := range []struct {
		name, mode string
		open, warn bool
	}{
		{"default", "", false, false},
		{"topup", "topup", false, false},
		{"new", "new", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]string{"from": grantFrom, "list": list}
			if tc.mode != "" {
				fields["mode"] = tc.mode
			}
			page := grantsPost(t, a, fields, "").Body.String()
			adv := advRe.FindStringSubmatch(page)
			if adv == nil || !strings.Contains(adv[1], `name="mode"`) {
				t.Fatal("the mode select is not inside the advanced disclosure")
			}
			if n := strings.Count(page, `name="mode"`); n != 1 {
				t.Errorf("%d mode fields, want 1", n)
			}
			if got := strings.Contains(page, `<details class="adv" open>`); got != tc.open {
				t.Errorf("advanced open = %v, want %v", got, tc.open)
			}
			want := `<option value="topup" selected>`
			if tc.mode == "new" {
				want = `<option value="new" selected>`
			}
			if !strings.Contains(page, want) {
				t.Errorf("page lacks %q", want)
			}
			if got := strings.Contains(page, "Mode new: top-ups are skipped."); got != tc.warn {
				t.Errorf("mode new warning = %v, want %v", got, tc.warn)
			}
			// grantA is due 100 and got 50 in batch 1: mode new leaves its 50 out.
			if tc.warn && !strings.Contains(page, "1 address paid before is still owed 50 GNOT") {
				t.Error("the warning does not count the skipped top-up")
			}
		})
	}
}

// After batch 2, Ryan pasted the gnokey tx hashes to someone to check on
// chain. The page lists the grant transactions itself, hex and base64, and
// says plainly when nothing is left to pay.
func TestGrantsBatchesSent(t *testing.T) {
	a, list := grantsListSetup(t)
	const (
		hex1 = "74344059be47589b688ddc5bcb9aa65a077a03f5e0a4b249e22077368ac093a8"
		hex2 = "a3fcc06d97a1d733ad22c7b7187ba463d7df097795969f3f11095780580a359c"
	)
	page := func() string {
		grantsReadsReset()
		return grantsPost(t, a, map[string]string{"from": grantFrom, "list": list}, "").Body.String()
	}
	before := page()
	if strings.Contains(before, "Batch complete") {
		t.Fatal("complete before anything was sent")
	}
	if !strings.Contains(before, `id="sent"`) || !strings.Contains(before, "B1") {
		t.Error("batch 1 (tx B1) is not listed")
	}
	h := grantsTestHead - 2
	for _, b := range []struct{ hexh, to, amt string }{
		{hex1, grantB, "150000000ugnot"},
		{hex2, grantA, "50000000ugnot"},
	} {
		h++
		_, b64 := grantsTxHashes(b.hexh)
		if err := a.db.UpsertTxMemos(grantsPayNetwork, []store.TxMemoRow{{Hash: b64, Memo: grants.Memo, BlockHeight: h, BlockTime: "2026-12-16T01:12:40Z"}}); err != nil {
			t.Fatal(err)
		}
		// From a key nobody listed: the memo alone makes it a grant.
		if err := a.db.InsertBankSend(grantsPayNetwork, b64, h, "2026-12-16T01:12:40Z", grantC, b.to, b.amt, true); err != nil {
			t.Fatal(err)
		}
	}
	after := page()
	_, b64 := grantsTxHashes(hex1)
	for _, want := range []string{
		"Batch complete: nothing left to pay</b>, 2 addresses settled, 250.00 GNOT sent",
		`href="/tx/` + hex1 + `?network=` + grantsPayNetwork + `"`,
		html.EscapeString(b64),
		`id="showall" aria-label="also show the rows with nothing to pay" checked`,
	} {
		if !strings.Contains(after, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if i1, i2 := strings.Index(after, hex2), strings.Index(after, hex1); i1 < 0 || i2 < 0 || i1 > i2 {
		t.Error("batches are not newest first")
	}
	if strings.Contains(after, `id="s3"`) || strings.Contains(after, `id="s4"`) {
		t.Error("steps 3 and 4 still shown with nothing to pay")
	}
}

func TestGrantsTxHashes(t *testing.T) {
	const hx = "74344059be47589b688ddc5bcb9aa65a077a03f5e0a4b249e22077368ac093a8"
	_, b64 := grantsTxHashes(hx)
	for _, tc := range []struct{ in, hex, b64 string }{
		{b64, hx, b64},
		{hx, hx, b64},
		{"0x" + strings.ToUpper(hx), hx, b64},
		{"B1", "", "B1"},
	} {
		h, b := grantsTxHashes(tc.in)
		if h != tc.hex || b != tc.b64 {
			t.Errorf("grantsTxHashes(%q) = %q, %q; want %q, %q", tc.in, h, b, tc.hex, tc.b64)
		}
	}
}
