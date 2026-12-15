package grants

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

func TestSplitVersion(t *testing.T) {
	for _, tc := range []struct {
		path string
		base string
		v    int
	}{
		{"gno.land/r/a/x", "gno.land/r/a/x", -1},
		{"gno.land/r/a/x/v0", "gno.land/r/a/x", 0},
		{"gno.land/r/a/x/v2", "gno.land/r/a/x", 2},
		{"gno.land/r/a/x/v12", "gno.land/r/a/x", 12},
		{"gno.land/r/a/xv3", "gno.land/r/a/x", 3},
		{"gno.land/r/a/x_v4", "gno.land/r/a/x", 4},
		{"gno.land/r/a/x-v5", "gno.land/r/a/x", 5},
		{"gno.land/r/a/dev", "gno.land/r/a/dev", -1},
		{"gno.land/r/a/v", "gno.land/r/a/v", -1},
		{"gno.land/r/a/x/v2/sub", "gno.land/r/a/x/v2/sub", -1},
	} {
		base, v := SplitVersion(tc.path)
		if base != tc.base || v != tc.v {
			t.Errorf("SplitVersion(%q) = %q, %d; want %q, %d", tc.path, base, v, tc.base, tc.v)
		}
	}
}

func TestLatest(t *testing.T) {
	a, b := "g1a", "g1b"
	in := []Pkg{
		{Path: "gno.land/r/a/x", Creator: a, Height: 1},
		{Path: "gno.land/r/a/x/v2", Creator: a, Height: 5},
		{Path: "gno.land/r/a/x/v1", Creator: a, Height: 9},
		{Path: "gno.land/r/a/yv3", Creator: a, Height: 2},
		{Path: "gno.land/r/a/y", Creator: a, Height: 8},
		{Path: "gno.land/p/a/x", Creator: a, Height: 1},
		{Path: "gno.land/r/b/x/v2", Creator: b, Height: 1},
		{Path: "gno.land/r/b/x/v2", Creator: b, Height: 3}, // same version, later height wins
	}
	got := Latest(in)
	want := []Pkg{in[1], in[3], in[5], in[7]}
	if len(got) != len(want) {
		t.Fatalf("Latest = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Latest[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestGrantRule(t *testing.T) {
	g := int64(Ugnot)
	for _, tc := range []struct {
		name       string
		cost, recv int64
		due, delta int64
	}{
		{"nothing spent still gets the minimum", 0, 0, 50, 50},
		{"under 50", 12 * g, 0, 50, 50},
		{"exactly 50", 50 * g, 0, 50, 50},
		{"just above 50", 50*g + 1, 0, 100, 100},
		{"max hackathon build", 283 * g, 0, 300, 300},
		{"paid in full", 34 * g, 50 * g, 50, 0},
		{"overpaid", 34 * g, 120 * g, 50, 0},
		{"short by 1 ugnot pays a whole step", 120 * g, 150*g - 1, 150, 50},
		{"short by 60 pays 100", 160 * g, 140 * g, 200, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			due := Due(tc.cost)
			if due != tc.due {
				t.Fatalf("Due(%d) = %d, want %d", tc.cost, due, tc.due)
			}
			if d := Delta(due, tc.recv); d != tc.delta {
				t.Fatalf("Delta(%d, %d) = %d, want %d", due, tc.recv, d, tc.delta)
			}
		})
	}
}

func TestGasFee(t *testing.T) {
	for _, tc := range []struct {
		n        int
		gas, fee int64
	}{
		{1, 1424850, 2138},
		{100, 36604500, 54907},
		{170, 61479000, 92219},
	} {
		if g := Gas(tc.n); g != tc.gas {
			t.Errorf("Gas(%d) = %d, want %d", tc.n, g, tc.gas)
		}
		if f := Fee(Gas(tc.n)); f != tc.fee {
			t.Errorf("Fee(Gas(%d)) = %d, want %d", tc.n, f, tc.fee)
		}
	}
}

func TestScriptGolden(t *testing.T) {
	p := Plan{
		From:   "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0",
		Funder: "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3",
		Payments: []Payment{
			{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50},
			{"g17dvvky49vjqj6a4cjhwcvzctteqjm9stee000h", 100},
		},
		Sequence: 7,
		Mode:     ModeNew,
		ListHash: "5f0c6b3a1e7d2c9b8a4f6e0d1c2b3a4958677685a4b3c2d1e0f9e8d7c6b5a493",
	}
	got, err := Script(p)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "script.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("script differs from %s; rerun with -update and review the diff", golden)
	}
	if f := p.FundGnot(); f != 152 {
		t.Errorf("FundGnot = %d, want 152", f)
	}
}

func TestScriptRefuses(t *testing.T) {
	ok := []Payment{{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50}}
	for _, tc := range []struct {
		name string
		p    Plan
	}{
		{"bad from", Plan{From: "g1x; rm -rf /", Payments: ok}},
		{"bad funder", Plan{From: ok[0].Addr, Funder: "$(id)", Payments: ok}},
		{"empty", Plan{From: ok[0].Addr}},
		{"bad payee", Plan{From: ok[0].Addr, Payments: []Payment{{"g1'", 50}}, Mode: ModeNew}},
		{"zero", Plan{From: ok[0].Addr, Payments: []Payment{{ok[0].Addr, 0}}, Mode: ModeNew}},
		{"negative sequence", Plan{From: ok[0].Addr, Payments: ok, Sequence: -1, Mode: ModeNew}},
		{"no mode", Plan{From: ok[0].Addr, Payments: ok}},
		{"bad mode", Plan{From: ok[0].Addr, Payments: ok, Mode: "all"}},
		{"bad list hash", Plan{From: ok[0].Addr, Payments: ok, Mode: ModeNew, ListHash: "x; rm -rf /"}},
	} {
		if _, err := Script(tc.p); err == nil {
			t.Errorf("%s: Script accepted %+v", tc.name, tc.p)
		}
	}
}

// A broadcast can time out while its tx commits. The script must write
// pending-$b with the signing sequence before broadcasting. A rerun re-signs
// it with that sequence when the chain is still there, and otherwise stops:
// a moved sequence does not prove $b landed, another tx can have taken it.
func TestScriptPendingTemplate(t *testing.T) {
	for _, want := range []string{
		`echo "$seq" > "$STATE/pending-$b"
  out="$(gnokey broadcast -remote "$REMOTE" "$f.json")"`,
		`if [ -e "$STATE/pending-$b" ]; then`,
		`if [ "$seq" -ne "$psent" ]; then`,
		`may or may not have landed`,
		`case "$seq" in ''|*[!0-9]*)`,
	} {
		if !strings.Contains(scriptTemplate, want) {
			t.Errorf("script template lacks %q", want)
		}
	}
	// The pending check comes before signing, the pending write before the
	// real broadcast.
	tpl := scriptTemplate
	if strings.Index(tpl, `if [ -e "$STATE/pending-$b" ]`) > strings.Index(tpl, "gnokey sign") {
		t.Error("pending check after gnokey sign")
	}
	if strings.Index(tpl, `> "$STATE/pending-$b"`) > strings.Index(tpl, `out="$(gnokey broadcast -remote`) {
		t.Error("pending written after the broadcast")
	}
	// done-$b is written only after this run's own broadcast answered:
	// never inferred from a moved sequence.
	if n := strings.Count(tpl, `> "$STATE/done-$b"`); n != 1 {
		t.Errorf("done-$b written in %d places, want only after a successful broadcast", n)
	}
}

// fakeGnokey stands in for gnokey: the account sequence lives in a file, and
// a broadcast either lands and answers (ok), lands and times out (late), or
// times out without landing (lost).
const fakeGnokey = `#!/usr/bin/env bash
d="$FAKE_DIR"
case "$1" in
list) echo "0. grants (local) - addr: $FAKE_FROM pub: gpub1x, path: <nil>";;
query)
  case "$2" in
  bank/*) echo 'data: "999999999999ugnot"';;
  auth/*) printf '{"account_number": "7", "sequence": "%s"}\n' "$(cat "$d/seq")";;
  esac;;
sign)
  while [ $# -gt 0 ]; do if [ "$1" = -account-sequence ]; then echo "$2" >> "$d/signed"; fi; shift; done;;
broadcast)
  if [ "$2" = -dry-run ]; then exit 0; fi
  echo x >> "$d/broadcasts"
  mode="$(cat "$d/mode")"
  if [ "$mode" != lost ]; then echo $(( $(cat "$d/seq") + 1 )) > "$d/seq"; fi
  if [ "$mode" = ok ]; then echo "TX HASH:    H$(cat "$d/seq")"; exit 0; fi
  echo "timed out" >&2; exit 1;;
esac
`

// The script run for real against a fake gnokey: the double payment the
// pending marker exists to prevent, and the re-sign it must still allow.
func TestScriptPendingRerun(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	from := "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"
	sh, err := Script(Plan{From: from, Payments: []Payment{{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50}}, Sequence: 5, Mode: ModeTopup})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		first      string // broadcast mode of the first run
		bumpAfter  bool   // another tx takes the pending sequence between the runs
		rerunOK    bool
		broadcasts int    // real broadcasts after both runs
		signed     string // sequences signed with, in order
	}{
		// The chain cannot say whose tx took sequence 5: stop, pay nothing.
		{"timed out but landed: rerun stops, no second payment", "late", false, false, 1, "5\n"},
		{"lost, another tx took the sequence: rerun stops, pays nothing", "lost", true, false, 1, "5\n"},
		{"timed out and lost: rerun re-signs with the same sequence", "lost", false, true, 2, "5\n5\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			must(t, os.MkdirAll(bin, 0o755))
			must(t, os.WriteFile(filepath.Join(bin, "gnokey"), []byte(fakeGnokey), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "script.sh"), []byte(sh), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("5\n"), 0o644))
			run := func(mode string) (string, error) {
				must(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o644))
				cmd := exec.Command(bash, filepath.Join(dir, "script.sh"))
				cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir, "KEY=grants", "FAKE_DIR=" + dir, "FAKE_FROM=" + from}
				cmd.Stdin = strings.NewReader("yes\n")
				out, err := cmd.CombinedOutput()
				t.Logf("%s run:\n%s", mode, out)
				return string(out), err
			}
			if _, err := run(tc.first); err == nil {
				t.Fatal("first run: a timed-out broadcast did not stop the script")
			}
			state := filepath.Join(dir, ".gnome-tavern-grants", from)
			pend, _ := filepath.Glob(filepath.Join(state, "*", "pending-batch-00"))
			if len(pend) != 1 {
				t.Fatalf("no pending marker after a timed-out broadcast: %v", pend)
			}
			if b, _ := os.ReadFile(pend[0]); strings.TrimSpace(string(b)) != "5" {
				t.Errorf("pending marker = %q, want the signing sequence 5", b)
			}
			if tc.bumpAfter {
				must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("6\n"), 0o644))
			}
			out, err := run("ok")
			if (err == nil) != tc.rerunOK {
				t.Fatalf("rerun err = %v, want ok = %v", err, tc.rerunOK)
			}
			if !tc.rerunOK && !strings.Contains(out, "may or may not have landed") {
				t.Error("rerun stopped without saying the batch may or may not have landed")
			}
			b, _ := os.ReadFile(filepath.Join(dir, "broadcasts"))
			if n := strings.Count(string(b), "x"); n != tc.broadcasts {
				t.Errorf("broadcasts = %d, want %d", n, tc.broadcasts)
			}
			if s, _ := os.ReadFile(filepath.Join(dir, "signed")); string(s) != tc.signed {
				t.Errorf("signed with sequences %q, want %q", s, tc.signed)
			}
			p, _ := filepath.Glob(filepath.Join(state, "*", "pending-*"))
			d, _ := filepath.Glob(filepath.Join(state, "*", "done-batch-00"))
			if tc.rerunOK && (len(p) != 0 || len(d) != 1) {
				t.Errorf("after a good rerun: pending %v, done %v; want none pending, batch-00 done", p, d)
			}
			if !tc.rerunOK && (len(p) != 1 || len(d) != 0) {
				t.Errorf("after a stopped rerun: pending %v, done %v; want the marker kept, nothing done", p, d)
			}
		})
	}
}

// The page pins From's sequence into the script. A fresh state dir must find
// the chain exactly there: batch-01 of an earlier list landing after the page
// counted, or this list run from another machine, moves it, and paying on
// would pay twice. With markers, the sequence may only have moved by what
// this dir signed.
func TestScriptStaleSequence(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	from := "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"
	sh, err := Script(Plan{From: from, Payments: []Payment{{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50}}, Sequence: 5, Mode: ModeTopup})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		chainSeq   string // account sequence before the first run
		first      string // broadcast mode of the first run
		bumpAfter  bool   // something else signs between the runs
		firstOK    bool   // first run succeeds
		rerun      bool
		rerunOK    bool
		broadcasts int
	}{
		{"fresh dir, chain moved past the pinned sequence: stale", "6", "ok", false, false, false, false, 0},
		{"fresh dir, chain behind the pinned sequence: stale", "4", "ok", false, false, false, false, 0},
		{"fresh dir, chain at the pinned sequence: pays", "5", "ok", false, true, false, false, 1},
		{"pending landed, then another tx: stale on resume", "5", "late", true, false, true, false, 1},
		{"pending landed, nothing else: resume stops, may or may not have landed", "5", "late", false, false, true, false, 1},
		{"all done, rerun: nothing signed again", "5", "ok", false, true, true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			must(t, os.MkdirAll(bin, 0o755))
			must(t, os.WriteFile(filepath.Join(bin, "gnokey"), []byte(fakeGnokey), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "script.sh"), []byte(sh), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte(tc.chainSeq+"\n"), 0o644))
			run := func(mode string) (string, error) {
				must(t, os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o644))
				cmd := exec.Command(bash, filepath.Join(dir, "script.sh"))
				cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir, "KEY=grants", "FAKE_DIR=" + dir, "FAKE_FROM=" + from}
				cmd.Stdin = strings.NewReader("yes\n")
				out, err := cmd.CombinedOutput()
				t.Logf("%s run:\n%s", mode, out)
				return string(out), err
			}
			out, err := run(tc.first)
			if (err == nil) != tc.firstOK {
				t.Fatalf("first run err = %v, want ok = %v", err, tc.firstOK)
			}
			stale := !tc.firstOK && tc.first == "ok"
			if stale != strings.Contains(out, "This script is stale, reload the page") {
				t.Errorf("first run stale message = %v, want %v", !stale, stale)
			}
			if tc.rerun {
				if tc.bumpAfter {
					b, _ := os.ReadFile(filepath.Join(dir, "seq"))
					n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
					must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte(strconv.Itoa(n+1)+"\n"), 0o644))
				}
				out, err := run("ok")
				if (err == nil) != tc.rerunOK {
					t.Fatalf("rerun err = %v, want ok = %v", err, tc.rerunOK)
				}
				if !tc.rerunOK && !strings.Contains(out, "This script is stale, reload the page") && !strings.Contains(out, "may or may not have landed") {
					t.Error("rerun refused without the stale message")
				}
			}
			b, _ := os.ReadFile(filepath.Join(dir, "broadcasts"))
			if n := strings.Count(string(b), "x"); n != tc.broadcasts {
				t.Errorf("broadcasts = %d, want %d", n, tc.broadcasts)
			}
			if s, _ := os.ReadFile(filepath.Join(dir, "signed")); strings.Count(string(s), "\n") != tc.broadcasts {
				t.Errorf("signed %q, want %d signatures", s, tc.broadcasts)
			}
		})
	}
}

// A pending marker left next to a done marker for the same batch counts once,
// as done: counted as pending too it widened the window by one, and a
// sequence another list moved would be let through. Two runs at once refuse
// on the lock, with flock and with the lock-dir fallback.
func TestScriptStalePendingAndLock(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	from := "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0"
	sh, err := Script(Plan{From: from, Payments: []Payment{{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50}}, Sequence: 5, Mode: ModeTopup})
	if err != nil {
		t.Fatal(err)
	}
	// toolbin holds what the script needs, without flock: the fallback path.
	toolbin := t.TempDir()
	for _, tool := range []string{"bash", "env", "ls", "grep", "awk", "head", "cat", "mkdir", "rm", "rmdir", "split", "basename", "tr"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s", tool)
		}
		must(t, os.Symlink(p, filepath.Join(toolbin, tool)))
	}
	_, hasFlock := exec.LookPath("flock")
	for _, tc := range []struct {
		name      string
		noFlock   bool
		setup     func(t *testing.T, dir, keyDir string) // between the first and second run
		secondOK  bool
		wantOut   string
		wantBcast int
	}{
		{"stale pending next to done, sequence one past the window: refuses", false, func(t *testing.T, dir, keyDir string) {
			d, _ := filepath.Glob(filepath.Join(keyDir, "*", "done-batch-00"))
			if len(d) != 1 {
				t.Fatalf("done marker after the first run: %v", d)
			}
			must(t, os.WriteFile(filepath.Join(filepath.Dir(d[0]), "pending-batch-00"), []byte("5\n"), 0o644))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("7\n"), 0o644)) // another list signed 6
		}, false, "This script is stale, reload the page", 1},
		{"stale pending next to done, sequence in the window: removed, nothing resent", false, func(t *testing.T, dir, keyDir string) {
			d, _ := filepath.Glob(filepath.Join(keyDir, "*", "done-batch-00"))
			must(t, os.WriteFile(filepath.Join(filepath.Dir(d[0]), "pending-batch-00"), []byte("5\n"), 0o644))
		}, true, "Removing stale", 1},
		{"flock held by another run: refuses", false, func(t *testing.T, dir, keyDir string) {
			if hasFlock != nil {
				t.Skip("no flock")
			}
			f, err := os.OpenFile(filepath.Join(keyDir, ".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
			must(t, err)
			t.Cleanup(func() { f.Close() })
			must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("5\n"), 0o644))
			p, _ := filepath.Glob(filepath.Join(keyDir, "*", "done-*"))
			for _, m := range p {
				must(t, os.Remove(m))
			}
		}, false, "holds", 1},
		{"no flock, lock dir left by another run: refuses, says how to clear it", true, func(t *testing.T, dir, keyDir string) {
			must(t, os.Mkdir(filepath.Join(keyDir, ".lock.d"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("5\n"), 0o644))
			p, _ := filepath.Glob(filepath.Join(keyDir, "*", "done-*"))
			for _, m := range p {
				must(t, os.Remove(m))
			}
		}, false, "rmdir", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			must(t, os.MkdirAll(bin, 0o755))
			must(t, os.WriteFile(filepath.Join(bin, "gnokey"), []byte(fakeGnokey), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "script.sh"), []byte(sh), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "seq"), []byte("5\n"), 0o644))
			path := bin + ":" + os.Getenv("PATH")
			if tc.noFlock {
				path = bin + ":" + toolbin
			}
			run := func() (string, error) {
				must(t, os.WriteFile(filepath.Join(dir, "mode"), []byte("ok"), 0o644))
				cmd := exec.Command(bash, filepath.Join(dir, "script.sh"))
				cmd.Env = []string{"PATH=" + path, "HOME=" + dir, "KEY=grants", "FAKE_DIR=" + dir, "FAKE_FROM=" + from}
				cmd.Stdin = strings.NewReader("yes\n")
				out, err := cmd.CombinedOutput()
				t.Logf("run:\n%s", out)
				return string(out), err
			}
			if _, err := run(); err != nil {
				t.Fatalf("first run: %v", err)
			}
			keyDir := filepath.Join(dir, ".gnome-tavern-grants", from)
			if _, err := os.Stat(filepath.Join(keyDir, ".lock.d")); tc.noFlock && err == nil {
				t.Fatal("lock dir left behind by a finished run")
			}
			tc.setup(t, dir, keyDir)
			out, err := run()
			if (err == nil) != tc.secondOK {
				t.Fatalf("second run err = %v, want ok = %v", err, tc.secondOK)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("second run output lacks %q", tc.wantOut)
			}
			b, _ := os.ReadFile(filepath.Join(dir, "broadcasts"))
			if n := strings.Count(string(b), "x"); n != tc.wantBcast {
				t.Errorf("broadcasts = %d, want %d", n, tc.wantBcast)
			}
			if tc.wantOut == "rmdir" {
				if _, err := os.Stat(filepath.Join(keyDir, ".lock.d")); err != nil {
					t.Error("a refused run removed the other run's lock dir")
				}
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
