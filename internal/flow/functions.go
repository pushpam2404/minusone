package flow

import (
	"math/big"
	"strings"
	"time"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

func (b *binder) aggregate(x *sql.Call) (Expr, error) {
	if b.inner == nil || b.aggs == nil {
		return Expr{}, errAt(x.Pos, sql.CodeGrouping, "aggregate function %s is not allowed here", x.Name)
	}
	args, err := b.inner.bindAll(x.Args...)
	if err != nil {
		return Expr{}, err
	}
	a, err := newAgg(x, args)
	if err != nil {
		return Expr{}, err
	}
	i, ok := b.args[a.text()]
	if !ok && len(*b.aggs) == maxAggs {
		return Expr{}, errAt(x.Pos, "54011", "a query can have at most %d aggregates", maxAggs)
	}
	if !ok {
		i = len(*b.aggs)
		b.args[a.text()] = i
		*b.aggs = append(*b.aggs, a)
	}
	e := columnExpr(len(b.groups)+i, scopeColumn{name: a.text(), typ: a.Out})
	return e, nil
}

// newAgg checks an aggregate call and settles its types.
func newAgg(x *sql.Call, args []Expr) (Agg, error) {
	a := Agg{Fn: x.Name, Distinct: x.Distinct && x.Name != "min" && x.Name != "max", Out: value.Int8}
	if x.Star != (len(args) == 0) || len(args) > 1 || x.Star && x.Name != "count" {
		return a, errAt(x.Pos, sql.CodeNoFunction, "%s takes exactly one argument", x.Name)
	}
	if x.Star {
		return a, nil
	}
	arg, err := settle(args[0], value.TextType)
	if err != nil {
		return a, err
	}
	a.Arg = arg
	wrong := errAt(x.Pos, sql.CodeNoFunction, "%s(%s) does not exist", x.Name, arg.Type)
	switch x.Name {
	case "min", "max":
		if arg.Type.Kind == value.Bool {
			return a, wrong
		}
		a.Out = arg.Type
	case "sum", "avg":
		if !numeric(arg) {
			return a, wrong
		}
		switch {
		case x.Name == "avg":
			a.Out = value.Decimal(divScale)
			if arg.Type.Kind == value.Numeric {
				a.Out.Mod = max(divScale, arg.Type.Mod)
			}
		case arg.Type == value.Int8:
			a.Out = value.Decimal(0)
		case arg.Type.Kind == value.Numeric:
			a.Out = value.Decimal(arg.Type.Mod)
		}
	}
	return a, nil
}

func (b *binder) call(x *sql.Call) (Expr, error) {
	args, err := b.bindAll(x.Args...)
	if err != nil {
		return Expr{}, err
	}
	kinds := make([]string, len(args))
	for i, a := range args {
		kinds[i] = a.Type.String()
	}
	unknown := errAt(x.Pos, sql.CodeNoFunction, "function %s(%s) does not exist", x.Name, strings.Join(kinds, ", "))
	if x.Star || x.Distinct {
		return Expr{}, unknown
	}
	text := call(x.Name, args...)
	if f, ok := textFunctions[x.Name]; ok {
		return textCall(f, args, text, unknown)
	}
	switch x.Name {
	case "coalesce", "greatest", "least":
		if len(args) == 0 {
			return Expr{}, unknown
		}
		args, t, err := unify(x.Name, args)
		if err != nil {
			return Expr{}, err
		}
		if x.Name == "coalesce" {
			return coalesce(t, text, args), nil
		}
		want := 1 - 2*b2i(x.Name == "least")
		return derive(t, text, func(v []value.Value) (value.Value, error) {
			var best value.Value
			for _, o := range v {
				if !o.IsNull() && (best.IsNull() || value.Compare(o, best) == want) {
					best = o
				}
			}
			return best, nil
		}, args...), nil
	case "nullif":
		if len(args) != 2 {
			return Expr{}, unknown
		}
		eq, err := comparison("=", args[0], args[1])
		if err != nil {
			return Expr{}, err
		}
		a, err := settle(args[0], value.TextType)
		return derive(a.Type, text, func(v []value.Value) (value.Value, error) {
			if v[0].True() {
				return value.Value{}, nil
			}
			return v[1], nil
		}, eq, a), err
	case "concat":
		if len(args) == 0 {
			return Expr{}, unknown
		}
		return concat(args, text)
	case "sign":
		if len(args) != 1 || !numeric(args[0]) {
			return Expr{}, unknown
		}
		return sign(args[0], text), nil
	case "mod":
		if len(args) != 2 {
			return Expr{}, unknown
		}
		return arithmetic("%", args[0], args[1])
	case "now":
		if len(args) == 1 {
			return args[0], nil
		}
		fallthrough
	case "random", "clock_timestamp", "statement_timestamp", "transaction_timestamp":
		return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "%s() is not supported: a view must depend on its tables alone, so send the value from the client", x.Name)
	case "+ interval":
		return addInterval(args, text, unknown)
	case "abs":
		if len(args) != 1 || !numeric(args[0]) {
			return Expr{}, unknown
		}
		t := args[0].Type
		t.Prec = 0
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			if t.Kind == value.Numeric {
				return value.OfBig(new(big.Int).Abs(v[0].N)), nil
			}
			if n := v[0].I; n < 0 {
				if n == -1<<63 || !fits(-n, t) {
					return v[0], outOfRange(t)
				}
				return value.OfInt(-n), nil
			}
			return v[0], nil
		}, args[0]), nil
	case "round", "trunc", "floor", "ceil", "ceiling":
		return rounding(x, args, text, unknown)
	case "date_trunc", "extract":
		if len(args) != 2 {
			return Expr{}, unknown
		}
		return b.timePart(x, args, text)
	}
	return Expr{}, unknown
}

func coalesce(t value.Type, text string, args []Expr) Expr {
	e := Expr{Type: t, Text: text}
	for _, a := range args {
		e.refs = append(e.refs, a.refs...)
	}
	e.Eval = func(r value.Row) (value.Value, error) {
		for _, a := range args {
			if v, err := a.Eval(r); err != nil || !v.IsNull() {
				return v, err
			}
		}
		return value.Value{}, nil
	}
	return e
}

func rounding(x *sql.Call, args []Expr, text string, unknown error) (Expr, error) {
	if len(args) == 0 || len(args) > 2 || !numeric(args[0]) || len(args) == 2 && x.Name != "round" && x.Name != "trunc" {
		return Expr{}, unknown
	}
	to := 0
	if len(args) == 2 {
		lit, ok := x.Args[1].(*sql.Literal)
		if !ok || lit.Value.Kind != value.Int || lit.Value.I < 0 || lit.Value.I > 100 {
			return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "the second argument of %s must be a constant from 0 to 100", x.Name)
		}
		to = int(lit.Value.I)
	}
	from := args[0].Type.Mod * b2i(args[0].Type.Kind == value.Numeric)
	a, err := cast(args[0], value.Decimal(from))
	if err != nil {
		return a, err
	}
	return strict(value.Decimal(to), text, func(v []value.Value) (value.Value, error) {
		if x.Name == "trunc" && to < from {
			return value.OfBig(new(big.Int).Quo(v[0].N, value.Pow10(from-to))), nil
		}
		if x.Name == "round" || x.Name == "trunc" {
			return value.OfBig(value.Rescale(v[0].N, from, to)), nil
		}
		q, m := new(big.Int).DivMod(v[0].N, value.Pow10(from), new(big.Int))
		if x.Name != "floor" && m.Sign() != 0 {
			q.Add(q, big.NewInt(1))
		}
		return value.OfBig(q), nil
	}, a), nil
}

func (b *binder) timePart(x *sql.Call, args []Expr, text string) (Expr, error) {
	unit, ok := x.Args[0].(*sql.Literal)
	if !ok || unit.Value.Kind != value.Text {
		return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "the unit of %s must be a constant", x.Name)
	}
	at, err := settle(args[1], value.TimeType)
	if err != nil {
		return at, err
	}
	if at.Type.Kind != value.Time {
		return at, errAt(x.Pos, sql.CodeNoFunction, "%s needs a timestamptz, got %s", x.Name, at.Type)
	}
	name := strings.ToLower(unit.Value.S)
	if x.Name == "date_trunc" {
		if _, ok := truncate(name, time.Unix(0, 0).UTC()); !ok {
			return at, errAt(x.Pos, sql.CodeUnsupported, "date_trunc unit %q is not supported", name)
		}
		return strict(value.TimeType, text, func(v []value.Value) (value.Value, error) {
			t, _ := truncate(name, time.UnixMicro(v[0].I).UTC())
			return value.OfTime(t.UnixMicro()), nil
		}, at), nil
	}
	_, scale, ok := part(name, time.Unix(0, 0).UTC())
	if !ok {
		return at, errAt(x.Pos, sql.CodeUnsupported, "extract field %q is not supported", name)
	}
	return strict(value.Decimal(scale), text, func(v []value.Value) (value.Value, error) {
		n, _, _ := part(name, time.UnixMicro(v[0].I).UTC())
		return value.OfBig(big.NewInt(n)), nil
	}, at), nil
}

func truncate(unit string, t time.Time) (time.Time, bool) {
	y, m, d := t.Date()
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	switch unit {
	case "second":
		return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, time.UTC), true
	case "minute":
		return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, time.UTC), true
	case "hour":
		return time.Date(y, m, d, t.Hour(), 0, 0, 0, time.UTC), true
	case "day":
		return day(y, m, d), true
	case "week":
		return day(y, m, d-(int(t.Weekday())+6)%7), true
	case "month":
		return day(y, m, 1), true
	case "quarter":
		return day(y, m-(m-1)%3, 1), true
	case "year":
		return day(y, 1, 1), true
	}
	return t, false
}

// part returns a field of t as a decimal: digits and how many follow the point.
func part(field string, t time.Time) (n int64, scale int, ok bool) {
	micros := int64(t.Second())*1e6 + int64(t.Nanosecond()/1000)
	switch field {
	case "microseconds":
		return micros, 0, true
	case "milliseconds":
		return micros, 3, true
	case "second":
		return micros, 6, true
	case "epoch":
		return t.UnixMicro(), 6, true
	}
	whole, ok := wholePart(field, t)
	return int64(whole), 0, ok
}

func wholePart(field string, t time.Time) (int, bool) {
	switch field {
	case "minute":
		return t.Minute(), true
	case "hour":
		return t.Hour(), true
	case "day":
		return t.Day(), true
	case "dow":
		return int(t.Weekday()), true
	case "isodow":
		return (int(t.Weekday())+6)%7 + 1, true
	case "doy":
		return t.YearDay(), true
	case "week":
		_, week := t.ISOWeek()
		return week, true
	case "isoyear":
		year, _ := t.ISOWeek()
		return year, true
	case "month":
		return int(t.Month()), true
	case "quarter":
		return (int(t.Month()) + 2) / 3, true
	case "year":
		return t.Year(), true
	case "decade":
		return t.Year() / 10, true
	case "century":
		return (t.Year() + 99) / 100, true
	}
	return 0, false
}

// Constant evaluates an expression without columns and casts it to t.
func Constant(x sql.Expr, t value.Type) (value.Value, error) {
	e, err := (&binder{}).bind(x)
	if err == nil {
		e, err = cast(e, t)
	}
	if err != nil {
		return value.Value{}, err
	}
	return e.Eval(nil)
}
