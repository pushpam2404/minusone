package cdc

import (
	"fmt"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

type column struct{ table, name string }

// parse reads one value from Postgres. NaN and the infinities have no form in
// the engine, so they load as NULL where upstream allows NULL.
func (f *follower) parse(table, name string, typ value.Type, s string) (value.Value, error) {
	at := column{table, name}
	if f.up.padded[at] {
		s = strings.TrimRight(s, " ")
	}
	v, err := value.Parse(s, typ)
	if err == nil {
		return v, nil
	}
	if !special(typ, s) {
		return v, fmt.Errorf("table %q, column %q: %w", table, name, err)
	}
	if f.up.required[at] {
		return v, fmt.Errorf("table %q, column %q: %s cannot be stored here and the column is NOT NULL", table, name, s)
	}
	if !f.warned[at] {
		f.warned[at] = true
		f.log("cdc: table %q, column %q: loading %s and other NaN or infinite values as NULL", table, name, s)
	}
	return value.Value{}, nil
}

func special(typ value.Type, s string) bool {
	switch typ.Kind {
	case value.Numeric:
		return s == "NaN" || strings.TrimPrefix(s, "-") == "Infinity"
	case value.Time:
		return strings.TrimPrefix(s, "-") == "infinity"
	}
	return false
}
