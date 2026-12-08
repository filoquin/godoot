package orm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrAccessDenied: the user has no read permission at all on the model.
var ErrAccessDenied = errors.New("access denied")

// SuperuserID is Odoo's __system__ user, which bypasses access.
const SuperuserID = 1

type accessRule struct {
	groupID int64 // 0 for global restrictions
	domain  string
	parsed  pyNode
}

// accessCache keeps the read rules of each model. Reset it when Odoo signals
// a change of the 'stable' cache (ir.access writes invalidate it).
type accessCache struct {
	mu    sync.Mutex
	rules map[string][]accessRule
}

func (a *accessCache) reset() {
	a.mu.Lock()
	a.rules = nil
	a.mu.Unlock()
}

// ResetAccessCache drops the cached ir.access rules.
func (e *Env) ResetAccessCache() { e.access.reset() }

func (e *Env) readRules(ctx context.Context, model string) ([]accessRule, error) {
	e.access.mu.Lock()
	rules, ok := e.access.rules[model]
	e.access.mu.Unlock()
	if ok {
		return rules, nil
	}
	rows, err := e.db.Query(ctx, `SELECT COALESCE(a.group_id, 0), COALESCE(a.domain, '')
		FROM ir_access a JOIN ir_model m ON m.id = a.model_id
		WHERE a.active AND m.model = $1 AND strpos(a.operation, 'r') > 0
		ORDER BY a.id`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r accessRule
		if err := rows.Scan(&r.groupID, &r.domain); err != nil {
			return nil, err
		}
		if strings.TrimSpace(r.domain) != "" {
			if r.parsed, err = ParsePyExpr(r.domain); err != nil {
				return nil, fmt.Errorf("ir.access domain %q: %w", r.domain, err)
			}
		}
		rules = append(rules, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	e.access.mu.Lock()
	if e.access.rules == nil {
		e.access.rules = map[string][]accessRule{}
	}
	e.access.rules[model] = rules
	e.access.mu.Unlock()
	return rules, nil
}

// userGroups returns the groups of the user, implied groups included
// (res.users.all_group_ids).
func (e *Env) userGroups(ctx context.Context, uid int64) (map[int64]bool, error) {
	rows, err := e.db.Query(ctx, `WITH RECURSIVE g(id) AS (
			SELECT gid FROM res_groups_users_rel WHERE uid = $1
			UNION SELECT r.hid FROM res_groups_implied_rel r JOIN g ON r.gid = g.id)
		SELECT id FROM g`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		groups[id] = true
	}
	return groups, rows.Err()
}

func (c Context) isSuperuser() bool { return c.UID == 0 || c.UID == SuperuserID }

func (c Context) companyIDs() []int64 {
	if len(c.CompanyIDs) > 0 {
		return c.CompanyIDs
	}
	return []int64{c.company()}
}

// accessNode returns the read access domain of the model for the context user,
// like BaseModel._access_domain('read'): OR of the permissions of the user's
// groups, AND the global restrictions and the access of _inherits parents.
func (e *Env) accessNode(ctx context.Context, m *Model, groups map[int64]bool, depth int) (node, error) {
	if depth > 8 {
		return nil, fmt.Errorf("access: recursion too deep on %s", m.Name)
	}
	var restrictions andNode
	for parent, fk := range m.Inherits {
		pm, err := e.Schema().Model(parent)
		if err != nil {
			return nil, err
		}
		pn, err := e.accessNode(ctx, pm, groups, depth+1)
		if err != nil {
			return nil, err
		}
		if pn == boolNode(false) {
			return boolNode(false), nil
		}
		if s, ok := pn.(sudoNode); ok {
			pn = s.child
		}
		restrictions = append(restrictions, leafNode{fk, "any", pn})
	}
	rules, err := e.readRules(ctx, m.Name)
	if err != nil {
		return nil, err
	}
	var permissions orNode
	var names map[string]any
	for _, r := range rules {
		if r.groupID != 0 && !groups[r.groupID] {
			continue
		}
		var n node = boolNode(true)
		if r.parsed != nil {
			if names == nil {
				names = e.accessEvalContext()
			}
			v, err := EvalPy(ctx, r.parsed, names)
			if err != nil {
				return nil, fmt.Errorf("access %s: %w", m.Name, err)
			}
			d, err := PyToDomain(v)
			if err != nil {
				return nil, fmt.Errorf("access %s: %w", m.Name, err)
			}
			if n, err = parseDomain(d); err != nil {
				return nil, err
			}
		}
		if r.groupID != 0 {
			permissions = append(permissions, n)
		} else {
			restrictions = append(restrictions, n)
		}
	}
	if len(permissions) == 0 {
		return boolNode(false), nil
	}
	return sudoNode{andNode{orNode(permissions), restrictions}}, nil
}

// hasPermission tells whether some group of the user grants read on the model,
// whatever the domain (the model-level part of check_access).
func (e *Env) hasPermission(ctx context.Context, m *Model, groups map[int64]bool) (bool, error) {
	rules, err := e.readRules(ctx, m.Name)
	if err != nil {
		return false, err
	}
	for _, r := range rules {
		if r.groupID != 0 && groups[r.groupID] {
			return true, nil
		}
	}
	return false, nil
}

// accessEvalContext mirrors ir.access._eval_context().
func (e *Env) accessEvalContext() map[string]any {
	ids := make([]any, 0)
	for _, id := range e.Ctx.companyIDs() {
		ids = append(ids, id)
	}
	return map[string]any{
		"user":        &pyRecord{env: e.WithContext(Context{}), model: "res.users", ids: []int64{e.Ctx.UID}},
		"time":        pyTimeModule{now: time.Now},
		"company_ids": ids,
		"company_id":  e.Ctx.company(),
	}
}

// pyRecord exposes a recordset to the expression evaluator. Reads go through
// the Go ORM, so only stored fields work, plus a few computed ones below.
type pyRecord struct {
	env   *Env
	model string
	ids   []int64
}

func (r *pyRecord) Len() int { return len(r.ids) }

var pyComputed = map[string]func(ctx context.Context, r *pyRecord) (any, error){
	"res.users.all_group_ids": func(ctx context.Context, r *pyRecord) (any, error) {
		if len(r.ids) != 1 {
			return nil, fmt.Errorf("%w: all_group_ids expects one user", ErrPyExpr)
		}
		groups, err := r.env.userGroups(ctx, r.ids[0])
		if err != nil {
			return nil, err
		}
		ids := make([]int64, 0, len(groups))
		for id := range groups {
			ids = append(ids, id)
		}
		return &pyRecord{env: r.env, model: "res.groups", ids: ids}, nil
	},
}

func (r *pyRecord) PyAttr(ctx context.Context, name string) (any, error) {
	switch name {
	case "id":
		if len(r.ids) == 0 {
			return false, nil
		}
		if len(r.ids) > 1 {
			return nil, fmt.Errorf("%w: expected singleton %s%v", ErrPyExpr, r.model, r.ids)
		}
		return r.ids[0], nil
	case "ids":
		out := make([]any, len(r.ids))
		for i, id := range r.ids {
			out[i] = id
		}
		return out, nil
	}
	if fn, ok := pyComputed[r.model+"."+name]; ok {
		return fn(ctx, r)
	}
	m, err := r.env.Schema().Model(r.model)
	if err != nil {
		return nil, err
	}
	f, err := m.Field(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPyExpr, err)
	}
	if len(r.ids) == 0 {
		if f.IsRelational() {
			return &pyRecord{env: r.env, model: f.Relation}, nil
		}
		return false, nil
	}
	recs, err := r.env.Model(r.model).Browse(r.ids...).Read(ctx, []string{name})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	switch f.Type {
	case "many2one", "one2many", "many2many":
		var ids []int64
		seen := map[int64]bool{}
		for _, rec := range recs {
			switch v := rec[name].(type) {
			case []any: // many2one [id, name]
				if id, ok := v[0].(int64); ok && !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			case []int64:
				for _, id := range v {
					if !seen[id] {
						seen[id] = true
						ids = append(ids, id)
					}
				}
			}
		}
		return &pyRecord{env: r.env, model: f.Relation, ids: ids}, nil
	}
	if len(recs) != 1 {
		return nil, fmt.Errorf("%w: expected singleton %s%v", ErrPyExpr, r.model, r.ids)
	}
	v := recs[0][name]
	if i, ok := v.(int32); ok {
		return int64(i), nil
	}
	return v, nil
}

// --- resolver ----------------------------------------------------------------

// Resolved is what Odoo returns for a domain: the domain with only stored
// fields (when it could be serialized) and the SQL of the ids, as a fallback.
type Resolved struct {
	Domain      Domain `json:"domain"`
	DomainError string `json:"domain_error"`
	SQL         string `json:"sql"`
}

// Resolver asks Odoo to resolve what Go cannot translate.
type Resolver interface {
	Resolve(ctx context.Context, model string, domain Domain, c Context, withAccess bool) (*Resolved, error)
}

// HTTPResolver calls the /go_orm/resolve endpoint of the go_orm addon.
type HTTPResolver struct {
	URL    string // e.g. http://localhost:8079
	Token  string
	Client *http.Client
}

func (h *HTTPResolver) Resolve(ctx context.Context, model string, domain Domain, c Context, withAccess bool) (*Resolved, error) {
	if domain == nil {
		domain = Domain{}
	}
	body, err := json.Marshal(map[string]any{
		"model": model, "domain": domain, "with_access": withAccess,
		"context": map[string]any{
			"uid": c.UID, "company_ids": c.companyIDs(), "lang": c.lang(), "active_test": c.activeTest(),
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(h.URL, "/")+"/go_orm/resolve", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.Token)
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("resolve: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		Resolved
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("resolve: HTTP %d: %w", resp.StatusCode, err)
	}
	if out.Error != "" {
		if strings.HasPrefix(out.Error, "AccessError") {
			return nil, fmt.Errorf("%w: %s", ErrAccessDenied, out.Error)
		}
		return nil, fmt.Errorf("resolve: %s", out.Error)
	}
	return &out.Resolved, nil
}
