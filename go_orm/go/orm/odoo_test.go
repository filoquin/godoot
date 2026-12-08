package orm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration tests against the godoot database. The oracle is the list of ids
// Odoo returns for each domain (testdata/odoo_cases.json, built by
// scripts/gen_cases.py); the SQL text is never compared.

type odooCase struct {
	Model   string  `json:"model"`
	Domain  Domain  `json:"domain"`
	Context Context `json:"context"`
	Login   string  `json:"login"`
	IDs     []int64 `json:"ids"`
	OdooSQL string  `json:"odoo_sql"`
	Error   *string `json:"error"`
}

func itEnv(tb testing.TB) *Env {
	tb.Helper()
	if os.Getenv("GO_ORM_IT") == "" {
		tb.Skip("set GO_ORM_IT=1 (./godoot it) to run against the database")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("GO_ORM_DSN"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	schema, err := LoadSchemaDB(ctx, pool)
	if err != nil {
		tb.Fatal(err)
	}
	return NewEnv(pool, schema)
}

func TestOdooCases(t *testing.T) {
	env := itEnv(t)
	data, err := os.ReadFile("testdata/odoo_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []odooCase
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	modes := map[string]*Env{"local": env}
	if url := os.Getenv("GO_ORM_ODOO_URL"); url != "" {
		modes["resolver"] = env.WithResolver(&HTTPResolver{URL: url, Token: os.Getenv("GO_ORM_ODOO_TOKEN")})
	}
	for mode, env := range modes {
		for _, tc := range cases {
			name := fmt.Sprintf("%s/%s %s %v %v", mode, tc.Login, tc.Model, tc.Domain, tc.Context.UID)
			t.Run(name, func(t *testing.T) { checkCase(t, env, mode, tc) })
		}
	}
}

func checkCase(t *testing.T, env *Env, mode string, tc odooCase) {
	denied := tc.Error != nil && strings.HasPrefix(*tc.Error, "AccessError")
	if tc.Error != nil && !denied {
		t.Skipf("odoo failed: %s", *tc.Error)
	}
	// JSON leaves arrive as []any, as from the HTTP API
	rs, err := env.WithContext(tc.Context).Model(tc.Model).Search(context.Background(), tc.Domain, SearchOptions{Order: "id"})
	if mode == "local" && (errors.Is(err, ErrUnsupported) || errors.Is(err, ErrPyExpr)) {
		t.Skipf("known gap: %v", err)
	}
	if denied {
		if !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("odoo denies access, go returned ids=%v err=%v", rs, err)
		}
		return
	}
	if mode == "local" && (errors.Is(err, ErrUnsupported) || errors.Is(err, ErrPyExpr)) {
		t.Skipf("known gap: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	got := rs.IDs
	if got == nil {
		got = []int64{}
	}
	want := tc.IDs
	if want == nil {
		want = []int64{}
	}
	if !slices.Equal(got, want) {
		sql, _, _ := env.WithContext(tc.Context).Model(tc.Model).SearchSQL(context.Background(), tc.Domain, SearchOptions{Order: "id"})
		t.Errorf("ids differ\n  odoo: %v\n  go:   %v\n  go sql:   %s\n  odoo sql: %s", want, got, sql, tc.OdooSQL)
	}
}

func TestOdooSearchRead(t *testing.T) {
	env := itEnv(t)
	ctx := context.Background()
	recs, err := env.Model("res.users").SearchRead(ctx, Domain{C("login", "=", "admin")},
		[]string{"login", "name", "partner_id", "group_ids", "create_date"}, SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("want 1 admin, got %d", len(recs))
	}
	r := recs[0]
	if r["login"] != "admin" || r["name"] == false {
		t.Errorf("unexpected record %v", r)
	}
	if m2o, ok := r["partner_id"].([]any); !ok || len(m2o) != 2 {
		t.Errorf("many2one must be [id, name], got %#v", r["partner_id"])
	}
	if ids, ok := r["group_ids"].([]int64); !ok || len(ids) == 0 {
		t.Errorf("many2many must be a non empty id list, got %#v", r["group_ids"])
	}

	rs, err := env.Model("res.partner").Search(ctx, Domain{C("is_company", "=", true)}, SearchOptions{Limit: 3, Order: "id desc"})
	if err != nil {
		t.Fatal(err)
	}
	read, err := rs.Read(ctx, []string{"name", "country_id"})
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range read {
		if r["id"] != rs.IDs[i] {
			t.Errorf("Read must keep the recordset order: %v vs %v", r["id"], rs.IDs)
		}
	}
}

func TestOdooConcurrentSearchRead(t *testing.T) {
	env := itEnv(t)
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := env.Model("account.move.line").SearchRead(context.Background(),
				Domain{C("move_id.state", "=", "posted")}, []string{"account_id", "debit", "credit", "date", "partner_id"}, SearchOptions{})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}
