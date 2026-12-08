// vatbook writes the sales VAT book TXT files (Ventas.txt, IVA_Ventas.txt)
// computed in Go, and prints how long it took.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"godoot/benchar/vatbook"
	"godoot/orm"
)

func main() {
	dsn := flag.String("dsn", os.Getenv("GO_ORM_DSN"), "postgres DSN")
	from := flag.String("from", "", "date from (YYYY-MM-DD)")
	to := flag.String("to", "", "date to (YYYY-MM-DD)")
	company := flag.Int64("company", 1, "company id")
	out := flag.String("out", ".", "output directory")
	skip := flag.Bool("skip-unsupported", false, "leave out unsupported invoices, listed in unsupported.txt")
	flag.Parse()

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	start := time.Now()
	schema, err := orm.LoadSchemaDB(ctx, pool)
	if err != nil {
		log.Fatal(err)
	}
	env := orm.NewEnv(pool, schema).WithContext(orm.Context{UID: orm.SuperuserID, CompanyID: *company, CompanyIDs: []int64{*company}})
	res, err := vatbook.SaleTXT(ctx, env, vatbook.Options{
		CompanyIDs: []int64{*company}, DateFrom: *from, DateTo: *to, SkipUnsupported: *skip,
	})
	if err != nil {
		log.Fatal(err)
	}
	elapsed := time.Since(start)
	ids := make([]int64, 0, len(res.Unsupported))
	for id := range res.Unsupported {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var unsupported strings.Builder
	reasons := map[string]int{}
	for _, id := range ids {
		fmt.Fprintf(&unsupported, "%d\t%s\n", id, res.Unsupported[id])
		reasons[res.Unsupported[id]]++
	}
	files := map[string][]byte{"Ventas.txt": res.Vouchers, "IVA_Ventas.txt": res.Aliquots, "unsupported.txt": []byte(unsupported.String())}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(*out, name), data, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Printf("go: %.2fs (%d unsupported invoices left out)\n", elapsed.Seconds(), len(ids))
	for why, n := range reasons {
		fmt.Printf("  %5d %s\n", n, why)
	}
}
