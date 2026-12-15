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
