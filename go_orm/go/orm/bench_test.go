package orm

import (
	"context"
	"testing"
)

// Go side only; the comparison with Odoo's search_read needs a bigger dataset (pending).
func BenchmarkSearchReadMoveLines(b *testing.B) {
	env := itEnv(b)
	fields := []string{"account_id", "partner_id", "debit", "credit", "balance", "date", "move_id"}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := env.Model("account.move.line").SearchRead(context.Background(),
				Domain{C("parent_state", "=", "posted")}, fields, SearchOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
