package pgbind

import "testing"

func TestRebindSkipsStringLiterals(t *testing.T) {
	got := Rebind("SELECT '?', 'it''s ?' FROM t WHERE a = ? AND b IN (?, ?)")
	if want := "SELECT '?', 'it''s ?' FROM t WHERE a = $1 AND b IN ($2, $3)"; got != want {
		t.Fatalf("Rebind = %q, want %q", got, want)
	}
}
