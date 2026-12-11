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

// GrantsReceived sums successful bank sends on a network from any of senders,
// per recipient, in ugnot.
func (d *DB) GrantsReceived(network string, senders []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(senders) == 0 {
		return out, nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	args := []any{network}
	for _, s := range senders {
		args = append(args, s)
	}
	rows, err := d.db.Query(`
		SELECT to_address, SUM(COALESCE(ugnot_amount, 0))
		FROM bank_sends
		WHERE network = ? AND success AND from_address IN (?`+strings.Repeat(",?", len(senders)-1)+`)
		GROUP BY to_address`, args...)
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
