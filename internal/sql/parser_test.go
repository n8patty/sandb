package sql

import "testing"

func TestParserComplexSQL(t *testing.T) {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY AUTO_INCREMENT, email VARCHAR(255) NOT NULL UNIQUE, age INT DEFAULT 18, balance DOUBLE PRECISION, active BOOLEAN DEFAULT TRUE)`,
		`CREATE UNIQUE INDEX idx_users_email ON users (email ASC, age DESC)`,
		`INSERT INTO users (email, age, balance) VALUES ('a@b.com', 30, 100.50), ('c@d.com', $1, $2) RETURNING id, email`,
		`UPDATE users SET balance = balance + 10.5, active = FALSE WHERE id IN (1, 2, 3) AND age BETWEEN 18 AND 65`,
		`DELETE FROM users WHERE email LIKE '%@spam.com' AND active IS NOT NULL`,
		`WITH top_orders AS (SELECT user_id, SUM(amount) AS total FROM orders WHERE status = 'paid' GROUP BY user_id HAVING SUM(amount) > 100)
		 SELECT u.id, u.email, COALESCE(t.total, 0) AS spend, CASE WHEN t.total > 500 THEN 'vip' ELSE 'std' END AS tier
		 FROM users u LEFT JOIN top_orders t ON u.id = t.user_id
		 WHERE u.active = TRUE AND EXISTS (SELECT 1 FROM orders o WHERE o.user_id = u.id)
		 ORDER BY spend DESC NULLS LAST, u.id ASC
		 LIMIT 25 OFFSET 10`,
		`SELECT id FROM a UNION ALL SELECT id FROM b ORDER BY id DESC LIMIT 5`,
		`EXPLAIN ANALYZE SELECT COUNT(DISTINCT user_id), AVG(CAST(amount AS FLOAT)) FROM orders`,
		`ALTER TABLE users ADD COLUMN role TEXT DEFAULT 'member'`,
		`BEGIN TRANSACTION`,
		`COMMIT`,
		`ROLLBACK`,
		`VACUUM`,
		`CHECKPOINT`,
		`ANALYZE users`,
	}

	for _, q := range queries {
		stmt, err := Parse(q)
		if err != nil {
			t.Fatalf("failed to parse %q: %v", q, err)
		}
		if stmt == nil {
			t.Fatalf("nil AST for %q", q)
		}
	}
}
