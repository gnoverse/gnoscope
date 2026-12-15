package httpapi

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gnoverse/gnoscope/pkg/grants"
)

const grantC = "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"

// grantsPost serves a multipart POST of fields (and an uploaded listfile when
// file is non-empty) to /grants.
func grantsPost(t *testing.T, a *API, fields map[string]string, file string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if file != "" {
		fw, err := mw.CreateFormFile("listfile", "sheet.csv")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(file))
	}
	_ = mw.Close()
	req := httptest.NewRequest("POST", GrantsPath, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	a.HandleGrants(rec, req)
	return rec
}

// grantsListSetup: grantA is due 100 and got 50 in batch 1; grantB is due 150,
// got nothing, and deployed a realm under the sender's namespace; grantC is
// due 50 and is in no list. Returns the screening fixture with Prose Board
// (grantC's) rewritten to name no path, so it lands in unmatched.
func grantsListSetup(t *testing.T) (*API, string) {
	t.Helper()
	a, db := grantsTestAPI(t)
	grantsTestPay(t, a, db, grantsTestHead-1, grantsTestHead)
	grantsState.mu.Lock()
	grantsState.snap = &grantsSnapshot{At: time.Now(), GasPriceGas: 1000, GasPriceUgnot: 1, Creators: []grantCreator{
		{Addr: grantA, CostUgnot: 60 * grants.Ugnot, Packages: []grantPkgMeasure{{Path: "gno.land/r/dice/game"}}},
		{Addr: grantB, CostUgnot: 120 * grants.Ugnot, Packages: []grantPkgMeasure{{Path: "gno.land/r/" + grantSender + "/quest"}}},
		{Addr: grantC, CostUgnot: 10 * grants.Ugnot, Packages: []grantPkgMeasure{{Path: "gno.land/r/other/x"}}},
	}}
	grantsState.mu.Unlock()
	when := time.Now().UTC().Format(time.RFC3339)
	for _, p := range []struct{ path, creator string }{
		{"gno.land/r/dice/game", grantA},
		{"gno.land/p/dice/rng", grantA},
		{"gno.land/r/" + grantSender + "/quest", grantB},
		{"gno.land/r/other/x", grantC},
	} {
		if err := db.UpsertPackage(grantsSourceNetwork, p.path, "x", p.creator, "TX"+p.path, 10, when, true, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.InsertBankSend(grantsPayNetwork, "B1", 5, when, grantSender, grantA, "50000000ugnot", true); err != nil {
		t.Fatal(err)
	}
	sheet, err := os.ReadFile(filepath.Join("..", "grants", "testdata", "screening.csv"))
	if err != nil {
		t.Fatal(err)
	}
	list := strings.Replace(string(sheet), "latest.testnets.gno.land/r/prose/board", "a realm", 1)
	list = strings.Replace(list, "https://gnoweb.onyx.example.com/r/prose/board/render.gno", "", 1)
	return a, list
}

func TestGrantsEligibilityList(t *testing.T) {
	a, list := grantsListSetup(t)
	parsed, err := grants.ParseList([]byte(list))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode string
		upload     bool
		pays, not  []string
	}{
		{"topup by default", "", false, []string{grantA + " 50\n", grantB + " 150\n", `MODE="topup"`}, []string{grantC}},
		{"new, uploaded", "new", true, []string{grantB + " 150\n", `MODE="new"`}, []string{grantA + " ", grantC}},
		{"topup", "topup", false, []string{grantA + " 50\n", grantB + " 150\n", `MODE="topup"`}, []string{grantC}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]string{"from": grantFrom, "format": "sh"}
			if tc.mode != "" {
				fields["mode"] = tc.mode
			}
			file := ""
			if tc.upload {
				file = list
			} else {
				fields["list"] = list
			}
			rec := grantsPost(t, a, fields, file)
			sh := rec.Body.String()
			if rec.Code != 200 {
				t.Fatalf("status %d: %s", rec.Code, sh)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", cc)
			}
			for _, want := range append(tc.pays, `LIST_SHA256="`+parsed.Hash+`"`) {
				if !strings.Contains(sh, want) {
					t.Errorf("script lacks %q", want)
				}
			}
			for _, bad := range tc.not {
				if strings.Contains(sh, bad) {
					t.Errorf("script pays %q", bad)
				}
			}
		})
	}

	// The page: summary, builds per row, the unmatched table.
	rec := grantsPost(t, a, map[string]string{"from": grantFrom, "list": list, "mode": "new"}, "")
	page := rec.Body.String()
	for _, want := range []string{
		"Eligibility list: mode new",
		"eligible builds<b>6</b>",  // six rows passed, the In review and Did not pass ones are out
		"matched creators<b>2</b>", // grantA (Tavern Dice), grantB (Namespaced Quest)
		"already paid (batch 1)<b>1</b>",
		"to pay now<b>1</b>",
		"total, GNOT<b>150</b>",
		"unmatched<b>4</b>", // Address Only (deployed nothing here), Ghost Realm, No Path, Prose Board
		"Address Only",
		"Namespaced Quest",
		"Ghost Realm", "https://dorahacks.io/buidl/105",
		"No Path", "Prose Board",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "/address/"+grantC+"?") {
		t.Error("the page lists a creator the list does not name")
	}

	// CSV of the rows to pay.
	rec = grantsPost(t, a, map[string]string{"list": list, "format": "csv", "mode": "topup"}, "")
	csvOut := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(csvOut, "address,builds,realms counted,cost GNOT,due GNOT,received GNOT,pay GNOT\n") {
		t.Fatalf("csv: %d %q", rec.Code, csvOut)
	}
	for _, want := range []string{
		grantA + ",Tavern Dice,gno.land/r/dice/game,60.00,100,50.00,50\n",
		grantB + ",Namespaced Quest,gno.land/r/" + grantSender + "/quest,120.00,150,0.00,150\n",
	} {
		if !strings.Contains(csvOut, want) {
			t.Errorf("csv lacks %q in %q", want, csvOut)
		}
	}

	// Without a list, behaviour is unchanged: topup, everyone.
	rec = httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?format=sh&from="+grantFrom, nil))
	if sh := rec.Body.String(); rec.Code != 200 || !strings.Contains(sh, grantC+" 50\n") || !strings.Contains(sh, `MODE="topup"`) || !strings.Contains(sh, `LIST_SHA256="none"`) {
		t.Errorf("no list: %d %q", rec.Code, sh)
	}
}

// A list that cannot be used never falls back to paying everyone.
func TestGrantsListRefusals(t *testing.T) {
	a, list := grantsListSetup(t)
	for _, tc := range []struct {
		name   string
		fields map[string]string
		code   int
	}{
		{"bad mode", map[string]string{"from": grantFrom, "list": list, "mode": "all", "format": "sh"}, 409},
		{"bad mode csv", map[string]string{"list": list, "mode": "all", "format": "csv"}, 409},
		{"one byte over", map[string]string{"from": grantFrom, "list": strings.Repeat("x", grants.MaxListBytes+1), "format": "sh"}, 409},
		{"over the body cap", map[string]string{"from": grantFrom, "list": strings.Repeat("x", grantsMaxBody+1), "format": "sh"}, 413},
		{"too many rows", map[string]string{"from": grantFrom, "list": strings.Repeat("gno.land/r/a/b\n", grants.MaxListRows+1), "format": "sh"}, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := grantsPost(t, a, tc.fields, ""); rec.Code != tc.code {
				t.Errorf("status %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
	// A list in the URL is ignored and said so; it never reaches the page.
	rec := httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?list=gno.land/r/dice/game", nil))
	if page := rec.Body.String(); !strings.Contains(page, "only read from the form") || strings.Contains(page, "Eligibility list: mode") {
		t.Errorf("GET list was used: %q", page)
	}
}
