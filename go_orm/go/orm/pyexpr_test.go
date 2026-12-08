package orm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fakeRecord stands in for the user record in evaluator tests.
type fakeRecord map[string]any

func (f fakeRecord) PyAttr(_ context.Context, name string) (any, error) {
	v, ok := f[name]
	if !ok {
		return nil, fmt.Errorf("%w: no field %s", ErrPyExpr, name)
	}
	return v, nil
}

func TestPyExpr(t *testing.T) {
	user := fakeRecord{
		"id":                    int64(7),
		"partner_id":            fakeRecord{"id": int64(30)},
		"commercial_partner_id": fakeRecord{"id": int64(12)},
		"all_group_ids":         fakeRecord{"ids": []any{int64(1), int64(9)}},
	}
	names := map[string]any{
		"user":        user,
		"company_ids": []any{int64(1), int64(3)},
		"company_id":  int64(1),
		"time":        pyTimeModule{now: func() time.Time { return time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC) }},
	}
	cases := []struct{ src, want string }{
		// real ir.access domains
		{`['|', ('company_id', '=', False), ('company_id', 'parent_of', company_ids)]`,
			`[| [company_id = false] [company_id parent_of [1 3]]]`},
		{`[('company_id', 'in', company_ids + [False])]`, `[[company_id in [1 3 false]]]`},
		{`['|', ('create_uid', '=', user.id), ('group_ids', 'in', user.all_group_ids.ids)]`,
			`[| [create_uid = 7] [group_ids in [1 9]]]`},
		{`[('id', 'child_of', user.commercial_partner_id.id)]`, `[[id child_of 12]]`},
		{`[('parent_state', 'not in', ('cancel', 'draft')), ('move_id.partner_id','child_of',[user.commercial_partner_id.id])]`,
			`[[parent_state not in [cancel draft]] [move_id.partner_id child_of [12]]]`},
		{"[\n  ('channel_id', 'access', 'read'),  # comment\n]", `[[channel_id access read]]`},
		{`[('date', '<=', time.strftime('%Y-%m-%d'))]`, `[[date <= 2026-12-08]]`},
		{`[('a', '=', 1 if company_id == 1 else 2), ('b', 'in', [x for x in []] if False else [])]`, ``}, // comprehension: unsupported
	}
	for _, tc := range cases {
		n, err := ParsePyExpr(tc.src)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: expected parse error", tc.src)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		v, err := EvalPy(context.Background(), n, names)
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		d, err := PyToDomain(v)
		if err != nil {
			t.Errorf("%s: %v", tc.src, err)
			continue
		}
		if got := fmt.Sprint(d); got != tc.want {
			t.Errorf("%s\n  got  %s\n  want %s", tc.src, got, tc.want)
		}
	}
}

func TestPyExprSemantics(t *testing.T) {
	cases := map[string]any{
		`1 + 2 * 3`:         int64(7),
		`-7 // 2`:           int64(-4),
		`-7 % 2`:            int64(1),
		`7 / 2`:             3.5,
		`0 or 'x'`:          "x",
		`'' and 1`:          "",
		`not []`:            true,
		`1 in (1, 2)`:       true,
		`'a' not in 'abc'`:  false,
		`(1,) == (1,)`:      true,
		`[1] == (1,)`:       false,
		`None is None`:      true,
		`'b' if 0 else 'c'`: "c",
		`{'a': 1}['a']`:     int64(1),
		`[1, 2, 3][-1]`:     int64(3),
		`True == 1`:         true,
	}
	for src, want := range cases {
		n, err := ParsePyExpr(src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		got, err := EvalPy(context.Background(), n, nil)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s = %v, want %v", src, got, want)
		}
	}
	// fail closed
	for _, src := range []string{`user.id`, `__import__('os')`, `open('x')`, `1 +`, `"abc`} {
		n, err := ParsePyExpr(src)
		if err == nil {
			_, err = EvalPy(context.Background(), n, map[string]any{})
		}
		if !errors.Is(err, ErrPyExpr) {
			t.Errorf("%s: want ErrPyExpr, got %v", src, err)
		}
	}
}
