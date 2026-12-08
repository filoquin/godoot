package orm

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Domain is an Odoo domain in Polish notation, e.g.
//
//	Domain{"|", Cond("name", "ilike", "foo"), []any{"ref", "=", "X"}}
//
// Leaves can be Cond values or 3-element []any slices (what JSON decodes to).
type Domain []any

// ErrUnsupported marks conditions the Go ORM cannot translate, typically
// non-stored fields with a Python search method.
var ErrUnsupported = errors.New("not supported by the Go ORM")

// Cond is a domain leaf.
type Cond struct {
	Path  string
	Op    string
	Value any
}

func C(path, op string, value any) Cond { return Cond{path, op, value} }

// ParseDomainJSON decodes a JSON domain such as `[["name","ilike","a"]]`.
func ParseDomainJSON(data []byte) (Domain, error) {
	var d Domain
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("parse domain: %w", err)
	}
	return d, nil
}

// --- AST ---------------------------------------------------------------------

type node interface{ isNode() }

type boolNode bool
type andNode []node
type orNode []node
type notNode struct{ child node }
type leafNode struct {
	path, op string
	value    any
}

func (boolNode) isNode() {}
func (andNode) isNode()  {}
func (orNode) isNode()   {}
func (notNode) isNode()  {}
func (leafNode) isNode() {}

func parseDomain(d Domain) (node, error) {
	if len(d) == 0 {
		return boolNode(true), nil
	}
	pos := 0
	var parts andNode
	for pos < len(d) {
		n, err := parseItem(d, &pos)
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return parts, nil
}

func parseItem(d Domain, pos *int) (node, error) {
	if *pos >= len(d) {
		return nil, fmt.Errorf("domain: missing operand")
	}
	item := d[*pos]
	*pos++
	switch v := item.(type) {
	case string:
		switch v {
		case "&", "|":
			a, err := parseItem(d, pos)
			if err != nil {
				return nil, err
			}
			b, err := parseItem(d, pos)
			if err != nil {
				return nil, err
			}
			if v == "&" {
				return andNode{a, b}, nil
			}
			return orNode{a, b}, nil
		case "!":
			a, err := parseItem(d, pos)
			if err != nil {
				return nil, err
			}
			return notNode{a}, nil
		}
		return nil, fmt.Errorf("domain: unknown operator %q", v)
	case Cond:
		return leafNode{v.Path, strings.ToLower(v.Op), normalizeValue(v.Value)}, nil
	case []any:
		if len(v) != 3 {
			return nil, fmt.Errorf("domain: invalid leaf %v", v)
		}
		op, ok := v[1].(string)
		if !ok {
			return nil, fmt.Errorf("domain: invalid operator in %v", v)
		}
		switch p := v[0].(type) {
		case string:
			return leafNode{p, strings.ToLower(op), normalizeValue(v[2])}, nil
		case float64, int, int64:
			// TRUE_LEAF (1, '=', 1) and FALSE_LEAF (0, '=', 1)
			return boolNode(fmt.Sprint(p) == fmt.Sprint(v[2])), nil
		}
		return nil, fmt.Errorf("domain: invalid path in %v", v)
	}
	return nil, fmt.Errorf("domain: unexpected item %T %v", item, item)
}

// normalizeValue turns JSON numbers into int64 when they are integral.
func normalizeValue(v any) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case int:
		return int64(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = normalizeValue(x[i])
		}
		return out
	case []int64:
		out := make([]any, len(x))
		for i := range x {
			out[i] = x[i]
		}
		return out
	case []int:
		out := make([]any, len(x))
		for i := range x {
			out[i] = int64(x[i])
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i := range x {
			out[i] = x[i]
		}
		return out
	case Domain:
		return x
	}
	return v
}

var invertOp = map[string]string{
	"=": "!=", "!=": "=",
	"in": "not in", "not in": "in",
	"like": "not like", "not like": "like",
	"ilike": "not ilike", "not ilike": "ilike",
	"=like": "not =like", "not =like": "=like",
	"=ilike": "not =ilike", "not =ilike": "=ilike",
	"any": "not any", "not any": "any",
}

func isNegative(op string) bool {
	return op == "!=" || strings.HasPrefix(op, "not ")
}

// negate pushes a negation down to the leaves, as Odoo's Domain.__invert__ does.
func negate(n node) node {
	switch v := n.(type) {
	case boolNode:
		return !v
	case notNode:
		return v.child
	case andNode:
		out := make(orNode, len(v))
		for i, c := range v {
			out[i] = negate(c)
		}
		return out
	case orNode:
		out := make(andNode, len(v))
		for i, c := range v {
			out[i] = negate(c)
		}
		return out
	case leafNode:
		if op, ok := invertOp[v.op]; ok {
			return leafNode{v.path, op, v.value}
		}
	}
	return notNode{n}
}

// --- Compiler ----------------------------------------------------------------

// Context mirrors the parts of Odoo's env.context that change SQL.
type Context struct {
	UID        int64   `json:"uid,omitempty"` // 0 or 1: superuser, no access check
	Lang       string  `json:"lang,omitempty"`
	CompanyID  int64   `json:"company_id,omitempty"`
	CompanyIDs []int64 `json:"company_ids,omitempty"` // allowed companies, the first one is the current
	ActiveTest *bool   `json:"active_test,omitempty"`
}

func (c Context) lang() string {
	if c.Lang == "" {
		return "en_US"
	}
	return c.Lang
}

func (c Context) company() int64 {
	switch {
	case c.CompanyID != 0:
		return c.CompanyID
	case len(c.CompanyIDs) > 0:
		return c.CompanyIDs[0]
	}
	return 1
}

func (c Context) activeTest() bool { return c.ActiveTest == nil || *c.ActiveTest }

type compiler struct {
	schema *Schema
	ctx    Context
	args   []any
	n      int
	// access returns the read access domain of a model for the user; nil means superuser
	access func(m *Model) (node, error)
	// noActive disables the active filter in x2many subqueries (access domains)
	noActive bool
}

type compilerMark struct{ args, n int }

func (c *compiler) mark() compilerMark     { return compilerMark{len(c.args), c.n} }
func (c *compiler) restore(m compilerMark) { c.args, c.n = c.args[:m.args], m.n }

func (c *compiler) arg(v any) string {
	c.args = append(c.args, v)
	return "$" + strconv.Itoa(len(c.args))
}

func (c *compiler) newAlias() string {
	c.n++
	return "t" + strconv.Itoa(c.n)
}

func qi(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func col(alias, column string) string { return qi(alias) + "." + qi(column) }

// query compiles a full "SELECT alias.id FROM table alias WHERE ..." subquery for
// a model, applying the active filter when activeTest is true. It returns the
// alias and the WHERE clause.
func (c *compiler) modelWhere(m *Model, d node, activeTest bool) (alias, where string, err error) {
	alias = c.newAlias()
	where, err = c.whereActive(m, alias, d, activeTest)
	return
}

func (c *compiler) whereActive(m *Model, alias string, d node, activeTest bool) (string, error) {
	if activeTest && m.ActiveName != "" && !mentionsField(d, m.ActiveName) {
		d = andNode{d, leafNode{m.ActiveName, "=", true}}
	}
	return c.where(m, alias, d)
}

func (c *compiler) subquery(m *Model, selectCol string, d node, activeTest bool) (string, error) {
	alias, where, err := c.modelWhere(m, d, activeTest)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s", col(alias, selectCol), qi(m.Table), qi(alias), where), nil
}

// mentionsField reports whether the top-level domain has a leaf on fname.
func mentionsField(n node, fname string) bool {
	switch v := n.(type) {
	case andNode:
		for _, c := range v {
			if mentionsField(c, fname) {
				return true
			}
		}
	case orNode:
		for _, c := range v {
			if mentionsField(c, fname) {
				return true
			}
		}
	case notNode:
		return mentionsField(v.child, fname)
	case leafNode:
		return v.path == fname
	}
	return false
}

func (c *compiler) where(m *Model, alias string, n node) (string, error) {
	switch v := n.(type) {
	case boolNode:
		if v {
			return "TRUE", nil
		}
		return "FALSE", nil
	case andNode, orNode:
		var children []node
		sep, empty := " AND ", "TRUE"
		if o, ok := v.(orNode); ok {
			children, sep, empty = o, " OR ", "FALSE"
		} else {
			children = v.(andNode)
		}
		if len(children) == 0 {
			return empty, nil
		}
		parts := make([]string, 0, len(children))
		for _, ch := range children {
			s, err := c.where(m, alias, ch)
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		return "(" + strings.Join(parts, sep) + ")", nil
	case notNode:
		neg := negate(v.child)
		if nn, ok := neg.(notNode); ok {
			s, err := c.where(m, alias, nn.child)
			if err != nil {
				return "", err
			}
			return "(" + s + ") IS NOT TRUE", nil
		}
		return c.where(m, alias, neg)
	case leafNode:
		return c.leaf(m, alias, v)
	case sqlNode:
		return col(alias, "id") + " IN (" + string(v) + ")", nil
	case sudoNode:
		// access domains are evaluated as superuser and without active filter
		saved, savedActive := c.access, c.noActive
		c.access, c.noActive = nil, true
		defer func() { c.access, c.noActive = saved, savedActive }()
		return c.where(m, alias, v.child)
	}
	return "", fmt.Errorf("domain: unexpected node %T", n)
}

func (c *compiler) leaf(m *Model, alias string, l leafNode) (string, error) {
	op, value := l.op, l.value
	switch op {
	case "=?":
		if isFalsy(value) {
			return "TRUE", nil
		}
		op = "="
	case "<>":
		op = "!="
	}
	// subqueries computed by Odoo (resolver output): {"sql": "SELECT ..."}
	if m, ok := value.(map[string]any); ok {
		if sql, ok := m["sql"].(string); ok {
			value = sqlNode(sql)
			switch op {
			case "in", "=":
				op = "any!"
			case "not in", "!=":
				op = "not any!"
			}
		}
	}

	fname, rest, _ := strings.Cut(l.path, ".")
	f, err := m.Field(fname)
	if err != nil {
		return "", err
	}

	// path traversal: a.b op v  =>  a any [(b op v)]
	if rest != "" {
		if !f.IsRelational() {
			return "", fmt.Errorf("domain: %s.%s is not relational, cannot follow %q", m.Name, fname, l.path)
		}
		return c.leaf(m, alias, leafNode{fname, "any", leafNode{rest, op, value}})
	}

	// fields inherited through _inherits: field op v  =>  parent_fk any [(field op v)]
	if f.Inherited && !f.Store {
		parent, _, _ := strings.Cut(f.Related, ".")
		return c.leaf(m, alias, leafNode{parent, "any", leafNode{fname, op, value}})
	}
	// non stored related fields are searched through their related path
	if !f.Store && f.Related != "" {
		return c.leaf(m, alias, leafNode{f.Related, op, value})
	}
	if !f.Store {
		return "", fmt.Errorf("domain: %s.%s is not stored (search method): %w", m.Name, fname, ErrUnsupported)
	}

	switch op {
	case "access":
		// (field, 'access', 'read'): the comodel records the user can read
		if c.access == nil {
			return "TRUE", nil
		}
		if !f.IsRelational() {
			return "", fmt.Errorf("domain: 'access' on non relational field %s", f.Name)
		}
		comodel, err := c.schema.Model(f.Relation)
		if err != nil {
			return "", err
		}
		an, err := c.access(comodel)
		if err != nil {
			return "", err
		}
		return c.leaf(m, alias, leafNode{fname, "any!", an})
	case "child_of", "parent_of":
		// Odoo treats (parent_field, child_of, x) on the model itself as (id, child_of, x)
		if f.Type == "many2one" && f.Relation == m.Name && f.Name == m.ParentName {
			f = idField
		}
		return c.hierarchy(m, alias, f, op, value)
	}

	if f.IsRelational() {
		return c.relational(m, alias, f, op, value)
	}
	return c.column(m, alias, f, op, value)
}

// subNode turns the value of an 'any' condition into an AST node.
func subNode(value any) (node, error) {
	switch v := value.(type) {
	case node:
		return v, nil
	case Domain:
		return parseDomain(v)
	case []any:
		return parseDomain(Domain(v))
	case Cond:
		return leafNode{v.Path, strings.ToLower(v.Op), normalizeValue(v.Value)}, nil
	}
	return nil, fmt.Errorf("domain: 'any' expects a domain, got %T", value)
}

func (c *compiler) relational(m *Model, alias string, f *Field, op string, value any) (string, error) {
	comodel, err := c.schema.Model(f.Relation)
	if err != nil {
		return "", err
	}

	// relational compared to strings: search on the comodel's name
	if s, ok := value.(string); ok && !strings.HasPrefix(op, "any") && !strings.HasPrefix(op, "not any") {
		positive := op
		anyOp := "any"
		if isNegative(op) {
			positive, anyOp = invertOp[op], "not any"
		}
		if positive == "=" {
			positive = "in"
			value = []any{s}
		}
		return c.relational(m, alias, f, anyOp, leafNode{nameField(comodel), positive, value})
	}

	if op == "=" || op == "!=" {
		if op == "=" {
			op = "in"
		} else {
			op = "not in"
		}
		value = toList(value)
	}

	switch op {
	case "any", "not any", "any!", "not any!":
		sub, err := subNode(value)
		if err != nil {
			return "", err
		}
		// 'any' applies the comodel access, 'any!' bypasses it (like Odoo)
		if c.access != nil && !strings.HasSuffix(op, "!") && !f.BypassSearchAccess {
			an, err := c.access(comodel)
			if err != nil {
				return "", err
			}
			sub = andNode{sub, an}
		}
		return c.any(m, alias, f, comodel, strings.HasPrefix(op, "any"), sub)
	case "in", "not in":
		if f.Type == "many2one" {
			return c.column(m, alias, f, op, value)
		}
		// x2many in ids: any [('id', 'in', ids)], False means empty
		ids, hasFalse := splitFalse(toList(value))
		positive := op == "in"
		var parts []string
		if len(ids) > 0 {
			s, err := c.any(m, alias, f, comodel, positive, leafNode{"id", "in", ids})
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		if hasFalse {
			s, err := c.any(m, alias, f, comodel, !positive, boolNode(true))
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		switch {
		case len(parts) == 0:
			if positive {
				return "FALSE", nil
			}
			return "TRUE", nil
		case len(parts) == 1:
			return parts[0], nil
		case positive:
			return "(" + parts[0] + " OR " + parts[1] + ")", nil
		default:
			return "(" + parts[0] + " AND " + parts[1] + ")", nil
		}
	case "like", "ilike", "=like", "=ilike", "not like", "not ilike", "not =like", "not =ilike":
		positive, anyOp := op, "any"
		if isNegative(op) {
			positive, anyOp = invertOp[op], "not any"
		}
		return c.relational(m, alias, f, anyOp, leafNode{nameField(comodel), positive, value})
	}
	if f.Type == "many2one" {
		return c.column(m, alias, f, op, value)
	}
	return "", fmt.Errorf("domain: operator %q not supported on %s %s.%s", op, f.Type, m.Name, f.Name)
}

func nameField(m *Model) string {
	if m.RecName != "" {
		return m.RecName
	}
	return "id"
}

func (c *compiler) any(m *Model, alias string, f *Field, comodel *Model, positive bool, sub node) (string, error) {
	inOp := " IN "
	if !positive {
		inOp = " NOT IN "
	}
	switch f.Type {
	case "many2one":
		// Odoo searches the comodel with active_test=False for many2one
		q, err := c.subquery(comodel, "id", sub, false)
		if err != nil {
			return "", err
		}
		expr := c.columnExpr(m, alias, f)
		sql := expr + inOp + "(" + q + ")"
		if !positive && !f.Required {
			sql = "(" + expr + " IS NULL OR " + sql + ")"
		}
		return sql, nil
	case "one2many":
		inv, err := comodel.Field(f.InverseName)
		if err != nil {
			return "", err
		}
		if !inv.HasColumn() {
			return "", fmt.Errorf("domain: inverse %s.%s is not stored", comodel.Name, f.InverseName)
		}
		sub = andNode{sub, leafNode{inv.Name, "!=", false}}
		q, err := c.subquery(comodel, inv.Name, sub, c.ctx.activeTest() && !c.noActive)
		if err != nil {
			return "", err
		}
		return col(alias, "id") + inOp + "(" + q + ")", nil
	case "many2many":
		q, err := c.subquery(comodel, "id", sub, c.ctx.activeTest() && !c.noActive)
		if err != nil {
			return "", err
		}
		rel := c.newAlias()
		return fmt.Sprintf("%s%s(SELECT %s FROM %s AS %s WHERE %s IN (%s))",
			col(alias, "id"), inOp, col(rel, f.Column1), qi(f.RelationTable), qi(rel), col(rel, f.Column2), q), nil
	}
	return "", fmt.Errorf("domain: 'any' on non relational field %s", f.Name)
}

// hierarchy implements child_of / parent_of on the comodel (or the model for 'id').
func (c *compiler) hierarchy(m *Model, alias string, f *Field, op string, value any) (string, error) {
	target := m
	if f.IsRelational() {
		var err error
		if target, err = c.schema.Model(f.Relation); err != nil {
			return "", err
		}
	} else if f.Name != "id" {
		return "", fmt.Errorf("domain: %s on non relational field %s", op, f.Name)
	}
	if target.ParentName == "" {
		return "", fmt.Errorf("domain: model %s has no parent field", target.Name)
	}
	parentCol := target.ParentName

	// value can be ids or a name to search
	var seed string
	if s, ok := value.(string); ok {
		q, err := c.subquery(target, "id", leafNode{nameField(target), "ilike", s}, false)
		if err != nil {
			return "", err
		}
		seed = q
	} else {
		ids, _ := splitFalse(toList(value))
		if len(ids) == 0 {
			return "FALSE", nil
		}
		ints := make([]int64, 0, len(ids))
		for _, id := range ids {
			i, ok := id.(int64)
			if !ok {
				return "", fmt.Errorf("domain: %s expects ids, got %v", op, id)
			}
			ints = append(ints, i)
		}
		seed = "SELECT unnest(" + c.arg(ints) + "::int4[])"
	}

	var related string
	h, r := c.newAlias(), c.newAlias()
	if op == "child_of" {
		if target.ParentStore {
			related = fmt.Sprintf("SELECT %s FROM %s AS %s WHERE EXISTS (SELECT 1 FROM %s AS %s WHERE %s IN (%s) AND %s LIKE %s || '%%')",
				col(h, "id"), qi(target.Table), qi(h), qi(target.Table), qi(r), col(r, "id"), seed, col(h, "parent_path"), col(r, "parent_path"))
		} else {
			related = fmt.Sprintf("WITH RECURSIVE %s(id) AS (%s UNION SELECT %s FROM %s AS %s JOIN %s ON %s = %s.id) SELECT id FROM %s",
				qi(r), seed, col(h, "id"), qi(target.Table), qi(h), qi(r), col(h, parentCol), qi(r), qi(r))
		}
	} else {
		if target.ParentStore {
			related = fmt.Sprintf("SELECT %s FROM %s AS %s WHERE EXISTS (SELECT 1 FROM %s AS %s WHERE %s IN (%s) AND %s LIKE %s || '%%')",
				col(h, "id"), qi(target.Table), qi(h), qi(target.Table), qi(r), col(r, "id"), seed, col(r, "parent_path"), col(h, "parent_path"))
		} else {
			related = fmt.Sprintf("WITH RECURSIVE %s(id, parent) AS (SELECT %s, %s FROM %s AS %s WHERE %s IN (%s) UNION SELECT %s, %s FROM %s AS %s JOIN %s ON %s = %s.parent) SELECT id FROM %s",
				qi(r), col(h, "id"), col(h, parentCol), qi(target.Table), qi(h), col(h, "id"), seed,
				col(h+"x", "id"), col(h+"x", parentCol), qi(target.Table), qi(h+"x"), qi(r), col(h+"x", "id"), qi(r), qi(r))
		}
	}

	switch {
	case f.Name == "id" || f.Type == "many2one":
		return c.columnExpr(m, alias, f) + " IN (" + related + ")", nil
	default: // x2many
		return c.any(m, alias, f, target, true, leafNode{"id", "any", sqlNode(related)})
	}
}

// sudoNode wraps an access domain, which Odoo optimizes as superuser.
type sudoNode struct{ child node }

func (sudoNode) isNode() {}

// sqlNode is a raw "id IN (sql)" condition used internally.
type sqlNode string

func (sqlNode) isNode() {}

func (c *compiler) inList(values []any) string {
	ph := make([]string, len(values))
	for i, v := range values {
		ph[i] = c.arg(v)
	}
	return "(" + strings.Join(ph, ", ") + ")"
}

// columnExpr returns the SQL expression reading a stored column field.
func (c *compiler) columnExpr(m *Model, alias string, f *Field) string {
	ref := col(alias, f.Name)
	switch {
	case f.Translate:
		lang := c.ctx.lang()
		if lang == "en_US" {
			return ref + "->>'en_US'"
		}
		return "COALESCE(" + ref + "->>" + c.arg(lang) + ", " + ref + "->>'en_US')"
	case f.CompanyDependent:
		cid := c.arg(strconv.FormatInt(c.ctx.company(), 10))
		typ := pgType(f)
		fallback := fmt.Sprintf(`(SELECT d.json_value::jsonb #>> '{}' FROM ir_default d JOIN ir_model_fields mf ON mf.id = d.field_id
			WHERE mf.model = %s AND mf.name = %s AND (d.user_id IS NULL OR d.user_id = 1)
			AND (d.company_id IS NULL OR d.company_id = %s::int4) AND d.condition IS NULL
			ORDER BY d.user_id, d.company_id, d.id LIMIT 1)`, c.arg(m.Name), c.arg(f.Name), cid)
		return fmt.Sprintf("COALESCE((%s->>%s)::%s, (%s)::%s)", ref, cid, typ, fallback, typ)
	}
	return ref
}

func pgType(f *Field) string {
	switch f.Type {
	case "many2one", "integer":
		return "int4"
	case "float", "monetary":
		return "numeric"
	case "boolean":
		return "bool"
	case "date":
		return "date"
	case "datetime":
		return "timestamp"
	case "char", "selection":
		return "varchar"
	}
	return "text"
}

func isTextType(f *Field) bool {
	switch f.Type {
	case "char", "text", "html", "selection":
		return true
	}
	return false
}

func (c *compiler) column(m *Model, alias string, f *Field, op string, value any) (string, error) {
	if f.Name != "id" && !f.HasColumn() {
		return "", fmt.Errorf("domain: %s.%s has no column", m.Name, f.Name)
	}
	expr := c.columnExpr(m, alias, f)
	canBeNull := !f.Required && f.Name != "id"

	switch op {
	case "=", "!=":
		if op == "=" {
			op = "in"
		} else {
			op = "not in"
		}
		value = toList(value)
	}

	switch op {
	case "in", "not in":
		list := toList(value)
		if len(list) == 0 {
			if op == "in" {
				return "FALSE", nil
			}
			return "TRUE", nil
		}
		if f.Type == "boolean" {
			possible := map[bool]bool{}
			for _, v := range list {
				possible[truthy(v)] = true
			}
			if op == "not in" {
				possible = map[bool]bool{true: !possible[true], false: !possible[false]}
			}
			switch {
			case possible[true] && possible[false]:
				return "TRUE", nil
			case possible[true]:
				return expr + " IS TRUE", nil
			case possible[false]:
				return expr + " IS NOT TRUE", nil
			}
			return "FALSE", nil
		}
		params, hasNull := splitFalse(list)
		sqlOp := " IN "
		if op == "not in" {
			sqlOp = " NOT IN "
		}
		var sql string
		if len(params) > 0 {
			sql = expr + sqlOp + c.inList(params)
		}
		if (op == "in") == hasNull {
			if !canBeNull {
				if sql == "" {
					return "FALSE", nil
				}
				return sql, nil
			}
			if sql == "" {
				return expr + " IS NULL", nil
			}
			return "(" + sql + " OR " + expr + " IS NULL)", nil
		}
		if op == "not in" && hasNull && sql == "" {
			if canBeNull {
				return expr + " IS NOT NULL", nil
			}
			return "TRUE", nil
		}
		return sql, nil

	case "like", "ilike", "=like", "=ilike", "not like", "not ilike", "not =like", "not =ilike":
		positive := strings.TrimPrefix(op, "not ")
		if isFalsy(value) {
			// '=like' false matches only empty values, 'like' false matches all
			if strings.Contains(positive, "=") == isNegative(op) {
				return "TRUE", nil
			}
			return c.column(m, alias, f, "=", false)
		}
		left := expr
		if !isTextType(f) {
			left = "(" + expr + ")::text"
		}
		pattern := fmt.Sprint(value)
		if !strings.HasPrefix(positive, "=") {
			pattern = "%" + pattern + "%"
		}
		sqlOp := " LIKE "
		if strings.HasSuffix(positive, "ilike") {
			sqlOp = " ILIKE "
		}
		if isNegative(op) {
			sqlOp = " NOT" + sqlOp
		}
		sql := left + sqlOp + c.arg(pattern)
		if isNegative(op) && canBeNull {
			sql = "(" + sql + " OR " + expr + " IS NULL)"
		}
		return sql, nil

	case "<", ">", "<=", ">=":
		return expr + " " + op + " " + c.arg(value), nil

	case "any", "not any", "any!", "not any!":
		// ('id', 'any', sqlNode) used by hierarchy and by the resolver output
		if s, ok := value.(sqlNode); ok && f.Name == "id" {
			if strings.HasPrefix(op, "any") {
				return expr + " IN (" + string(s) + ")", nil
			}
			return expr + " NOT IN (" + string(s) + ")", nil
		}
	}
	return "", fmt.Errorf("domain: operator %q not supported on %s.%s", op, m.Name, f.Name)
}

func toList(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case nil:
		return []any{false}
	}
	n := normalizeValue(v)
	if l, ok := n.([]any); ok {
		return l
	}
	return []any{n}
}

func splitFalse(list []any) (values []any, hasFalse bool) {
	for _, v := range list {
		if v == nil || v == false {
			hasFalse = true
			continue
		}
		values = append(values, v)
	}
	return
}

func isFalsy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		return x == ""
	case int64:
		return x == 0
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	}
	return false
}

func truthy(v any) bool { return !isFalsy(v) }
