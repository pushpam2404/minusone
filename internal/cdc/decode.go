package cdc

import (
	"bytes"
	"encoding/binary"
	"errors"
)

var errMalformed = errors.New("malformed message from postgres")

// decoder reads protocol fields. A short message sets bad and yields zeros.
type decoder struct {
	b   []byte
	bad bool
}

func (d *decoder) take(n int) []byte {
	if n < 0 || n > len(d.b) {
		d.bad, d.b = true, nil
		return make([]byte, min(max(n, 0), 8))
	}
	out := d.b[:n]
	d.b = d.b[n:]
	return out
}

func (d *decoder) byte() byte     { return d.take(1)[0] }
func (d *decoder) uint16() uint16 { return binary.BigEndian.Uint16(d.take(2)) }
func (d *decoder) uint32() uint32 { return binary.BigEndian.Uint32(d.take(4)) }
func (d *decoder) uint64() uint64 { return binary.BigEndian.Uint64(d.take(8)) }

func (d *decoder) string() string {
	i := bytes.IndexByte(d.b, 0)
	if i < 0 {
		d.bad, d.b = true, nil
		return ""
	}
	s := string(d.b[:i])
	d.b = d.b[i+1:]
	return s
}

// field is one column of a pgoutput tuple: 'n' null, 'u' unchanged, 't' text.
type field struct {
	kind byte
	text string
}

func (d *decoder) tuple() []field {
	out := make([]field, d.uint16())
	for i := range out {
		out[i].kind = d.byte()
		if out[i].kind == 't' {
			out[i].text = string(d.take(int(d.uint32())))
		}
	}
	return out
}
