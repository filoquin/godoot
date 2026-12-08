package orm

import (
	"context"
	"strings"
	"testing"
)

// testSchema is a tiny hand-written schema, enough to check the SQL shape
// without a database. Behavior against Odoo is checked in odoo_test.go.
func testSchema(t *testing.T) *Schema {
	t.Helper()
	s, err := ParseSchema([]byte(`{
	 "schema_version": 1,
	 "models": {
	  "res.partner": {"name": "res.partner", "table": "res_partner", "rec_name": "name", "active_name": "active",
	   "parent_name": "parent_id", "order": "name, id", "inherits": {},
	   "fields": {
	    "name": {"name": "name", "type": "char", "store": true, "column_type": "varchar"},
	    "email": {"name": "email", "type": "char", "store": true, "column_type": "varchar"},
	    "active": {"name": "active", "type": "boolean", "store": true, "column_type": "bool"},
	    "parent_id": {"name": "parent_id", "type": "many2one", "store": true, "column_type": "int4", "relation": "res.partner"},
	    "country_id": {"name": "country_id", "type": "many2one", "store": true, "column_type": "int4", "relation": "res.country"},
	    "child_ids": {"name": "child_ids", "type": "one2many", "store": true, "relation": "res.partner", "inverse_name": "parent_id"},
	    "category_id": {"name": "category_id", "type": "many2many", "store": true, "relation": "res.partner.category",
	      "relation_table": "res_partner_res_partner_category_rel", "column1": "partner_id", "column2": "category_id"},
	    "barcode": {"name": "barcode", "type": "char", "store": true, "column_type": "jsonb", "company_dependent": true}
	   }},
	  "res.country": {"name": "res.country", "table": "res_country", "rec_name": "name", "order": "name", "inherits": {},
	   "fields": {
	    "name": {"name": "name", "type": "char", "store": true, "column_type": "jsonb", "translate": true, "required": true},
	    "code": {"name": "code", "type": "char", "store": true, "column_type": "varchar"}
	   }},
	  "res.partner.category": {"name": "res.partner.category", "table": "res_partner_category", "rec_name": "name",
	   "active_name": "active", "order": "name", "inherits": {},
	   "fields": {
	    "name": {"name": "name", "type": "char", "store": true, "column_type": "jsonb", "translate": true},
	    "active": {"name": "active", "type": "boolean", "store": true, "column_type": "bool"}
	   }},
	  "res.users": {"name": "res.users", "table": "res_users", "rec_name": "name", "active_name": "active",
	   "order": "id", "inherits": {"res.partner": "partner_id"},
	   "fields": {
	    "partner_id": {"name": "partner_id", "type": "many2one", "store": true, "column_type": "int4", "relation": "res.partner", "required": true},
	    "active": {"name": "active", "type": "boolean", "store": true, "column_type": "bool"},
	    "name": {"name": "name", "type": "char", "store": false, "column_type": "varchar", "inherited": true, "related": "partner_id.name"}
	   }}
	 }}`))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseDomain(t *testing.T) {
	d, err := ParseDomainJSON([]byte(`["|", ["a", "=", 1], "!", ["b", "in", [1, 2.5]], [1, "=", 1]]`))
	if err != nil {
		t.Fatal(err)
	}
	n, err := parseDomain(d)
	if err != nil {
		t.Fatal(err)
	}
	and, ok := n.(andNode)
	if !ok || len(and) != 2 {
		t.Fatalf("want implicit AND of 2, got %#v", n)
	}
	or := and[0].(orNode)
	if l := or[0].(leafNode); l.value != int64(1) {
		t.Fatalf("integral JSON numbers must become int64, got %T", l.value)
	}
	if and[1] != boolNode(true) {
		t.Fatalf("TRUE_LEAF not recognized: %#v", and[1])
	}
	for _, bad := range []string{`["|", ["a", "=", 1]]`, `["&"]`, `[["a", "="]]`, `["?", ["a","=",1]]`} {
		d, _ := ParseDomainJSON([]byte(bad))
		if _, err := parseDomain(d); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}

func TestSearchSQL(t *testing.T) {
	env := NewEnv(nil, testSchema(t))
	cases := []struct {
		model  string
		domain Domain
		ctx    Context
		want   []string // fragments that must appear, in order
	}{
		{"res.partner", Domain{C("name", "ilike", "foo")}, Context{},
			[]string{`"t1"."name" ILIKE $1`, `"t1"."active" IS TRUE`, `ORDER BY "t1"."name", "t1"."id"`}},
		{"res.partner", Domain{C("active", "=", false)}, Context{},
			[]string{`WHERE "t1"."active" IS NOT TRUE ORDER`}},
		{"res.partner", Domain{C("email", "!=", "x")}, Context{},
			[]string{`("t1"."email" NOT IN ($1) OR "t1"."email" IS NULL)`}},
		{"res.partner", Domain{C("email", "=", false)}, Context{},
			[]string{`"t1"."email" IS NULL`}},
		{"res.partner", Domain{"!", C("name", "=", "x")}, Context{},
			[]string{`("t1"."name" NOT IN ($1) OR "t1"."name" IS NULL)`}},
		{"res.partner", Domain{C("country_id.code", "=", "AR")}, Context{},
			[]string{`"t1"."country_id" IN (SELECT "t2"."id" FROM "res_country" AS "t2" WHERE "t2"."code" IN ($1))`}},
		{"res.partner", Domain{C("country_id.code", "!=", "AR")}, Context{},
			[]string{`"t1"."country_id" IN (SELECT "t2"."id" FROM "res_country" AS "t2" WHERE ("t2"."code" NOT IN ($1) OR "t2"."code" IS NULL))`}},
		{"res.partner", Domain{C("child_ids.email", "ilike", "x")}, Context{},
			[]string{`"t1"."id" IN (SELECT "t2"."parent_id" FROM "res_partner" AS "t2" WHERE`, `"t2"."parent_id" IS NOT NULL`, `"t2"."active" IS TRUE`}},
		{"res.partner", Domain{C("category_id", "=", false)}, Context{},
			[]string{`"t1"."id" NOT IN (SELECT "t3"."partner_id" FROM "res_partner_res_partner_category_rel" AS "t3" WHERE "t3"."category_id" IN (SELECT "t2"."id"`}},
		{"res.partner", Domain{C("country_id", "ilike", "arg")}, Context{Lang: "es_AR"},
			[]string{`COALESCE("t2"."name"->>$1, "t2"."name"->>'en_US') ILIKE $2`}},
		{"res.users", Domain{C("name", "ilike", "adm")}, Context{},
			[]string{`"t1"."partner_id" IN (SELECT "t2"."id" FROM "res_partner" AS "t2" WHERE "t2"."name" ILIKE $1)`}},
		{"res.partner", Domain{C("id", "child_of", []any{1})}, Context{},
			[]string{`"t1"."id" IN (WITH RECURSIVE`}},
		{"res.partner", Domain{C("barcode", "=", "123")}, Context{CompanyID: 3},
			[]string{`COALESCE(("t1"."barcode"->>$1)::varchar`}},
	}
	for _, tc := range cases {
		sql, _, err := env.WithContext(tc.ctx).Model(tc.model).SearchSQL(context.Background(), tc.domain, SearchOptions{})
		if err != nil {
			t.Errorf("%v: %v", tc.domain, err)
			continue
		}
		pos := 0
		for _, frag := range tc.want {
			i := strings.Index(sql[pos:], frag)
			if i < 0 {
				t.Errorf("%s %v\n  missing: %s\n  in:      %s", tc.model, tc.domain, frag, sql)
				break
			}
			pos += i + len(frag)
		}
	}
}

func TestSearchSQLErrors(t *testing.T) {
	env := NewEnv(nil, testSchema(t))
	for _, d := range []Domain{
		{C("nope", "=", 1)},
		{C("name.x", "=", 1)},
		{C("name", "~", 1)},
	} {
		if _, _, err := env.Model("res.partner").SearchSQL(context.Background(), d, SearchOptions{}); err == nil {
			t.Errorf("expected error for %v", d)
		}
	}
}
