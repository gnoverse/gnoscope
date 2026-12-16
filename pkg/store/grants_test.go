package store

import (
	"path/filepath"
	"testing"
)

func TestGrantQueries(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`INSERT INTO packages (network, path, name, creator, block_height, tx_hash, is_realm, num_files) VALUES
			('onyx', 'gno.land/r/a/x', 'x', 'g1a', 10, 'T1', 1, 1),
			('onyx', 'gno.land/p/a/lib', 'lib', 'g1a', 9, 'T0', 0, 1),
			('onyx', 'gno.land/r/sys/genesis', 'genesis', 'g1a', 0, 'G', 1, 1),
			('gnoland1', 'gno.land/r/a/x', 'x', 'g1a', 10, 'T1', 1, 1)`,
		`INSERT INTO transactions (network, tx_hash, block_height, gas_used, success) VALUES
			('onyx', 'T1', 10, 2000000, 1), ('gnoland1', 'T1', 10, 99, 1)`,
		`INSERT INTO dependencies (network, package_path, import_path) VALUES
			('onyx', 'gno.land/r/a/x', 'gno.land/p/a/lib'), ('gnoland1', 'gno.land/r/a/x', 'gno.land/p/other')`,
		`INSERT INTO bank_sends (network, tx_hash, block_height, from_address, to_address, amount, ugnot_amount, success) VALUES
			('gnoland1', 'S1', 1, 'g1grant', 'g1a', '50000000ugnot', 50000000, 1),
			('gnoland1', 'S2', 2, 'g1grant', 'g1a', '50000000ugnot', 50000000, 0),
			('gnoland1', 'S3', 3, 'g1other', 'g1a', '7ugnot', 7, 1),
			('onyx', 'S4', 4, 'g1grant', 'g1a', '9ugnot', 9, 1)`,
	} {
		if _, err := db.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	pkgs, err := db.GrantPackages("onyx")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 2 {
		t.Fatalf("got %d packages, want 2 (genesis and other networks left out): %+v", len(pkgs), pkgs)
	}
	x := pkgs[1]
	if x.Path != "gno.land/r/a/x" || x.GasUsed != 2000000 || len(x.Imports) != 1 || x.Imports[0] != "gno.land/p/a/lib" {
		t.Errorf("realm row = %+v", x)
	}
	if pkgs[0].GasUsed != 0 {
		t.Errorf("package without a stored tx should have gas 0, got %d", pkgs[0].GasUsed)
	}

	got, err := db.GrantsReceived("gnoland1", []string{"g1grant"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got["g1a"] != 50000000 {
		t.Errorf("received = %d, want 50000000 (failed sends, other senders and other networks left out)", got["g1a"])
	}
	if got, _ := db.GrantsReceived("gnoland1", nil, ""); len(got) != 0 {
		t.Errorf("no senders and no memo should receive nothing, got %v", got)
	}
}

func TestGrantTxs(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`INSERT INTO bank_sends (network, tx_hash, block_height, block_time, from_address, to_address, amount, ugnot_amount, success) VALUES
			('gnoland1', 'B1', 10, '2026-12-11T10:00:00Z', 'g1grant', 'g1a', '50000000ugnot', 50000000, 1),
			('gnoland1', 'B1', 10, '2026-12-11T10:00:00Z', 'g1grant', 'g1b', '100000000ugnot', 100000000, 1),
			('gnoland1', 'B2', 20, '2026-12-16T01:00:00Z', 'g1grant', 'g1c', '50000000ugnot', 50000000, 0),
			('gnoland1', 'M1', 30, '2026-12-16T02:00:00Z', 'g1stranger', 'g1d', '50000000ugnot', 50000000, 1),
			('gnoland1', 'X1', 40, '2026-12-16T03:00:00Z', 'g1other', 'g1e', '7ugnot', 7, 1),
			('onyx', 'O1', 50, '2026-12-16T04:00:00Z', 'g1grant', 'g1a', '9ugnot', 9, 1)`,
		`INSERT INTO tx_memos (network, tx_hash, memo, block_height) VALUES ('gnoland1', 'M1', 'grant memo', 30)`,
	} {
		if _, err := db.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct {
		name    string
		senders []string
		memo    string
		want    []GrantTx
	}{
		{"nothing to match", nil, "", nil},
		{"senders, newest first, failed kept", []string{"g1grant"}, "", []GrantTx{
			{TxHash: "B2", Height: 20, Time: "2026-12-16T01:00:00Z", From: "g1grant", Payments: 1, Ugnot: 50000000},
			{TxHash: "B1", Height: 10, Time: "2026-12-11T10:00:00Z", From: "g1grant", Payments: 2, Ugnot: 150000000, Success: true},
		}},
		{"memo from any signer", []string{"g1grant"}, "grant memo", []GrantTx{
			{TxHash: "M1", Height: 30, Time: "2026-12-16T02:00:00Z", From: "g1stranger", Payments: 1, Ugnot: 50000000, Success: true},
			{TxHash: "B2", Height: 20, Time: "2026-12-16T01:00:00Z", From: "g1grant", Payments: 1, Ugnot: 50000000},
			{TxHash: "B1", Height: 10, Time: "2026-12-11T10:00:00Z", From: "g1grant", Payments: 2, Ugnot: 150000000, Success: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.GrantTxs("gnoland1", tc.senders, tc.memo)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d txs, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("tx %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
