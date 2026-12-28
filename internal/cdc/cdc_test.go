package cdc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

const port = "55450"

type server struct {
	t       *testing.T
	data    string
	admin   *conn
	restart func()
}

// startPostgres runs a throwaway cluster that dies with the test.
func startPostgres(t *testing.T) *server {
	bin := "/opt/homebrew/opt/postgresql@17/bin"
	if _, err := os.Stat(filepath.Join(bin, "initdb")); err != nil {
		p, err := exec.LookPath("initdb")
		if err != nil {
			t.Skip("initdb not found")
		}
		bin = filepath.Dir(p)
	}
	dir, err := os.MkdirTemp("/tmp", "m1cdc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	data := filepath.Join(dir, "data")
	run := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Env = []string{"LC_ALL=C", "PATH=" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); err != nil && name != "pg_ctl" {
			t.Fatalf("%s: %v\n%s", name, err, out)
		} else if err != nil {
			log, _ := os.ReadFile(filepath.Join(dir, "log"))
			t.Fatalf("%s: %v\n%s%s", name, err, out, log)
		}
	}
	run("initdb", "-D", data, "--locale=C", "-E", "UTF8", "-U", "postgres", "--auth=trust")
	writeCert(t, data)
	hba := "local all all trust\nhostssl all app 127.0.0.1/32 scram-sha-256\nhost all plain 127.0.0.1/32 password\n" +
		"host all old 127.0.0.1/32 md5\nhost all uni 127.0.0.1/32 scram-sha-256\nhostnossl all nossl 127.0.0.1/32 password\n"
	if err := os.WriteFile(filepath.Join(data, "pg_hba.conf"), []byte(hba), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := fmt.Sprintf("-p %s -k %s -c listen_addresses=127.0.0.1 -c wal_level=logical -c ssl=on -c fsync=off", port, dir)
	t.Cleanup(func() { exec.Command(filepath.Join(bin, "pg_ctl"), "-D", data, "-m", "immediate", "-w", "stop").Run() })
	run("pg_ctl", "-D", data, "-l", filepath.Join(dir, "log"), "-o", opts, "-w", "-t", "20", "start")

	s := &server{t: t, data: data}
	s.restart = func() {
		run("pg_ctl", "-D", data, "-l", filepath.Join(dir, "log"), "-m", "fast", "-w", "-t", "15", "restart")
	}
	s.admin = s.connect("postgres")
	s.exec("CREATE DATABASE app")
	s.admin = s.connect("app")
	s.admin.nc.SetDeadline(time.Now().Add(40 * time.Second))
	return s
}

func writeCert(t *testing.T, dir string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "server.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600)
	os.WriteFile(filepath.Join(dir, "server.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
}

func (s *server) connect(db string) *conn {
	s.t.Helper()
	dir, err := filepath.Glob("/tmp/m1cdc*/.s.PGSQL." + port)
	if err != nil || len(dir) != 1 {
		s.t.Fatal("socket not found", dir)
	}
	d, err := parseURL("postgres://postgres@/" + db + "?port=" + port + "&host=" + filepath.Dir(dir[0]))
	if err != nil {
		s.t.Fatal(err)
	}
	c, err := connect(context.Background(), d)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

func (s *server) exec(sql ...string) [][]*string {
	s.t.Helper()
	var rows [][]*string
	for _, q := range sql {
		var err error
		if rows, err = s.admin.query(q); err != nil {
			s.t.Fatalf("%s: %v", q, err)
		}
	}
	return rows
}

func (s *server) rows(q string) []string {
	s.t.Helper()
	var out []string
	for _, r := range s.exec(q) {
		var f []string
		for _, p := range r {
			if p == nil {
				f = append(f, "NULL")
			} else {
				f = append(f, *p)
			}
		}
		out = append(out, strings.Join(f, "|"))
	}
	slices.Sort(out)
	return out
}

func local(t *testing.T, e *engine.Engine, q string) []string {
	t.Helper()
	res, err := e.Session().Run(q)
	if err != nil {
		return []string{err.Error()}
	}
	var out []string
	for _, r := range res.Rows {
		var f []string
		for i, v := range r {
			if v.IsNull() {
				f = append(f, "NULL")
			} else {
				f = append(f, value.Format(v, res.Columns[i].Type))
			}
		}
		out = append(out, strings.Join(f, "|"))
	}
	slices.Sort(out)
	return out
}

const viewQuery = "SELECT grp, count(*), sum(qty) AS qty, sum(price) AS price FROM items GROUP BY grp"

// same waits until the engine shows what Postgres shows.
func (s *server) same(e *engine.Engine, step string) {
	s.t.Helper()
	queries := [][2]string{
		{"SELECT * FROM items", "SELECT * FROM items"},
		{"SELECT * FROM docs", "SELECT * FROM docs"},
		{"SELECT * FROM wide", "SELECT * FROM wide"},
		{"SELECT * FROM by_grp", viewQuery},
	}
	deadline := time.Now().Add(8 * time.Second)
	for _, q := range queries {
		want := s.rows(q[1])
		for {
			got := local(s.t, e, q[0])
			if slices.Equal(got, want) {
				break
			}
			if time.Now().After(deadline) {
				s.t.Fatalf("%s: %s: engine has %d rows, postgres %d\n%.600s\n%.600s", step, q[0], len(got), len(want), got, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

type running struct {
	t      *testing.T
	cancel context.CancelFunc
	done   chan error
}

func follow(t *testing.T, e *engine.Engine, c Config) *running {
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{t: t, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- Follow(ctx, e, c, t.Logf) }()
	t.Cleanup(cancel)
	return r
}

func (r *running) wait() error {
	r.t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(10 * time.Second):
		r.t.Fatal("Follow did not return")
		return nil
	}
}

func (r *running) stop() {
	r.cancel()
	r.wait()
}

func open(t *testing.T, dir string) *engine.Engine {
	fs, err := vfs.Dir(dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.Open(fs, kv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestFollow(t *testing.T) {
	s := startPostgres(t)
	// 12,800 characters that do not compress, so they are stored out of line.
	big := func(seed string) string {
		return "(SELECT string_agg(md5('" + seed + "' || g::text), '') FROM generate_series(1,400) g)"
	}
	s.exec(
		"CREATE ROLE app LOGIN REPLICATION SUPERUSER PASSWORD 'se@cret'",
		"CREATE ROLE plain LOGIN REPLICATION SUPERUSER PASSWORD 'pw'",
		`CREATE TABLE items (id int8 PRIMARY KEY, grp text, qty int4, small int2, price numeric(12,2), ok bool, at timestamptz, "Note" varchar(20))`,
		"CREATE TABLE docs (id int4, ver int4, body text, n int4, PRIMARY KEY (ver, id))",
		"CREATE TABLE wide (id int4 PRIMARY KEY, body text, n int4)",
		"ALTER TABLE wide REPLICA IDENTITY FULL",
		"CREATE PUBLICATION p FOR TABLE items, docs, wide",
		`INSERT INTO items VALUES (1,'a',5,1,10.50,true,'2026-01-02 03:04:05.5+00','hi'), (2,'b',NULL,NULL,-0.05,false,NULL,NULL), (3,'a',7,3,1,true,now(),'x''y|z')`,
		"INSERT INTO docs VALUES (1,1,"+big("a")+",0), (2,1,'small',0)",
		"INSERT INTO wide VALUES (1,"+big("w")+",0)",
	)
	cfg := Config{URL: "postgres://app:se%40cret@127.0.0.1:" + port + "/app?sslmode=require", Publication: "p", Slot: "m1"}

	bad := cfg
	bad.URL = strings.Replace(cfg.URL, "se%40cret", "wrong", 1)
	if err := follow(t, open(t, t.TempDir()), bad).wait(); err == nil || !strings.Contains(err.Error(), "28P01") {
		t.Fatal("wrong password:", err)
	}

	// A slot left by an interrupted first run is replaced.
	s.exec("SELECT pg_create_logical_replication_slot('m1', 'pgoutput')")
	dir := t.TempDir()
	e := open(t, dir)
	// Tables left by a load that stopped before its rows: one fits, one does not.
	if err := e.Write(func(w *engine.Writer) error {
		for name, columns := range map[string][]sql.ColumnDef{
			"wide": {{Name: "id", Type: value.Int4}, {Name: "body", Type: value.TextType}, {Name: "n", Type: value.Int4}},
			"docs": {{Name: "id", Type: value.Int4}},
		} {
			if err := w.CreateTable(&sql.CreateTable{Name: name, Columns: columns, Key: []string{"id"}}, "postgres publication p"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f := follow(t, e, cfg)
	deadline := time.Now().Add(8 * time.Second)
	for pos, _ := e.Position("postgres publication p"); pos == 0; pos, _ = e.Position("postgres publication p") {
		select {
		case err := <-f.done:
			t.Fatal("snapshot:", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no snapshot")
		}
	}
	if _, err := e.Session().Run("CREATE MATERIALIZED VIEW by_grp AS " + viewQuery); err != nil {
		t.Fatal(err)
	}
	s.same(e, "snapshot")

	s.exec(
		"INSERT INTO items VALUES (4,'c',1,1,2.25,true,'1969-12-31 23:59:59.999999+00','new')",
		"UPDATE items SET grp = 'c', qty = 100 WHERE id = 1",
		"DELETE FROM items WHERE id = 2",
		"UPDATE items SET id = 30 WHERE id = 3",
	)
	s.same(e, "live")

	s.exec(
		"UPDATE docs SET n = 1 WHERE id = 1", // body unchanged, row in the engine
		"UPDATE wide SET n = 1",
		"BEGIN",
		"UPDATE docs SET body = "+big("b")+" WHERE id = 1",
		"UPDATE docs SET n = 2 WHERE id = 1", // body unchanged, row only pending
		"UPDATE docs SET id = 9 WHERE id = 1",
		"UPDATE docs SET n = 3 WHERE id = 9",
		"COMMIT",
	)
	s.same(e, "unchanged large values")
	s.exec("UPDATE docs SET id = 10 WHERE id = 9") // key change, body only in the engine
	s.same(e, "key change with a large value")

	s.exec("INSERT INTO docs SELECT g, 2, (SELECT string_agg(md5(g::text || h::text), '') FROM generate_series(1,128) h), 0 FROM generate_series(100, 2099) g",
		"UPDATE docs SET n = n + 1")
	s.same(e, "many large values")

	s.exec("TRUNCATE items, docs", "INSERT INTO items (id, grp, qty, price) VALUES (1,'z',1,1)")
	s.same(e, "truncate")

	s.exec("INSERT INTO items (id, grp, qty, price) SELECT g, 'g' || g % 7, g % 100, g % 1000 / 7.0 FROM generate_series(10, 30000) g")
	s.same(e, "big transaction")

	s.exec("SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE slot_name = 'm1'",
		"UPDATE items SET qty = qty + 1 WHERE id < 100")
	s.same(e, "reconnect")

	// Restart the engine while another session keeps writing.
	writer := s.connect("app")
	halfway, written := make(chan struct{}), make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 600 && err == nil; i++ {
			if i == 200 {
				close(halfway)
			}
			_, err = writer.query(fmt.Sprintf("BEGIN; INSERT INTO items (id, grp, qty, price) VALUES (%d, 'm%d', 1, 1.5); "+
				"UPDATE items SET qty = coalesce(qty, 0) + 1 WHERE id = %d; DELETE FROM items WHERE id = %d; COMMIT", 100000+i, i%3, 100+i, 1000+i))
		}
		written <- err
	}()
	<-halfway
	f.stop()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e = open(t, dir)
	cfg.URL = "postgres://plain:pw@127.0.0.1:" + port + "/app" // cleartext password, no TLS
	f = follow(t, e, cfg)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	s.same(e, "restart")

	// WAL that holds nothing for us does not pile up behind the slot.
	s.exec("CREATE TABLE unrelated (x int)", "INSERT INTO unrelated SELECT generate_series(1, 50000)")
	deadline = time.Now().Add(8 * time.Second)
	for s.rows("SELECT pg_current_wal_lsn() - confirmed_flush_lsn < 1048576 FROM pg_replication_slots")[0] != "t" {
		if time.Now().After(deadline) {
			t.Fatal("slot did not advance")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// A fast shutdown waits for the follower to acknowledge everything.
	s.restart()
	s.admin = s.connect("app")
	s.exec("INSERT INTO items (id, grp) VALUES (500000, 'after restart')")
	s.same(e, "server restart")

	s.exec("ALTER TABLE items ADD COLUMN extra int", "INSERT INTO items (id) VALUES (999999)")
	if err := f.wait(); err == nil || !strings.Contains(err.Error(), "schema changed") {
		t.Fatal("schema change:", err)
	}
	if err := follow(t, e, cfg).wait(); err == nil || !strings.Contains(err.Error(), "schema changed") {
		t.Fatal("schema change at start:", err)
	}

	s.exec("SELECT pg_drop_replication_slot('m1')")
	if err := follow(t, e, cfg).wait(); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatal("missing slot:", err)
	}

	s.exec("CREATE TABLE nokey (x int)", "CREATE PUBLICATION q FOR TABLE nokey", "CREATE TABLE odd (x int PRIMARY KEY, y float8)", "CREATE PUBLICATION r FOR TABLE odd")
	for pub, want := range map[string]string{"q": "primary key", "r": "unsupported column type", "none": "does not exist"} {
		err := follow(t, open(t, t.TempDir()), Config{URL: cfg.URL, Publication: pub, Slot: "other"}).wait()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(pub, err)
		}
	}
	if left := s.rows("SELECT slot_name FROM pg_replication_slots"); len(left) != 0 {
		t.Fatal("slots left behind:", left)
	}
}
