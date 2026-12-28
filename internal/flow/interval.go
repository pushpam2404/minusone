package flow

import (
	"time"

	"github.com/pushpam2404/minusone/internal/value"
)

// addInterval is a time plus a number of months and of microseconds.
func addInterval(args []Expr, text string, unknown error) (Expr, error) {
	at, err := settle(args[0], value.TimeType)
	if err != nil {
		return at, err
	}
	if at.Type.Kind != value.Time {
		return at, unknown
	}
	return strict(value.TimeType, text, func(v []value.Value) (value.Value, error) {
		t := time.UnixMicro(v[0].I).UTC()
		if months := int(v[1].I); months != 0 {
			day := t.Day()
			t = t.AddDate(0, months, 1-day)
			// The 31st plus a month is the last day of a shorter month.
			last := t.AddDate(0, 1, -t.Day()).Day()
			t = t.AddDate(0, 0, min(day, last)-1)
		}
		out := t.UnixMicro() + v[2].I
		if y := time.UnixMicro(out).UTC().Year(); y < 1 || y > 9999 {
			return value.Value{}, outOfRange(value.TimeType)
		}
		return value.OfTime(out), nil
	}, at, args[1], args[2]), nil
}
