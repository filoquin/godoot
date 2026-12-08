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
	cbte, alic, err := vatbook.SaleTXT(ctx, env, vatbook.Options{CompanyIDs: []int64{*company}, DateFrom: *from, DateTo: *to})
	if err != nil {
		log.Fatal(err)
	}
	elapsed := time.Since(start)
	for name, data := range map[string][]byte{"Ventas.txt": cbte, "IVA_Ventas.txt": alic} {
		if err := os.WriteFile(filepath.Join(*out, name), data, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	fmt.Printf("go: %.2fs\n", elapsed.Seconds())
}
