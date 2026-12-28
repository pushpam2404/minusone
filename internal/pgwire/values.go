package pgwire

import (
	"strings"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

const (
	oidBool        = 16
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidUnknown     = 705
	oidVarchar     = 1043
	oidTimestamptz = 1184
	oidNumeric     = 1700

	textFormat   = 0
	binaryFormat = 1
)

// wireType gives the OID, size and type modifier a column is described with.
func wireType(t value.Type) (oid, size, mod int) {
	switch t.Kind {
	case value.Bool:
		return oidBool, 1, -1
	case value.Int:
		if t.Mod == 4 {
			return oidInt4, 4, -1
		}
		return oidInt8, 8, -1
	case value.Numeric:
		if t.Prec == 0 {
			return oidNumeric, -1, -1
		}
		return oidNumeric, -1, (t.Prec<<16 | t.Mod) + 4
	case value.Time:
		return oidTimestamptz, 8, -1
	}
	return oidText, -1, -1
}

// formatOf applies the protocol's rule for format codes: none means text, one
// covers every column.
func formatOf(formats []int, i int) int {
	switch len(formats) {
	case 0:
		return textFormat
	case 1:
		return formats[0]
	}
	return formats[i]
}

// checkFormats makes sure formatOf can be used on every column.
func checkFormats(cols []flow.Column, formats []int) error {
	if cols != nil && len(formats) > 1 && len(formats) != len(cols) {
		return sql.Errorf("08P01", "%d result formats for %d columns", len(formats), len(cols))
	}
	return nil
}

func rowDescription(cols []flow.Column, formats []int) buffer {
	m := buffer{}.int16(len(cols))
	for i, c := range cols {
		oid, size, mod := wireType(c.Type)
		m = m.str(c.Name).int32(0).int16(0).int32(oid).int16(size).int32(mod).int16(formatOf(formats, i))
	}
	return m
}

func dataRow(cols []flow.Column, row value.Row, formats []int) buffer {
	m := buffer{}.int16(len(row))
	for i, v := range row {
		switch {
		case v.IsNull():
			m = m.int32(-1)
		case formatOf(formats, i) == textFormat || v.Kind == value.Text:
			text := value.Format(v, cols[i].Type)
			m = append(m.int32(len(text)), text...)
		default:
			b := binaryValue(v, cols[i].Type)
			m = append(m.int32(len(b)), b...)
		}
	}
	return m
}

// param turns a bound parameter into the untyped text the parser accepts.
func param(raw []byte, format, oid int) (value.Value, error) {
	if format == textFormat {
		return textParam(raw)
	}
	s, err := binaryText(raw, oid)
	if err != nil {
		return value.Value{}, err
	}
	return textParam([]byte(s))
}

func textParam(raw []byte) (value.Value, error) {
	s := string(raw)
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return value.Value{}, sql.Errorf("22021", "invalid byte sequence for encoding UTF8")
	}
	return value.OfText(s), nil
}
