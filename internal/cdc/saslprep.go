package cdc

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// saslprep prepares a password the way Postgres did when it stored it. A password
// Postgres would not prepare is used as it is.
//
// Unicode NFKC, the normalisation step of RFC 4013, is not in the standard
// library, so a password that it would change (full width letters, ligatures,
// decomposed accents) does not authenticate.
func saslprep(password string) string {
	if !utf8.ValidString(password) {
		return password
	}
	prohibited := false
	out := strings.Map(func(r rune) rune {
		switch {
		// RFC 3454 C.1.2: non-ASCII spaces.
		case r == 0xa0 || r == 0x1680 || r >= 0x2000 && r <= 0x200b || r == 0x202f || r == 0x205f || r == 0x3000:
			return ' '
		// RFC 3454 B.1: mapped to nothing.
		case r == 0xad || r == 0x34f || r == 0x1806 || r >= 0x180b && r <= 0x180d || r == 0x200c || r == 0x200d ||
			r == 0x2060 || r >= 0xfe00 && r <= 0xfe0f || r == 0xfeff:
			return -1
		}
		prohibited = prohibited || unicode.In(r, unicode.Cc, unicode.Co)
		return r
	}, password)
	if prohibited || out == "" {
		return password
	}
	return out
}
