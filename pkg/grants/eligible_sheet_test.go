package grants

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The screening sheet must never be read as plain lines: every row would be
// paid, whatever its Status (review of gnoscope#537).
func TestParseListSheetNeverPlain(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "screening.csv"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := ParseList(raw)
	if err != nil || !ref.CSV {
		t.Fatalf("reference parse: csv=%v err=%v", ref != nil && ref.CSV, err)
	}
	var notes strings.Builder
	for i := 0; i < 12; i++ {
		notes.WriteString("note line\n")
	}
	cases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"notes above the header", notes.String() + string(raw), false},
		{"pasted tab separated", strings.ReplaceAll(string(raw), ",", "\t"), false},
		{"plain line naming a status", "gno.land/r/bad/thing Did not pass\n", true},
		{"plain lines with a tab", "gno.land/r/a/b\tsomething\n", true},
		{"plain lines", "gno.land/r/a/b\ng1xyz\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, err := ParseList([]byte(c.in))
			if c.wantErr {
				if err == nil {
					t.Fatalf("parsed as plain lines (%d builds), want a refusal", len(l.Builds))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(c.in, "Status") {
				if !l.CSV {
					t.Fatal("sheet read as plain lines")
				}
				for _, b := range l.Builds {
					for _, p := range b.Paths {
						if strings.Contains(p, "/bad/") || strings.Contains(p, "/wip/") {
							t.Fatalf("a build that did not pass is eligible: %s", p)
						}
					}
				}
			}
		})
	}
}
