package sql

import (
	"strconv"
	"strings"
	"time"

	"github.com/pushpam2404/minusone/internal/value"
)

// now is the moment the statement was read. A view gets a bare call, which the
// planner refuses: its result could not stay right without any change to a table.
func (p *parser) now() Expr {
	if p.kept {
		return &Call{Name: "now"}
	}
	return &Call{Name: "now", Args: []Expr{&Literal{Value: value.OfTime(p.clock), Type: value.TimeType}}}
}

// interval reads the text after INTERVAL and adds it to x.
func (p *parser) interval(x Expr, minus bool) Expr {
	t := p.next()
	if t.kind != tString {
		p.i--
		p.unexpected()
	}
	months, micros, ok := parseInterval(t.text)
	if !ok {
		panic(syntax(t.pos, "invalid interval %q, write it like '1 day 2 hours'", t.text))
	}
	if minus {
		months, micros = -months, -micros
	}
	number := func(n int64) Expr { return &Literal{Value: value.OfInt(n), Type: value.Int8} }
	return &Call{Name: "+ interval", Args: []Expr{x, number(months), number(micros)}, Pos: t.pos + 1}
}

var intervalUnits = map[string]struct{ months, micros int64 }{
	"year": {months: 12}, "month": {months: 1}, "mon": {months: 1},
	"week": {micros: 7 * 24 * time.Hour.Microseconds()}, "day": {micros: 24 * time.Hour.Microseconds()},
	"hour": {micros: time.Hour.Microseconds()}, "minute": {micros: time.Minute.Microseconds()}, "min": {micros: time.Minute.Microseconds()},
	"second": {micros: time.Second.Microseconds()}, "sec": {micros: time.Second.Microseconds()},
	"millisecond": {micros: 1000}, "microsecond": {micros: 1},
}

// parseInterval reads '1 month 2 days' and '1 day 02:30:00'. A day is 24 hours:
// time is always UTC here.
func parseInterval(s string) (months, micros int64, ok bool) {
	const most = 1 << 31 // of any unit, so that sums stay far from overflow
	words := strings.Fields(strings.ToLower(s))
	for i := 0; i < len(words); i++ {
		if strings.Contains(words[i], ":") {
			d, ok := clockTime(words[i])
			if !ok || i != len(words)-1 {
				return 0, 0, false
			}
			micros += d
			break
		}
		n, err := strconv.ParseInt(words[i], 10, 64)
		if i++; err != nil || n > most || n < -most || i == len(words) {
			return 0, 0, false
		}
		unit, known := intervalUnits[strings.TrimSuffix(words[i], "s")]
		if !known || unit.micros != 0 && max(n, -n) > 1<<61/unit.micros/8 {
			return 0, 0, false
		}
		months += n * unit.months
		micros += n * unit.micros
	}
	return months, micros, len(words) > 0 && len(words) <= 16
}

func clockTime(s string) (micros int64, ok bool) {
	sign := int64(1)
	if rest, minus := strings.CutPrefix(s, "-"); minus {
		s, sign = rest, -1
	}
	for _, layout := range []string{"15:04:05.999999", "15:04"} {
		if t, err := time.Parse(layout, s); err == nil {
			midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			return sign * t.Sub(midnight).Microseconds(), true
		}
	}
	return 0, false
}
