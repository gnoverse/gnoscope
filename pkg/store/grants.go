package store

import "strings"

// GrantPackage is one published package with the gas its MsgAddPackage
// transaction used, for the hidden /grants page.
type GrantPackage struct {
	Path    string
	Creator string
	Height  int64
	IsRealm bool
	TxHash  string
	// GasUsed is the whole transaction's: block_results report gas per tx,
	// not per message, so a tx that added two packages is charged once, to
	// whichever of them the caller keeps (see the dedup in httpapi/grants.go).
	GasUsed int64
	Imports []string
}

// GrantPackages returns every package published after genesis on a network,
// with its transaction's gas and its imports. Genesis packages (height 0) are
// left out: nobody paid to publish them.
func (d *DB) GrantPackages(network string) ([]GrantPackage, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	rows, err := d.db.Query(`
		SELECT p.path, p.creator, p.block_height, p.is_realm, p.tx_hash, COALESCE(t.gas_used, 0)
		FROM packages p
		LEFT JOIN transactions t ON t.network = p.network AND t.tx_hash = p.tx_hash
		WHERE p.network = ? AND p.block_height > 0
		ORDER BY p.creator, p.path`, network)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GrantPackage{}
	idx := map[string]int{}
	for rows.Next() {
		var g GrantPackage
		if err := rows.Scan(&g.Path, &g.Creator, &g.Height, &g.IsRealm, &g.TxHash, &g.GasUsed); err != nil {
			return nil, err
		}
		idx[g.Path] = len(out)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	deps, err := d.db.Query(`SELECT package_path, import_path FROM dependencies WHERE network = ?`, network)
	if err != nil {
		return nil, err
	}
	defer deps.Close()
	for deps.Next() {
		var from, to string
		if err := deps.Scan(&from, &to); err != nil {
			return nil, err
		}
		if i, ok := idx[from]; ok {
			out[i].Imports = append(out[i].Imports, to)
		}
	}
	return out, deps.Err()
}

// TxsFrom counts the distinct transactions with a bank send from addr on a
// network, failed ones included: a tx that fails in DeliverTx still consumes
// a sequence. /grants compares it with addr's account sequence.
func (d *DB) TxsFrom(network, addr string) (int64, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var n int64
	err := d.db.QueryRow(`SELECT COUNT(DISTINCT tx_hash) FROM bank_sends WHERE network = ? AND from_address = ?`, network, addr).Scan(&n)
	return n, err
}

// GrantDay is one UTC day of grant sends: Day is "2006-01-02", Ugnot the sum.
type GrantDay struct {
	Day   string
	Ugnot int64
}

// GrantsReceivedDaily sums the same sends as GrantsReceived per UTC day, from
// since (a "2006-01-02" day, inclusive) on, oldest first. One query over
// idx_sends_block_time; display only, it never feeds an amount.
func (d *DB) GrantsReceivedDaily(network string, senders []string, memo, since string) ([]GrantDay, error) {
	if len(senders) == 0 && memo == "" {
		return nil, nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	args := []any{network, since}
	var match []string
	if len(senders) > 0 {
		for _, s := range senders {
			args = append(args, s)
		}
		match = append(match, `b.from_address IN (?`+strings.Repeat(",?", len(senders)-1)+`)`)
	}
	if memo != "" {
		args = append(args, memo)
		match = append(match, `EXISTS (SELECT 1 FROM tx_memos m WHERE m.network = b.network AND m.tx_hash = b.tx_hash AND m.memo = ?)`)
	}
	rows, err := d.db.Query(`
		SELECT substr(b.block_time, 1, 10) AS day, SUM(COALESCE(b.ugnot_amount, 0))
		FROM bank_sends b
		WHERE b.network = ? AND b.block_time >= ? AND b.success AND (`+strings.Join(match, " OR ")+`)
		GROUP BY day ORDER BY day`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantDay
	for rows.Next() {
		var g GrantDay
		if err := rows.Scan(&g.Day, &g.Ugnot); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GrantsReceived sums successful bank sends on a network, per recipient, in
// ugnot: every send from any of senders, plus every send in a transaction
// whose memo is memo (empty: no memo match), whoever signed it. The memo leg
// keeps a batch sent from a key nobody listed from being paid again. A send
// matching both legs is one row under one OR, so it is counted once.
//
// tx_memos is written by the same transaction walk, before that
// transaction's bank_sends rows (syncer.upsertTx), so an indexed send has its
// memo indexed too.
func (d *DB) GrantsReceived(network string, senders []string, memo string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(senders) == 0 && memo == "" {
		return out, nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	args := []any{network}
	var match []string
	if len(senders) > 0 {
		for _, s := range senders {
			args = append(args, s)
		}
		match = append(match, `b.from_address IN (?`+strings.Repeat(",?", len(senders)-1)+`)`)
	}
	if memo != "" {
		args = append(args, memo)
		match = append(match, `EXISTS (SELECT 1 FROM tx_memos m WHERE m.network = b.network AND m.tx_hash = b.tx_hash AND m.memo = ?)`)
	}
	rows, err := d.db.Query(`
		SELECT b.to_address, SUM(COALESCE(b.ugnot_amount, 0))
		FROM bank_sends b
		WHERE b.network = ? AND b.success AND (`+strings.Join(match, " OR ")+`)
		GROUP BY b.to_address`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var to string
		var sum int64
		if err := rows.Scan(&to, &sum); err != nil {
			return nil, err
		}
		out[to] = sum
	}
	return out, rows.Err()
}

// GrantTx is one transaction of grant sends: TxHash as indexed (base64),
// Payments its bank sends, Ugnot their sum, Success false when it failed.
type GrantTx struct {
	TxHash   string
	Height   int64
	Time     string
	From     string
	Payments int
	Ugnot    int64
	Success  bool
}

// GrantTxs lists the transactions holding the sends GrantsReceived counts
// (from any of senders, or in a transaction whose memo is memo), newest
// first, failed ones included so a batch that did not land is visible.
func (d *DB) GrantTxs(network string, senders []string, memo string) ([]GrantTx, error) {
	if len(senders) == 0 && memo == "" {
		return nil, nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	args := []any{network}
	var match []string
	if len(senders) > 0 {
		for _, s := range senders {
			args = append(args, s)
		}
		match = append(match, `b.from_address IN (?`+strings.Repeat(",?", len(senders)-1)+`)`)
	}
	if memo != "" {
		args = append(args, memo)
		match = append(match, `EXISTS (SELECT 1 FROM tx_memos m WHERE m.network = b.network AND m.tx_hash = b.tx_hash AND m.memo = ?)`)
	}
	rows, err := d.db.Query(`
		SELECT b.tx_hash, MAX(b.block_height), COALESCE(MAX(b.block_time), ''), MIN(b.from_address),
			COUNT(*), SUM(COALESCE(b.ugnot_amount, 0)), MIN(b.success)
		FROM bank_sends b
		WHERE b.network = ? AND (`+strings.Join(match, " OR ")+`)
		GROUP BY b.tx_hash
		ORDER BY MAX(b.block_height) DESC, b.tx_hash`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantTx
	for rows.Next() {
		var g GrantTx
		if err := rows.Scan(&g.TxHash, &g.Height, &g.Time, &g.From, &g.Payments, &g.Ugnot, &g.Success); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
