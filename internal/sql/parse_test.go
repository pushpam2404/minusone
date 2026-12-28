package sql

import (
	"strings"
	"testing"
)

func TestChainLimit(t *testing.T) {
	for _, link := range []string{"+1", "*1", "||1", " and 1", " or 1", "::int", " is null"} {
		if _, err := Parse("select 1" + strings.Repeat(link, maxChain)); err != nil {
			t.Errorf("%d of %q: %v", maxChain, link, err)
		}
		if _, err := Parse("select 1" + strings.Repeat(link, 200_000)); err == nil {
			t.Errorf("200000 of %q parsed", link)
		}
	}
}
