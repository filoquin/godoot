package orm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// Env gives access to models, like Odoo's env. It is safe for concurrent use;
// the schema can be swapped at runtime with SetSchema.
// TrustedSearchOverrides lists models whose _search override does not change
// the result, so Go can translate their domains itself.
var TrustedSearchOverrides = map[string]bool{
	"account.move.line": true, // only adds recon_limit to the context
}

type Env struct {
	db       Querier
	schema   *atomic.Pointer[Schema]
	access   *accessCache
	resolver Resolver
	Ctx      Context
}

func NewEnv(db Querier, schema *Schema) *Env {
	p := &atomic.Pointer[Schema]{}
	p.Store(schema)
	return &Env{db: db, schema: p, access: &accessCache{}}
}

func (e *Env) clone() *Env { c := *e; return &c }

// WithContext returns a copy of the env sharing the schema and the connection.
func (e *Env) WithContext(ctx Context) *Env { c := e.clone(); c.Ctx = ctx; return c }

// WithDB returns a copy of the env that runs its queries on db (e.g. a pgx.Tx).
func (e *Env) WithDB(db Querier) *Env { c := e.clone(); c.db = db; return c }

// WithResolver returns a copy of the env that asks Odoo for what Go cannot translate.
func (e *Env) WithResolver(r Resolver) *Env { c := e.clone(); c.resolver = r; return c }

func (e *Env) Schema() *Schema     { return e.schema.Load() }
func (e *Env) SetSchema(s *Schema) { e.schema.Store(s) }

func (e *Env) Model(name string) *ModelEnv { return &ModelEnv{env: e, name: name} }

type ModelEnv struct {
	env  *Env
	name string
}

type SearchOptions struct {
	Limit  int
	Offset int
	Order  string // Odoo syntax, e.g. "date desc, id"; empty means the model _order
}

// Recordset is a list of ids of a model.
type Recordset struct {
	model *ModelEnv
	IDs   []int64
}

type Record map[string]any

// SearchSQL builds the SQL of a search, without running it. It may call the
// resolver (Odoo), hence the context.
func (me *ModelEnv) SearchSQL(ctx context.Context, domain Domain, opts SearchOptions) (string, []any, error) {
	s := me.env.Schema()
	m, err := s.Model(me.name)
	if err != nil {
		return "", nil, err
	}
	c := &compiler{schema: s, ctx: me.env.Ctx}
	alias := c.newAlias()
	where, err := me.where(ctx, c, m, alias, domain)
	if err != nil {
		return "", nil, err
	}
	order, err := c.orderBy(m, alias, opts.Order)
	if err != nil {
		return "", nil, err
	}
	sql := fmt.Sprintf("SELECT %s FROM %s AS %s WHERE %s ORDER BY %s", col(alias, "id"), qi(m.Table), qi(alias), where, order)
	sql += limitOffset(opts)
	return sql, c.args, nil
}

// where translates the domain plus the user's access domain. What Go cannot
// translate (non-stored fields with a search method, rules with unknown
// expressions) goes to the resolver: first its resolved domain, then its SQL.
func (me *ModelEnv) where(ctx context.Context, c *compiler, m *Model, alias string, domain Domain) (string, error) {
	env := me.env
	tree, err := parseDomain(domain)
	if err != nil {
		return "", err
	}
	activeTest := env.Ctx.activeTest()
	withAccess := !env.Ctx.isSuperuser()
	full := tree
	var localErr error
	customSearch := m.CustomSearch && !TrustedSearchOverrides[m.Name]
	if customSearch {
		// its access checks may live in Python too: only Odoo can answer
		localErr = fmt.Errorf("%s overrides _search in Python: %w", m.Name, ErrUnsupported)
	} else if withAccess {
		groups, err := env.userGroups(ctx, env.Ctx.UID)
		if err != nil {
			return "", err
		}
		c.access = func(cm *Model) (node, error) { return env.accessNode(ctx, cm, groups, 0) }
		an, err := c.access(m)
		switch {
		case err != nil:
			localErr = err
		case an == boolNode(false):
			// like _search: empty result if the model is readable, else an error
			ok, err := env.hasPermission(ctx, m, groups)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", fmt.Errorf("%w: user %d cannot read %s", ErrAccessDenied, env.Ctx.UID, m.Name)
			}
			return "FALSE", nil
		default:
			full = andNode{tree, an}
		}
	}
	if localErr == nil {
		mk := c.mark()
		sql, err := c.whereActive(m, alias, full, activeTest)
		if err == nil {
			return sql, nil
		}
		c.restore(mk)
		localErr = err
	}
	if env.resolver == nil || !(errors.Is(localErr, ErrUnsupported) || errors.Is(localErr, ErrPyExpr)) {
		return "", localErr
	}
	res, err := env.resolver.Resolve(ctx, m.Name, domain, env.Ctx, withAccess)
	if err != nil {
		return "", err
	}
	if res.Domain != nil && !customSearch {
		if rt, err := parseDomain(res.Domain); err == nil {
			mk := c.mark()
			saved := c.access
			c.access = nil // the resolved domain already has the access rules
			sql, err := c.whereActive(m, alias, rt, activeTest)
			c.access = saved
			if err == nil {
				return sql, nil
			}
			c.restore(mk)
		}
	}
	// Odoo's own SQL already filters active records and access. It comes
	// parenthesized: "(SELECT ...)" or, for a fixed list of ids, "(1, 2, 3)".
	sql := strings.TrimSpace(res.SQL)
	if !strings.HasPrefix(sql, "(") {
		sql = "(" + sql + ")"
	}
	return col(alias, "id") + " IN " + sql, nil
}

func limitOffset(opts SearchOptions) string {
	s := ""
	if opts.Limit > 0 {
		s += " LIMIT " + strconv.Itoa(opts.Limit)
	}
	if opts.Offset > 0 {
		s += " OFFSET " + strconv.Itoa(opts.Offset)
	}
	return s
}

func (me *ModelEnv) Search(ctx context.Context, domain Domain, opts SearchOptions) (*Recordset, error) {
	sql, args, err := me.SearchSQL(ctx, domain, opts)
	if err != nil {
		return nil, err
	}
	rows, err := me.env.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("%w\nSQL: %s", err, sql)
	}
	defer rows.Close()
	rs := &Recordset{model: me}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		rs.IDs = append(rs.IDs, id)
	}
	return rs, rows.Err()
}

func (me *ModelEnv) Browse(ids ...int64) *Recordset { return &Recordset{model: me, IDs: ids} }

// Read reads the given fields of the records, keeping the recordset order.
func (rs *Recordset) Read(ctx context.Context, fields []string) ([]Record, error) {
	if len(rs.IDs) == 0 {
		return []Record{}, nil
	}
	return rs.model.read(ctx, fields, func(c *compiler, alias string) (string, string, error) {
		return col(alias, "id") + " = ANY(" + c.arg(rs.IDs) + "::int4[])",
			"array_position(" + c.arg(rs.IDs) + "::int4[], " + col(alias, "id") + ")", nil
	}, SearchOptions{})
}

// SearchRead runs search and read in a single query.
func (me *ModelEnv) SearchRead(ctx context.Context, domain Domain, fields []string, opts SearchOptions) ([]Record, error) {
	return me.read(ctx, fields, func(c *compiler, alias string) (string, string, error) {
		m, _ := c.schema.Model(me.name)
		where, err := me.where(ctx, c, m, alias, domain)
		if err != nil {
			return "", "", err
		}
		order, err := c.orderBy(m, alias, opts.Order)
		return where, order, err
	}, opts)
}

type readColumn struct {
	name string
	kind string // "plain", "many2one", "x2many"
}

func (me *ModelEnv) read(ctx context.Context, fields []string, filter func(*compiler, string) (string, string, error), opts SearchOptions) ([]Record, error) {
	s := me.env.Schema()
	m, err := s.Model(me.name)
	if err != nil {
		return nil, err
	}
	c := &compiler{schema: s, ctx: me.env.Ctx}
	alias := c.newAlias()
	joins := map[string]string{} // _inherits fk -> alias
	var joinSQL []string

	if len(fields) == 0 {
		for name, f := range m.Fields {
			// like Odoo's read() without fields, but only columns: x2many must be asked for
			if f.HasColumn() && f.Type != "binary" && f.Type != "properties" && f.Type != "json" {
				fields = append(fields, name)
			}
		}
	}

	selects := []string{col(alias, "id")}
	cols := []readColumn{{"id", "plain"}}
	for _, name := range fields {
		if name == "id" {
			continue
		}
		f, err := m.Field(name)
		if err != nil {
			return nil, err
		}
		owner, ownerAlias, field := m, alias, f
		if f.Inherited && !f.Store {
			fk, _, _ := strings.Cut(f.Related, ".")
			fkField, err := m.Field(fk)
			if err != nil {
				return nil, err
			}
			if owner, err = s.Model(fkField.Relation); err != nil {
				return nil, err
			}
			if field, err = owner.Field(name); err != nil {
				return nil, err
			}
			a, ok := joins[fk]
			if !ok {
				a = c.newAlias()
				joins[fk] = a
				joinSQL = append(joinSQL, fmt.Sprintf("LEFT JOIN %s AS %s ON %s = %s", qi(owner.Table), qi(a), col(a, "id"), col(alias, fk)))
			}
			ownerAlias = a
		}
		expr, kind, err := c.readExpr(owner, ownerAlias, field)
		if err != nil {
			return nil, err
		}
		selects = append(selects, expr)
		cols = append(cols, readColumn{name, kind})
	}

	where, order, err := filter(c, alias)
	if err != nil {
		return nil, err
	}
	sql := fmt.Sprintf("SELECT %s FROM %s AS %s %s WHERE %s",
		strings.Join(selects, ", "), qi(m.Table), qi(alias), strings.Join(joinSQL, " "), where)
	if order != "" {
		sql += " ORDER BY " + order
	}
	sql += limitOffset(opts)

	rows, err := me.env.db.Query(ctx, sql, c.args...)
	if err != nil {
		return nil, fmt.Errorf("%w\nSQL: %s", err, sql)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		rec := make(Record, len(cols))
		for i, rc := range cols {
			rec[rc.name] = convertValue(vals[i], rc.kind)
		}
		out = append(out, rec)
	}
	if out == nil {
		out = []Record{}
	}
	return out, rows.Err()
}

// readExpr returns the select expression of a field.
func (c *compiler) readExpr(m *Model, alias string, f *Field) (string, string, error) {
	switch f.Type {
	case "many2one":
		comodel, err := c.schema.Model(f.Relation)
		if err != nil {
			return "", "", err
		}
		name := "NULL::text"
		if rn, err := comodel.Field(nameField(comodel)); err == nil && rn.HasColumn() {
			a := c.newAlias()
			name = fmt.Sprintf("(SELECT (%s)::text FROM %s AS %s WHERE %s = %s)",
				c.columnExpr(comodel, a, rn), qi(comodel.Table), qi(a), col(a, "id"), c.columnExpr(m, alias, f))
		}
		return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE ARRAY[(%s)::text, %s] END", c.columnExpr(m, alias, f), c.columnExpr(m, alias, f), name), "many2one", nil
	case "one2many":
		comodel, err := c.schema.Model(f.Relation)
		if err != nil {
			return "", "", err
		}
		a := c.newAlias()
		return fmt.Sprintf("ARRAY(SELECT %s FROM %s AS %s WHERE %s = %s ORDER BY %s)",
			col(a, "id"), qi(comodel.Table), qi(a), col(a, f.InverseName), col(alias, "id"), col(a, "id")), "x2many", nil
	case "many2many":
		a := c.newAlias()
		return fmt.Sprintf("ARRAY(SELECT %s FROM %s AS %s WHERE %s = %s ORDER BY %s)",
			col(a, f.Column2), qi(f.RelationTable), qi(a), col(a, f.Column1), col(alias, "id"), col(a, f.Column2)), "x2many", nil
	}
	if !f.HasColumn() {
		return "", "", fmt.Errorf("read: %s.%s is not stored (computed fields are not supported)", m.Name, f.Name)
	}
	expr := c.columnExpr(m, alias, f)
	switch f.Type {
	case "float", "monetary":
		expr = "(" + expr + ")::float8"
	case "date", "datetime":
		return expr, f.Type, nil
	}
	return expr, "plain", nil
}

func convertValue(v any, kind string) any {
	if v == nil {
		return false
	}
	switch kind {
	case "many2one":
		arr, ok := v.([]any)
		if !ok || len(arr) != 2 {
			return v
		}
		id, _ := strconv.ParseInt(fmt.Sprint(arr[0]), 10, 64)
		name := arr[1]
		if name == nil {
			name = false
		}
		return []any{id, name}
	case "x2many":
		arr, _ := v.([]any)
		ids := make([]int64, 0, len(arr))
		for _, x := range arr {
			switch n := x.(type) {
			case int32:
				ids = append(ids, int64(n))
			case int64:
				ids = append(ids, n)
			}
		}
		return ids
	}
	switch x := v.(type) {
	case int32:
		return int64(x)
	case time.Time:
		if kind == "date" {
			return x.Format(time.DateOnly)
		}
		return x.Format(time.DateTime)
	case pgtype.Numeric:
		f, _ := x.Float64Value()
		return f.Float64
	case *big.Int:
		return x.Int64()
	}
	return v
}

// orderBy translates an Odoo order spec to SQL. Only stored columns are supported;
// many2one fields are ordered by their id (Odoo orders them by the comodel _order).
func (c *compiler) orderBy(m *Model, alias, order string) (string, error) {
	if order == "" {
		order = m.Order
	}
	if order == "" {
		order = "id"
	}
	var parts []string
	for _, item := range strings.Split(order, ",") {
		tokens := strings.Fields(strings.TrimSpace(item))
		if len(tokens) == 0 {
			continue
		}
		f, err := m.Field(tokens[0])
		if err != nil {
			return "", fmt.Errorf("order: %w", err)
		}
		if f.Name != "id" && !f.HasColumn() {
			continue // Odoo ignores non stored fields in _order too
		}
		dir := ""
		nulls := ""
		for _, t := range tokens[1:] {
			switch strings.ToLower(t) {
			case "asc":
				dir = " ASC"
			case "desc":
				dir = " DESC"
			case "nulls", "first", "last":
				nulls += " " + strings.ToUpper(t)
			}
		}
		parts = append(parts, c.columnExpr(m, alias, f)+dir+nulls)
	}
	if len(parts) == 0 {
		parts = []string{col(alias, "id")}
	}
	return strings.Join(parts, ", "), nil
}
