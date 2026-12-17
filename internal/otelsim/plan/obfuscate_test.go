package plan

import "testing"

func TestObfuscate(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// The statements of the default topology.
		{"SELECT id, name, price_cents, currency, stock FROM products WHERE category_id = $1 ORDER BY rank LIMIT $2",
			"SELECT id, name, price_cents, currency, stock FROM products WHERE category_id = ? ORDER BY rank LIMIT ?"},
		{"SELECT sku, available, reserved FROM stock_levels WHERE sku = ANY($1) FOR UPDATE",
			"SELECT sku, available, reserved FROM stock_levels WHERE sku = ANY ( ? ) FOR UPDATE"},
		{"UPDATE stock_levels SET reserved = reserved + $1 WHERE sku = $2",
			"UPDATE stock_levels SET reserved = reserved + ? WHERE sku = ?"},
		{"INSERT INTO reservations (order_id, sku, quantity, expires_at) VALUES ($1, $2, $3, $4)",
			"INSERT INTO reservations ( order_id, sku, quantity, expires_at ) VALUES ( ? )"},
		{"INSERT INTO payments (id, order_id, amount_cents, currency, status) VALUES (?, ?, ?, ?, 'pending')",
			"INSERT INTO payments ( id, order_id, amount_cents, currency, status ) VALUES ( ? )"},
		// Bind variables and named parameters are not literals.
		{"INSERT INTO risk_decision (order_id, score, decided_at) VALUES (:1, :2, SYSTIMESTAMP)",
			"INSERT INTO risk_decision ( order_id, score, decided_at ) VALUES ( :1, :2, SYSTIMESTAMP )"},
		{"SELECT Id, Line1 FROM dbo.Addresses WHERE UserId = @p0 AND IsDefault = 1",
			"SELECT Id, Line1 FROM dbo.Addresses WHERE UserId = @p0 AND IsDefault = ?"},
		// What the obfuscator's own tests expect.
		{"SELECT * FROM users WHERE id = 42", "SELECT * FROM users WHERE id = ?"},
		{"INSERT INTO user (id, username) VALUES ('Fred','Smith'), ('John','Smith'), ('Michael','Smith'), ('Robert','Smith');",
			"INSERT INTO user ( id, username ) VALUES ( ? )"},
		{"SELECT * FROM t WHERE a IN (1, 2, 3) AND b = 'it''s' AND c IS NULL", "SELECT * FROM t WHERE a IN ( ? ) AND b = ? AND c IS NULL"},
		{"SELECT a::text FROM `t` WHERE \"b\" = -1.5e3 -- why", "SELECT a :: text FROM t WHERE \"b\" = ?"},
		// A comma between two replaced values goes with them.
		{"UPDATE payments SET status = ?, provider_ref = ? WHERE id = ?", "UPDATE payments SET status = ? provider_ref = ? WHERE id = ?"},
		// A quote that is not closed: as it is.
		{"it's", "it's"},
	} {
		if got := obfuscate(c.in); got != c.want {
			t.Errorf("obfuscate(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}
