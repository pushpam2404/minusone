package engine

import (
	"strings"
	"testing"
)

// Each of these once differed from real Postgres; see internal/pgdiff.
// A key computed from a row must wait for the ON term that guards it. Postgres
// itself may fail here, depending on the plan it picks.
func TestGuardedJoinKey(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key, a int)")
	run(t, s, "insert into t values (1, 0), (2, 5)")
	if got := run(t, s, "select x.id, y.id from t x left join t y on x.a <> 0 and 10 / x.a = y.id"); got != "1 -\n2 2" {
		t.Error(got)
	}
}

func TestAgreesWithPostgres(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key, big bigint, s text, ok boolean)")
	run(t, s, "insert into t values (1, 5, 'Xy', true)")
	for q, want := range map[string]string{
		"select s || id + 1 from t":           "Xy2",
		"select id from t limit all":          "1",
		"select 1::boolean":                   "t",
		"select id in (1, 2) = ok from t":     "t",
		"select null as x union all select 1": "-\n1",
		"select id < 2 = ok from t":           "error",
		"select -3::text":                     "error",
		"select id || big from t":             "error",
		"select max(ok) from t":               "error",
	} {
		got := run(t, s, q)
		if want == "error" && !strings.Contains(strings.ToLower(got), "error") || want != "error" && got != want {
			t.Errorf("%s = %q, want %q", q, got, want)
		}
	}
}
