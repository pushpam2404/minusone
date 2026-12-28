package sql

import "strings"

// Rename returns the expression src with its columns renamed. Where a column is
// written with its table, that becomes table.
func Rename(src, table string, column func(string) string) (string, error) {
	x, err := ParseExpr(src)
	if err != nil {
		return "", err
	}
	named := map[int]*Column{}
	var visit func(Expr)
	visit = func(x Expr) {
		if c, ok := x.(*Column); ok {
			named[c.Pos-1] = c
		}
		for _, child := range Children(x) {
			visit(child)
		}
	}
	visit(x)
	toks, err := lex(src)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	done := 0
	put := func(i int, name string) {
		t := toks[i]
		if t.text == name {
			return
		}
		sb.WriteString(src[done:t.pos] + quote(name))
		done = t.pos + len(strings.TrimSpace(src[t.pos:toks[i+1].pos]))
	}
	for i, t := range toks {
		c := named[t.pos]
		if c == nil || t.kind == tEOF {
			continue
		}
		if c.Table != "" {
			put(i, table)
			i += 2 // past the dot
		}
		put(i, column(c.Name))
	}
	return sb.String() + src[done:], nil
}

// quote writes a name so that it reads as one, with quotes only if it needs them.
func quote(name string) string {
	x, err := ParseExpr(name)
	if c, ok := x.(*Column); err == nil && ok && c.Table == "" && c.Name == name {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
