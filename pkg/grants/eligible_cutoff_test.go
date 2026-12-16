package grants

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Batch 2 (2026-12-16): "confirm the cutoff is Dec 16 01:00 UTC so it
// matches what we send". The sheet's Submitted (UTC) column backs a cutoff
// that is part of the pinned hash.
func TestSubmittedBefore(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "screening.csv"))
	if err != nil {
		t.Fatal(err)
	}
	utc := func(s string) time.Time { tm, _ := ParseUTC(s); return tm }
	for _, tc := range []struct {
		name     string
		in       string
		cutoff   string
		wantErr  bool
		kept     []string
		excluded []string
	}{
		{"after every build", string(raw), "2026-12-16 01:00", false,
			[]string{"Tavern Dice", "Namespaced Quest", "Prose Board", "Address Only", "Ghost Realm", "No Path"}, nil},
		{"strictly before", string(raw), "2026-12-14 12:00", false,
			[]string{"Tavern Dice", "Namespaced Quest"}, []string{"Prose Board", "Address Only", "Ghost Realm", "No Path"}},
		{"no submission time is left out", strings.Replace(string(raw), "2026-12-14 10:00,2026-12-14 10:00", ",2026-12-14 10:00", 1), "2026-12-16 01:00", false,
			[]string{"Namespaced Quest", "Prose Board", "Address Only", "Ghost Realm", "No Path"}, []string{"Tavern Dice"}},
		{"sheet without the column", strings.Replace(string(raw), "Submitted (UTC)", "Sent", 1), "2026-12-16 01:00", true, nil, nil},
		{"plain lines", tAddrA + "\n", "2026-12-16 01:00", true, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := ParseList([]byte(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			src := l.Hash
			err = l.SubmittedBefore(utc(tc.cutoff))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if err != nil {
				if l.Hash != src {
					t.Error("a refused cutoff changed the hash")
				}
				return
			}
			names := func(bs []Build) (out []string) {
				for _, b := range bs {
					out = append(out, b.Name)
				}
				return out
			}
			if got := names(l.Builds); !reflect.DeepEqual(got, tc.kept) {
				t.Errorf("kept %v, want %v", got, tc.kept)
			}
			if got := names(l.Excluded); !reflect.DeepEqual(got, tc.excluded) {
				t.Errorf("excluded %v, want %v", got, tc.excluded)
			}
			if l.SourceHash != src || l.Hash == src || l.Hash != CutoffHash(src, utc(tc.cutoff)) {
				t.Errorf("hash %s from %s: the cutoff is not pinned", l.Hash, src)
			}
			if l.SubmittedBefore(utc(tc.cutoff)) == nil {
				t.Error("a second cutoff was accepted")
			}
		})
	}
	if CutoffHash("x", utc("2026-12-16 01:00")) == CutoffHash("x", utc("2026-12-16 01:01")) {
		t.Error("two cutoffs, one hash")
	}
}

func TestParseUTC(t *testing.T) {
	want := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	for _, in := range []string{"2026-12-16 01:00", "2026-12-16T01:00", "2026-12-16 01:00:00", "2026-12-16T01:00:00Z", "2026-12-16T02:00:00+01:00", " 2026-12-16 01:00 UTC "} {
		if got, ok := ParseUTC(in); !ok || !got.Equal(want) {
			t.Errorf("ParseUTC(%q) = %v, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "Dec 16", "2026-13-01 00:00"} {
		if _, ok := ParseUTC(in); ok {
			t.Errorf("ParseUTC(%q) accepted", in)
		}
	}
}
