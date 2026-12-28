package flow

import (
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

func (b *binder) aggregate(x *sql.Call) (Expr, error) {
	if b.inner == nil || b.aggs == nil {
		return Expr{}, errAt(x.Pos, sql.CodeGrouping, "aggregate function %s is not allowed here", x.Name)
	}
	a := Agg{Fn: x.Name, Distinct: x.Distinct, Out: value.Int8}
	if x.Star != (len(x.Args) == 0) || len(x.Args) > 1 || x.Star && x.Name != "count" {
		return Expr{}, errAt(x.Pos, sql.CodeNoFunction, "%s takes exactly one argument", x.Name)
	}
	if x.Distinct && x.Name != "count" {
		if x.Name != "min" && x.Name != "max" {
			return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "%s(DISTINCT ...) is not supported", x.Name)
		}
		a.Distinct = false
	}
	if !x.Star {
		arg, err := b.inner.bind(x.Args[0])
		if err != nil {
			return arg, err
		}
		if arg, err = settle(arg, value.TextType); err != nil {
			return arg, err
		}
		a.Arg = arg
		switch x.Name {
		case "min", "max":
			if arg.Type.Kind == value.Bool {
				return arg, errAt(x.Pos, sql.CodeNoFunction, "%s(%s) does not exist", x.Name, arg.Type)
			}
			a.Out = arg.Type
		case "sum", "avg":
			if !numeric(arg) {
				return arg, errAt(x.Pos, sql.CodeNoFunction, "%s(%s) does not exist", x.Name, arg.Type)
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
				a.Out = arg.Type
			}
		}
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
	case "lower", "upper", "length":
		if len(args) != 1 {
			return Expr{}, unknown
		}
		a, err := settle(args[0], value.TextType)
		if err != nil || a.Type.Kind != value.Text {
			return Expr{}, unknown
		}
		t := value.TextType
		if x.Name == "length" {
			t = value.Int4
		}
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			switch x.Name {
			case "lower":
				return value.OfText(strings.ToLower(v[0].S)), nil
			case "upper":
				return value.OfText(strings.ToUpper(v[0].S)), nil
			}
			return value.OfInt(int64(utf8.RuneCountInString(v[0].S))), nil
		}, a), nil
	case "abs":
		if len(args) != 1 || !numeric(args[0]) {
			return Expr{}, unknown
		}
		t := args[0].Type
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
	case "round", "floor", "ceil", "ceiling":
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
	if len(args) == 0 || len(args) > 2 || !numeric(args[0]) || len(args) == 2 && x.Name != "round" {
		return Expr{}, unknown
	}
	to := 0
	if len(args) == 2 {
		lit, ok := x.Args[1].(*sql.Literal)
		if !ok || lit.Value.Kind != value.Int || lit.Value.I < 0 || lit.Value.I > 100 {
			return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "the second argument of round must be a constant from 0 to 100")
		}
		to = int(lit.Value.I)
	}
	from := args[0].Type.Mod * b2i(args[0].Type.Kind == value.Numeric)
	a, err := cast(args[0], value.Decimal(from))
	if err != nil {
		return a, err
	}
	return strict(value.Decimal(to), text, func(v []value.Value) (value.Value, error) {
		if x.Name == "round" {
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
	if _, ok := part(name, time.Unix(0, 0).UTC()); !ok {
		return at, errAt(x.Pos, sql.CodeUnsupported, "extract field %q is not supported", name)
	}
	return strict(value.Decimal(0), text, func(v []value.Value) (value.Value, error) {
		n, _ := part(name, time.UnixMicro(v[0].I).UTC())
		return value.OfBig(big.NewInt(int64(n))), nil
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

func part(field string, t time.Time) (int, bool) {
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
	case "month":
		return int(t.Month()), true
	case "quarter":
		return (int(t.Month()) + 2) / 3, true
	case "year":
		return t.Year(), true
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
