package orm

// A small evaluator of Python expressions, enough for the domains stored in
// ir.access (the same idea as Odoo's web/static/src/core/py_js). Anything it
// does not know is an error, so access checks fail closed.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var ErrPyExpr = errors.New("python expression")

// --- tokenizer ---------------------------------------------------------------

type pyTokKind int

const (
	tkEOF pyTokKind = iota
	tkNum
	tkStr
	tkName
	tkOp
)

type pyTok struct {
	kind pyTokKind
	text string
	val  any
}

func pyTokenize(src string) ([]pyTok, error) {
	var toks []pyTok
	r := []rune(src)
	i := 0
	for i < len(r) {
		c := r[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '#':
			for i < len(r) && r[i] != '\n' {
				i++
			}
		case unicode.IsDigit(c) || (c == '.' && i+1 < len(r) && unicode.IsDigit(r[i+1])):
			j := i
			for j < len(r) && (unicode.IsDigit(r[j]) || r[j] == '.' || r[j] == '_' || r[j] == 'e' || r[j] == 'E') {
				j++
			}
			text := strings.ReplaceAll(string(r[i:j]), "_", "")
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				toks = append(toks, pyTok{tkNum, text, n})
			} else if f, err := strconv.ParseFloat(text, 64); err == nil {
				toks = append(toks, pyTok{tkNum, text, f})
			} else {
				return nil, fmt.Errorf("%w: bad number %q", ErrPyExpr, text)
			}
			i = j
		case c == '\'' || c == '"':
			s, n, err := pyReadString(r[i:])
			if err != nil {
				return nil, err
			}
			toks = append(toks, pyTok{tkStr, string(r[i : i+n]), s})
			i += n
		case c == '_' || unicode.IsLetter(c):
			j := i
			for j < len(r) && (r[j] == '_' || unicode.IsLetter(r[j]) || unicode.IsDigit(r[j])) {
				j++
			}
			toks = append(toks, pyTok{tkName, string(r[i:j]), nil})
			i = j
		default:
			two := ""
			if i+1 < len(r) {
				two = string(r[i : i+2])
			}
			switch two {
			case "==", "!=", "<=", ">=", "//", "**":
				toks = append(toks, pyTok{tkOp, two, nil})
				i += 2
				continue
			}
			if strings.ContainsRune("()[]{},:.+-*/%<>", c) {
				toks = append(toks, pyTok{tkOp, string(c), nil})
				i++
				continue
			}
			return nil, fmt.Errorf("%w: unexpected character %q", ErrPyExpr, c)
		}
	}
	return append(toks, pyTok{kind: tkEOF}), nil
}

func pyReadString(r []rune) (string, int, error) {
	q := r[0]
	triple := len(r) >= 3 && r[1] == q && r[2] == q
	start := 1
	if triple {
		start = 3
	}
	var b strings.Builder
	for i := start; i < len(r); i++ {
		c := r[i]
		if c == '\\' && i+1 < len(r) {
			i++
			switch r[i] {
			case 'n':
				b.WriteRune('\n')
			case 't':
				b.WriteRune('\t')
			default:
				b.WriteRune(r[i])
			}
			continue
		}
		if c == q {
			if !triple {
				return b.String(), i + 1, nil
			}
			if i+2 < len(r) && r[i+1] == q && r[i+2] == q {
				return b.String(), i + 3, nil
			}
		}
		b.WriteRune(c)
	}
	return "", 0, fmt.Errorf("%w: unterminated string", ErrPyExpr)
}

// --- parser ------------------------------------------------------------------

type pyNode interface{}

type (
	pyConst struct{ v any }
	pyName  struct{ name string }
	pyList  struct {
		items []pyNode
		tuple bool
	}
	pyDict struct{ keys, values []pyNode }
	pyAttr struct {
		obj  pyNode
		name string
	}
	pyIndex struct{ obj, index pyNode }
	pyCall  struct {
		fn   pyNode
		args []pyNode
	}
	pyUnary struct {
		op string
		x  pyNode
	}
	pyBinary struct {
		op   string
		a, b pyNode
	}
	pyIf struct{ cond, a, b pyNode }
)

type pyParser struct {
	toks []pyTok
	pos  int
}

func ParsePyExpr(src string) (pyNode, error) {
	toks, err := pyTokenize(src)
	if err != nil {
		return nil, err
	}
	p := &pyParser{toks: toks}
	n, err := p.expr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tkEOF {
		return nil, fmt.Errorf("%w: unexpected %q", ErrPyExpr, p.peek().text)
	}
	return n, nil
}

func (p *pyParser) peek() pyTok { return p.toks[p.pos] }
func (p *pyParser) next() pyTok { t := p.toks[p.pos]; p.pos++; return t }

func (p *pyParser) is(texts ...string) bool {
	t := p.peek()
	if t.kind != tkOp && t.kind != tkName {
		return false
	}
	for _, s := range texts {
		if t.text == s {
			return true
		}
	}
	return false
}

func (p *pyParser) expect(text string) error {
	if !p.is(text) {
		return fmt.Errorf("%w: expected %q, got %q", ErrPyExpr, text, p.peek().text)
	}
	p.pos++
	return nil
}

// expr: or_expr ['if' or_expr 'else' expr]
func (p *pyParser) expr() (pyNode, error) {
	a, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.is("if") {
		p.next()
		cond, err := p.or()
		if err != nil {
			return nil, err
		}
		if err := p.expect("else"); err != nil {
			return nil, err
		}
		b, err := p.expr()
		if err != nil {
			return nil, err
		}
		return pyIf{cond, a, b}, nil
	}
	return a, nil
}

func (p *pyParser) or() (pyNode, error) {
	a, err := p.and()
	for err == nil && p.is("or") {
		p.next()
		var b pyNode
		if b, err = p.and(); err == nil {
			a = pyBinary{"or", a, b}
		}
	}
	return a, err
}

func (p *pyParser) and() (pyNode, error) {
	a, err := p.not()
	for err == nil && p.is("and") {
		p.next()
		var b pyNode
		if b, err = p.not(); err == nil {
			a = pyBinary{"and", a, b}
		}
	}
	return a, err
}

func (p *pyParser) not() (pyNode, error) {
	if p.is("not") {
		p.next()
		x, err := p.not()
		return pyUnary{"not", x}, err
	}
	return p.comparison()
}

func (p *pyParser) comparison() (pyNode, error) {
	a, err := p.arith()
	if err != nil {
		return nil, err
	}
	for {
		var op string
		switch {
		case p.is("==", "!=", "<", ">", "<=", ">=", "in"):
			op = p.next().text
		case p.is("not") && p.toks[p.pos+1].text == "in":
			p.pos += 2
			op = "not in"
		case p.is("is"):
			p.next()
			op = "is"
			if p.is("not") {
				p.next()
				op = "is not"
			}
		default:
			return a, nil
		}
		b, err := p.arith()
		if err != nil {
			return nil, err
		}
		a = pyBinary{op, a, b}
	}
}

func (p *pyParser) arith() (pyNode, error) {
	a, err := p.term()
	for err == nil && p.is("+", "-") {
		op := p.next().text
		var b pyNode
		if b, err = p.term(); err == nil {
			a = pyBinary{op, a, b}
		}
	}
	return a, err
}

func (p *pyParser) term() (pyNode, error) {
	a, err := p.unary()
	for err == nil && p.is("*", "/", "//", "%") {
		op := p.next().text
		var b pyNode
		if b, err = p.unary(); err == nil {
			a = pyBinary{op, a, b}
		}
	}
	return a, err
}

func (p *pyParser) unary() (pyNode, error) {
	if p.is("-", "+") {
		op := p.next().text
		x, err := p.unary()
		return pyUnary{op, x}, err
	}
	return p.postfix()
}

func (p *pyParser) postfix() (pyNode, error) {
	x, err := p.atom()
	if err != nil {
		return nil, err
	}
	for {
		switch {
		case p.is("."):
			p.next()
			t := p.next()
			if t.kind != tkName {
				return nil, fmt.Errorf("%w: bad attribute %q", ErrPyExpr, t.text)
			}
			x = pyAttr{x, t.text}
		case p.is("["):
			p.next()
			idx, err := p.expr()
			if err != nil {
				return nil, err
			}
			if err := p.expect("]"); err != nil {
				return nil, err
			}
			x = pyIndex{x, idx}
		case p.is("("):
			p.next()
			args, _, err := p.items(")")
			if err != nil {
				return nil, err
			}
			x = pyCall{x, args}
		default:
			return x, nil
		}
	}
}

// items parses "a, b, c<close>" and reports whether a trailing comma was seen.
func (p *pyParser) items(close string) ([]pyNode, bool, error) {
	var out []pyNode
	comma := false
	for !p.is(close) {
		n, err := p.expr()
		if err != nil {
			return nil, false, err
		}
		out = append(out, n)
		comma = false
		if p.is(",") {
			p.next()
			comma = true
			continue
		}
		break
	}
	return out, comma, p.expect(close)
}

func (p *pyParser) atom() (pyNode, error) {
	t := p.next()
	switch t.kind {
	case tkNum, tkStr:
		return pyConst{t.val}, nil
	case tkName:
		switch t.text {
		case "True":
			return pyConst{true}, nil
		case "False":
			return pyConst{false}, nil
		case "None":
			return pyConst{nil}, nil
		}
		return pyName{t.text}, nil
	case tkOp:
		switch t.text {
		case "(":
			items, comma, err := p.items(")")
			if err != nil {
				return nil, err
			}
			if len(items) == 1 && !comma {
				return items[0], nil
			}
			return pyList{items, true}, nil
		case "[":
			items, _, err := p.items("]")
			return pyList{items, false}, err
		case "{":
			d := pyDict{}
			for !p.is("}") {
				k, err := p.expr()
				if err != nil {
					return nil, err
				}
				if err := p.expect(":"); err != nil {
					return nil, err
				}
				v, err := p.expr()
				if err != nil {
					return nil, err
				}
				d.keys, d.values = append(d.keys, k), append(d.values, v)
				if !p.is(",") {
					break
				}
				p.next()
			}
			return d, p.expect("}")
		}
	}
	return nil, fmt.Errorf("%w: unexpected %q", ErrPyExpr, t.text)
}

// --- evaluator ---------------------------------------------------------------

// PyObject is a value with attributes, e.g. a record.
type PyObject interface {
	PyAttr(ctx context.Context, name string) (any, error)
}

// PyFunc is a callable value.
type PyFunc func(ctx context.Context, args []any) (any, error)

// PyTuple is a Python tuple; Python lists are []any.
type PyTuple []any

// EvalPy evaluates a parsed expression with the given names.
func EvalPy(ctx context.Context, n pyNode, names map[string]any) (any, error) {
	e := &pyEval{ctx: ctx, names: names}
	return e.eval(n)
}

type pyEval struct {
	ctx   context.Context
	names map[string]any
}

func (e *pyEval) eval(n pyNode) (any, error) {
	switch x := n.(type) {
	case pyConst:
		return x.v, nil
	case pyName:
		v, ok := e.names[x.name]
		if !ok {
			return nil, fmt.Errorf("%w: unknown name %q", ErrPyExpr, x.name)
		}
		return v, nil
	case pyList:
		out := make([]any, len(x.items))
		for i, it := range x.items {
			v, err := e.eval(it)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		if x.tuple {
			return PyTuple(out), nil
		}
		return out, nil
	case pyDict:
		out := make(map[string]any, len(x.keys))
		for i := range x.keys {
			k, err := e.eval(x.keys[i])
			if err != nil {
				return nil, err
			}
			ks, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("%w: only string dict keys are supported", ErrPyExpr)
			}
			if out[ks], err = e.eval(x.values[i]); err != nil {
				return nil, err
			}
		}
		return out, nil
	case pyAttr:
		obj, err := e.eval(x.obj)
		if err != nil {
			return nil, err
		}
		o, ok := obj.(PyObject)
		if !ok {
			return nil, fmt.Errorf("%w: %T has no attribute %q", ErrPyExpr, obj, x.name)
		}
		return o.PyAttr(e.ctx, x.name)
	case pyIndex:
		obj, err := e.eval(x.obj)
		if err != nil {
			return nil, err
		}
		idx, err := e.eval(x.index)
		if err != nil {
			return nil, err
		}
		return pyGetItem(obj, idx)
	case pyCall:
		fn, err := e.eval(x.fn)
		if err != nil {
			return nil, err
		}
		f, ok := fn.(PyFunc)
		if !ok {
			return nil, fmt.Errorf("%w: %T is not callable", ErrPyExpr, fn)
		}
		args := make([]any, len(x.args))
		for i, a := range x.args {
			if args[i], err = e.eval(a); err != nil {
				return nil, err
			}
		}
		return f(e.ctx, args)
	case pyUnary:
		v, err := e.eval(x.x)
		if err != nil {
			return nil, err
		}
		switch x.op {
		case "not":
			return !pyTruth(v), nil
		case "+":
			return v, nil
		case "-":
			switch n := v.(type) {
			case int64:
				return -n, nil
			case float64:
				return -n, nil
			}
		}
		return nil, fmt.Errorf("%w: bad operand for unary %s", ErrPyExpr, x.op)
	case pyIf:
		c, err := e.eval(x.cond)
		if err != nil {
			return nil, err
		}
		if pyTruth(c) {
			return e.eval(x.a)
		}
		return e.eval(x.b)
	case pyBinary:
		a, err := e.eval(x.a)
		if err != nil {
			return nil, err
		}
		// short-circuit like Python: return the operand, not a bool
		if x.op == "and" && !pyTruth(a) || x.op == "or" && pyTruth(a) {
			return a, nil
		}
		b, err := e.eval(x.b)
		if err != nil {
			return nil, err
		}
		if x.op == "and" || x.op == "or" {
			return b, nil
		}
		return pyBinOp(x.op, a, b)
	}
	return nil, fmt.Errorf("%w: unexpected node %T", ErrPyExpr, n)
}

func pyTruth(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case PyTuple:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case interface{ Len() int }:
		return x.Len() > 0
	}
	return true
}

func pySeq(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case PyTuple:
		return x, true
	}
	return nil, false
}

func pyGetItem(obj, idx any) (any, error) {
	if seq, ok := pySeq(obj); ok {
		i, ok := idx.(int64)
		if !ok {
			return nil, fmt.Errorf("%w: index must be an integer", ErrPyExpr)
		}
		if i < 0 {
			i += int64(len(seq))
		}
		if i < 0 || i >= int64(len(seq)) {
			return nil, fmt.Errorf("%w: index out of range", ErrPyExpr)
		}
		return seq[i], nil
	}
	if d, ok := obj.(map[string]any); ok {
		k, _ := idx.(string)
		v, ok := d[k]
		if !ok {
			return nil, fmt.Errorf("%w: key %v not found", ErrPyExpr, idx)
		}
		return v, nil
	}
	return nil, fmt.Errorf("%w: %T is not subscriptable", ErrPyExpr, obj)
}

func pyEqual(a, b any) bool {
	if fa, ok := pyFloat(a); ok {
		if fb, ok := pyFloat(b); ok {
			return fa == fb
		}
	}
	sa, oka := pySeq(a)
	sb, okb := pySeq(b)
	if oka && okb {
		_, ta := a.(PyTuple)
		_, tb := b.(PyTuple)
		if ta != tb || len(sa) != len(sb) {
			return false
		}
		for i := range sa {
			if !pyEqual(sa[i], sb[i]) {
				return false
			}
		}
		return true
	}
	if oka || okb {
		return false
	}
	return a == b
}

// pyFloat returns numbers (and bools, as Python does) as float64.
func pyFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func pyBinOp(op string, a, b any) (any, error) {
	switch op {
	case "==":
		return pyEqual(a, b), nil
	case "!=":
		return !pyEqual(a, b), nil
	case "is":
		return a == nil && b == nil || pyEqual(a, b) && (a == nil || isBoolOrNil(a)), nil
	case "is not":
		r, _ := pyBinOp("is", a, b)
		return !r.(bool), nil
	case "in", "not in":
		var found bool
		switch c := b.(type) {
		case string:
			s, ok := a.(string)
			if !ok {
				return nil, fmt.Errorf("%w: 'in <string>' requires a string", ErrPyExpr)
			}
			found = strings.Contains(c, s)
		case map[string]any:
			s, _ := a.(string)
			_, found = c[s]
		default:
			seq, ok := pySeq(b)
			if !ok {
				return nil, fmt.Errorf("%w: argument of type %T is not iterable", ErrPyExpr, b)
			}
			for _, it := range seq {
				if pyEqual(a, it) {
					found = true
					break
				}
			}
		}
		return found == (op == "in"), nil
	case "+":
		if sa, ok := a.(string); ok {
			if sb, ok := b.(string); ok {
				return sa + sb, nil
			}
		}
		if la, ok := a.([]any); ok {
			if lb, ok := b.([]any); ok {
				return append(append([]any{}, la...), lb...), nil
			}
		}
		if ta, ok := a.(PyTuple); ok {
			if tb, ok := b.(PyTuple); ok {
				return append(append(PyTuple{}, ta...), tb...), nil
			}
		}
	}
	// numbers
	ia, aInt := a.(int64)
	ib, bInt := b.(int64)
	fa, okA := pyFloat(a)
	fb, okB := pyFloat(b)
	if okA && okB {
		switch op {
		case "<":
			return fa < fb, nil
		case ">":
			return fa > fb, nil
		case "<=":
			return fa <= fb, nil
		case ">=":
			return fa >= fb, nil
		case "+", "-", "*", "%", "//":
			if aInt && bInt {
				switch op {
				case "+":
					return ia + ib, nil
				case "-":
					return ia - ib, nil
				case "*":
					return ia * ib, nil
				}
				if ib == 0 {
					return nil, fmt.Errorf("%w: division by zero", ErrPyExpr)
				}
				q := ia / ib
				if (ia%ib != 0) && ((ia < 0) != (ib < 0)) {
					q-- // Python floors
				}
				if op == "//" {
					return q, nil
				}
				return ia - q*ib, nil
			}
			switch op {
			case "+":
				return fa + fb, nil
			case "-":
				return fa - fb, nil
			case "*":
				return fa * fb, nil
			}
		case "/":
			if fb == 0 {
				return nil, fmt.Errorf("%w: division by zero", ErrPyExpr)
			}
			return fa / fb, nil
		}
	}
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			switch op {
			case "<":
				return sa < sb, nil
			case ">":
				return sa > sb, nil
			case "<=":
				return sa <= sb, nil
			case ">=":
				return sa >= sb, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: unsupported operand types for %s: %T and %T", ErrPyExpr, op, a, b)
}

func isBoolOrNil(v any) bool {
	switch v.(type) {
	case nil, bool:
		return true
	}
	return false
}

// pyTimeModule implements the bits of Python's time module used in domains.
type pyTimeModule struct{ now func() time.Time }

func (t pyTimeModule) PyAttr(_ context.Context, name string) (any, error) {
	if name != "strftime" {
		return nil, fmt.Errorf("%w: time.%s is not supported", ErrPyExpr, name)
	}
	return PyFunc(func(_ context.Context, args []any) (any, error) {
		f, ok := args[0].(string)
		if len(args) != 1 || !ok {
			return nil, fmt.Errorf("%w: time.strftime expects a format", ErrPyExpr)
		}
		return pyStrftime(t.now(), f)
	}), nil
}

func pyStrftime(tm time.Time, f string) (string, error) {
	repl := map[byte]string{
		'Y': "2006", 'm': "01", 'd': "02", 'H': "15", 'M': "04", 'S': "05", 'y': "06", '%': "%",
	}
	var b strings.Builder
	for i := 0; i < len(f); i++ {
		if f[i] != '%' || i+1 == len(f) {
			b.WriteByte(f[i])
			continue
		}
		i++
		layout, ok := repl[f[i]]
		if !ok {
			return "", fmt.Errorf("%w: strftime %%%c is not supported", ErrPyExpr, f[i])
		}
		if f[i] == '%' {
			b.WriteString("%")
		} else {
			b.WriteString(tm.Format(layout))
		}
	}
	return b.String(), nil
}

// PyToDomain converts an evaluated expression into a Domain.
func PyToDomain(v any) (Domain, error) {
	seq, ok := pySeq(v)
	if !ok {
		return nil, fmt.Errorf("%w: a domain must be a list, got %T", ErrPyExpr, v)
	}
	d := make(Domain, 0, len(seq))
	for _, item := range seq {
		switch x := item.(type) {
		case string:
			d = append(d, x)
		default:
			leaf, ok := pySeq(x)
			if !ok || len(leaf) != 3 {
				return nil, fmt.Errorf("%w: bad domain item %v", ErrPyExpr, item)
			}
			val := leaf[2]
			if s, ok := pySeq(val); ok {
				val = []any(s)
			}
			d = append(d, []any{leaf[0], leaf[1], val})
		}
	}
	return d, nil
}
