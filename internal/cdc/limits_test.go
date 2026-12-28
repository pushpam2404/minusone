package cdc

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLimits(t *testing.T) {
	s := startPostgres(t)
	s.exec(
		"SET password_encryption = 'md5'",
		"CREATE ROLE old LOGIN REPLICATION PASSWORD 'md5pass'",
		"SET password_encryption = 'scram-sha-256'",
		"CREATE ROLE uni LOGIN REPLICATION PASSWORD U&'p\\00A0w\\00ADd'",
		"CREATE ROLE nossl LOGIN REPLICATION PASSWORD 'pw'",
		"CREATE ROLE app LOGIN REPLICATION SUPERUSER PASSWORD 'pw'",
	)

	t.Run("login", func(t *testing.T) {
		other := t.TempDir()
		writeCert(t, other)
		good, bad := filepath.Join(s.data, "server.crt"), filepath.Join(other, "server.crt")
		for _, c := range []struct{ user, host, query, want string }{
			{"old:md5pass", "127.0.0.1", "", ""},
			{"old:wrong", "127.0.0.1", "", "28P01"},
			{"uni:p%C2%A0w%C2%ADd", "127.0.0.1", "", ""},
			{"nossl:pw", "127.0.0.1", "sslmode=prefer", ""},
			{"app:pw", "127.0.0.1", "sslmode=verify-full&sslrootcert=" + good, ""},
			{"app:pw", "127.0.0.1", "sslmode=verify-full&sslrootcert=" + bad, "certificate"},
			{"app:pw", "127.0.0.1", "sslmode=verify-full", "certificate"},
			{"app:pw", "127.0.0.1", "sslmode=require&sslrootcert=" + bad, "certificate"},
			{"app:pw", "localhost", "sslmode=verify-full&sslrootcert=" + good, "certificate"},
			{"app:pw", "localhost", "sslmode=verify-ca&sslrootcert=" + good, ""},
		} {
			d, err := parseURL("postgres://" + c.user + "@" + c.host + ":" + port + "/app?" + c.query)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := connect(context.Background(), d)
			if err == nil {
				conn.nc.Close()
			}
			if (c.want == "") != (err == nil) || err != nil && (!strings.Contains(err.Error(), c.want) || retryable(err)) {
				t.Errorf("%s %s %s: %v", c.user, c.host, c.query, err)
			}
		}
	})

	s.exec(
		"CREATE TABLE a (id int4 PRIMARY KEY, n numeric(8,2), at timestamptz, strict numeric(8,2) NOT NULL DEFAULT 0)",
		"CREATE TABLE b (id int4 PRIMARY KEY)",
		"INSERT INTO a (id, n, at) SELECT g, 'NaN', CASE g % 2 WHEN 0 THEN 'infinity'::timestamptz ELSE '-infinity' END FROM generate_series(1, 12000) g",
		"INSERT INTO b VALUES (1)",
		"CREATE PUBLICATION p FOR TABLE a, b",
	)
	cfg := Config{URL: "postgres://app:pw@127.0.0.1:" + port + "/app?sslmode=require", Publication: "p", Slot: "lim"}
	const origin = "postgres publication p"

	// Stop between the two tables, with the first one committed.
	dir := t.TempDir()
	e := open(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := Follow(ctx, e, cfg, func(format string, _ ...any) {
		if strings.HasPrefix(format, "cdc: copied") && ctx.Err() == nil {
			cancel()
			s.exec("SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE usename = 'app'")
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if pos, _ := e.Position(origin); pos != 0 {
		t.Fatal("a half copy has a position")
	}
	// The rows are there, but nobody may read half a table, not even through a view.
	d, err := e.Contents(owned(e, origin)["a"])
	if err != nil || len(d.Rows) != 12000 {
		t.Fatal("rows before the restart:", len(d.Rows), err)
	}
	if got := local(t, e, "CREATE MATERIALIZED VIEW half AS SELECT count(*) AS n FROM a"); got != nil {
		t.Fatal(got)
	}
	local(t, e, "CREATE TABLE mine (id int PRIMARY KEY); INSERT INTO mine VALUES (1)")
	for _, q := range []string{
		"SELECT count(*) FROM a", "SELECT * FROM half", "SELECT 1 FROM b",
		"INSERT INTO mine SELECT id + 1 FROM a", "DELETE FROM mine WHERE id IN (SELECT id FROM a)",
		"UPDATE mine SET id = (SELECT max(id) FROM a)",
	} {
		if got := local(t, e, q); !strings.Contains(got[0], "still being copied") {
			t.Fatal(q, got)
		}
	}
	if _, err := e.Subscribe("half"); err == nil || !strings.Contains(err.Error(), "still being copied") {
		t.Fatal("subscribed to half a table:", err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	s.exec("DELETE FROM a WHERE id <= 100", "UPDATE a SET strict = 1 WHERE id = 200", "INSERT INTO b VALUES (2)")

	e = open(t, dir)
	f := follow(t, e, cfg)
	same := func(step string) {
		t.Helper()
		// NaN and the infinities are NULL here.
		want := s.rows("SELECT id, nullif(n, 'NaN'), CASE WHEN isfinite(at) THEN at END, strict FROM a")
		b := s.rows("SELECT * FROM b")
		deadline := time.Now().Add(8 * time.Second)
		for !slices.Equal(local(t, e, "SELECT * FROM a"), want) || !slices.Equal(local(t, e, "SELECT * FROM b"), b) {
			if time.Now().After(deadline) {
				t.Fatal(step, local(t, e, "SELECT count(*) FROM a"), len(want))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	same("copy after restart")
	s.exec("INSERT INTO a VALUES (1, 'NaN', 'infinity', 2)", "UPDATE a SET n = 'NaN', strict = 3 WHERE id = 200",
		"INSERT INTO a VALUES (2, 1.5, '2026-01-02 00:00:00+00', 4)")
	same("streaming")
	if got := local(t, e, "SELECT * FROM half"); !slices.Equal(got, s.rows("SELECT count(*) FROM a")) {
		t.Fatal("view made during the copy:", got)
	}

	s.exec("INSERT INTO a (id, strict) VALUES (3, 'NaN')")
	if err := f.wait(); err == nil || !strings.Contains(err.Error(), "NOT NULL") {
		t.Fatal("NaN in a NOT NULL column:", err)
	}

	// The server takes a moment to notice that the follower hung up.
	s.exec("SELECT pg_terminate_backend(active_pid, 5000) FROM pg_replication_slots WHERE active",
		"SELECT pg_drop_replication_slot('lim')")
	err = follow(t, open(t, t.TempDir()), cfg).wait()
	if err == nil || !strings.Contains(err.Error(), "NOT NULL") {
		t.Fatal("NaN in a NOT NULL column during the copy:", err)
	}
	if left := s.rows("SELECT slot_name FROM pg_replication_slots"); len(left) != 0 {
		t.Fatal("slots left behind:", left)
	}
}

func TestTypes(t *testing.T) {
	s := startPostgres(t)
	row := "'ab', '{\"a\": 1}', '{\"b\": [2]}', '2026-02-03', '2026-02-03 04:05:06.5', 'low')"
	s.exec(
		"CREATE TYPE level AS ENUM ('low', 'high')",
		"CREATE TABLE kinds (id uuid PRIMARY KEY, c char(5), j json, b jsonb, d date, at timestamp, l level, f float8)",
		"INSERT INTO kinds VALUES ('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', "+row,
		"CREATE PUBLICATION k FOR TABLE kinds (id, c, j, b, d, at, l)",
	)
	e := open(t, t.TempDir())
	url := "postgres://postgres@/app?port=" + port + "&host=" + filepath.Dir(s.data)
	follow(t, e, Config{URL: url, Publication: "k", Slot: "k"})
	same := func(step string) {
		t.Helper()
		want := s.rows("SELECT id, c::text, j, b, d, at || '+00', l FROM kinds")
		deadline := time.Now().Add(8 * time.Second)
		for !slices.Equal(local(t, e, "SELECT * FROM kinds"), want) {
			if time.Now().After(deadline) {
				t.Fatal(step, local(t, e, "SELECT * FROM kinds"), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	same("copy")
	s.exec("INSERT INTO kinds VALUES ('b0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', "+row, "UPDATE kinds SET l = 'high', c = 'x' WHERE id < 'b0000000-0000-0000-0000-000000000000'")
	same("stream")
}

func TestTransactionLimit(t *testing.T) {
	s := &stream{inTx: true, size: maxTxBytes}
	err := s.change(&decoder{b: []byte{'I'}})
	if err == nil || !strings.Contains(err.Error(), "limit") || retryable(err) {
		t.Fatal(err)
	}
}
