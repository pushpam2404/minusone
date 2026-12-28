package pgwire

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/vfs"
)

// start serves an empty database until the test ends.
func start(t *testing.T, opts Options) string {
	t.Helper()
	e, err := engine.Open(vfs.NewFaulty(mathrand.New(mathrand.NewPCG(1, 1))), kv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error)
	go func() { served <- Serve(ctx, l, e, opts) }()
	t.Cleanup(func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	return l.Addr().String()
}

func (c *client) hello() {
	body := append(buffer{}.str("user").str("ann"), 0)
	c.raw(append(buffer{}.int32(len(body)+8).int32(protocol3), body...))
}

// scramLogin is the client's side of SCRAM. It returns the last message.
func (c *client) scramLogin(password, gs2 string) message {
	c.t.Helper()
	c.hello()
	if m := c.recv(); m.kind != 'R' || binary.BigEndian.Uint32(m.body) != 10 {
		c.t.Fatalf("expected a SASL request, got %c %q", m.kind, m.body)
	}
	bare := "n=,r=abc"
	first := buffer{}.str(scramName).int32(len(gs2) + len(bare))
	c.send('p', append(first, gs2+bare...))
	c.w.Flush()
	challenge := string(c.recv().body[4:])
	salt, _ := base64.StdEncoding.DecodeString(attribute(challenge, "s="))
	iterations, _ := strconv.Atoi(attribute(challenge, "i="))
	salted, _ := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	answer := "c=" + base64.StdEncoding.EncodeToString([]byte(gs2)) + ",r=" + attribute(challenge, "r=")
	signed := bare + "," + challenge + "," + answer
	proof := mac(salted, "Client Key")
	stored := sha256.Sum256(proof)
	for i, b := range mac(stored[:], signed) {
		proof[i] ^= b
	}
	c.send('p', buffer(answer+",p="+base64.StdEncoding.EncodeToString(proof)))
	c.w.Flush()
	m := c.recv()
	if m.kind == 'R' && !hmac.Equal(m.body[4:], []byte("v="+base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), signed)))) {
		c.t.Fatal("the server did not prove it knows the password")
	}
	return m
}

func TestPassword(t *testing.T) {
	addr := start(t, Options{Password: "secret"})
	for _, gs2 := range []string{"n,,", "y,,"} {
		c := dial(t, addr)
		if m := c.scramLogin("secret", gs2); m.kind != 'R' {
			t.Fatalf("login failed: %q", m.body)
		}
		c.until('Z')
		c.query("select current_user", "T", "D ann", "C SELECT 1", "Z I")
	}
	if m := dial(t, addr).scramLogin("wrong", "n,,"); m.kind != 'E' || !strings.Contains(string(m.body), "28P01") {
		t.Fatalf("wrong password: %c %q", m.kind, m.body)
	}
	// Before login a message cannot be large.
	c := dial(t, addr)
	c.hello()
	c.recv()
	c.raw(binary.BigEndian.AppendUint32([]byte{'p'}, maxStartup+1))
	if _, err := c.r.ReadByte(); err == nil {
		t.Fatal("expected the connection to close")
	}
}

func certificate(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestTLS(t *testing.T) {
	addr := start(t, Options{TLS: &tls.Config{Certificates: []tls.Certificate{certificate(t)}}})
	c := dial(t, addr)
	c.raw(buffer{}.int32(8).int32(sslRequest))
	if b, _ := c.r.ReadByte(); b != 'S' {
		t.Fatalf("SSL answer %q", b)
	}
	secure := tls.Client(c.nc, &tls.Config{InsecureSkipVerify: true})
	c.nc = secure
	c.r.Reset(secure)
	c.w.Reset(secure)
	c.hello()
	c.until('Z')
	c.query("select current_database()", "T", "D minusone", "C SELECT 1", "Z I")

	// Plain text that arrived with the request must not be taken as encrypted.
	injected := dial(t, addr)
	injected.raw(append(buffer{}.int32(8).int32(sslRequest), "injected"...))
	if b, err := injected.r.ReadByte(); err == nil {
		t.Fatalf("answered %q to a request with trailing bytes", b)
	}
}

func TestTooManyClients(t *testing.T) {
	addr := start(t, Options{MaxConnections: 1})
	first := login(t, addr)
	second := dial(t, addr)
	second.hello()
	second.expect('E', "E 53300")

	first.send('Q', buffer{}.str("create table t (id int primary key)"))
	first.until('Z')
	first.send('Q', buffer{}.str("subscribe t"))
	first.expect('H', "H")
	dial(t, addr).raw(append(buffer{}.int32(16).int32(cancelRequest), first.key...))
	first.expect('Z', "E 57014", "Z I")
}

func TestLargeMessage(t *testing.T) {
	c := login(t, start(t, Options{}))
	c.nc.SetDeadline(time.Now().Add(time.Minute)) // slow under -race
	c.query("create table t (id int primary key, s text)", "C CREATE TABLE", "Z I")
	c.query("insert into t values (1, '"+strings.Repeat("x", 3<<20)+"')", "C INSERT 0 1", "Z I")
	c.query("select 1"+strings.Repeat("+1", 1<<20), "E 54001", "Z I")
	c.query("select 1"+strings.Repeat("+1", 2<<20), "E 54000", "Z I")
}

func TestScript(t *testing.T) {
	c := login(t, start(t, Options{}))
	c.query("create table t (id int primary key)", "C CREATE TABLE", "Z I")
	count := func(n string) {
		t.Helper()
		c.query("select count(*) from t", "T", "D "+n, "C SELECT 1", "Z I")
	}
	// An error rolls everything back and leaves no transaction behind.
	c.query("insert into t values (1); insert into t values (1)", "C INSERT 0 1", "E 23505", "Z I")
	count("0")
	c.query("insert into t values (1); selec", "E 42601", "Z I")
	// COMMIT keeps what came before it; a new implicit transaction follows.
	c.query("insert into t values (1); commit; insert into t values (2); insert into t values (2)",
		"C INSERT 0 1", "C COMMIT", "C INSERT 0 1", "E 23505", "Z I")
	count("1")
	c.query("insert into t values (2); rollback", "C INSERT 0 1", "C ROLLBACK", "Z I")
	count("1")
	// BEGIN turns the implicit transaction into an explicit one, with what is in it.
	c.query("insert into t values (2); begin; insert into t values (3)",
		"C INSERT 0 1", "C BEGIN", "C INSERT 0 1", "Z T")
	c.query("rollback", "C ROLLBACK", "Z I")
	count("1")
	c.query("begin; insert into t values (1)", "C BEGIN", "E 23505", "Z E")
	c.query("rollback", "C ROLLBACK", "Z I")
	c.query("insert into t values (5); subscribe t", "E 0A000", "Z I")
	count("1")
}

func TestCatalog(t *testing.T) {
	c := login(t, start(t, Options{}))
	c.query("create table items (id int primary key, name text not null)", "C CREATE TABLE", "Z I")
	c.query("create materialized view v as select name from items", "C CREATE MATERIALIZED VIEW", "Z I")
	c.query("select pg_catalog.version(), current_schema()",
		"T", "D PostgreSQL 17.0 (minusone) public", "C SELECT 1", "Z I")
	list := `SELECT n.nspname as "Schema", c.relname as "Name", x as "Type", y as "Owner"
FROM pg_catalog.pg_class c WHERE c.relkind IN (%s) ORDER BY 1,2;`
	c.query(strings.Replace(list, "%s", "'r','p',''", 1), "T", "D public items table t", "C SELECT 1", "Z I")
	c.query(strings.Replace(list, "%s", "'m',''", 1), "T", "D public v materialized view t", "C SELECT 1", "Z I")
	c.query("select * from pg_catalog.pg_type", "E 0A000", "Z I")
	c.query("select table_name from information_schema.tables", "E 0A000", "Z I")
	// psql escapes the underscore of a name, in either form of string.
	c.query("create table my_t (id int primary key)", "C CREATE TABLE", "Z I")
	for _, like := range []string{`'my\_t%'`, `E'my\\_t%'`} {
		c.query("SELECT c.relname, NULL FROM pg_catalog.pg_class c WHERE (c.relname) LIKE "+like+" LIMIT 1000",
			"T", "D my_t null", "C SELECT 1", "Z I")
	}
	// Completions that are not answered must not abort an open transaction.
	c.query("begin", "C BEGIN", "Z T")
	c.query("SELECT a.attname FROM pg_catalog.pg_attribute a WHERE a.attname LIKE 'na%' LIMIT 1000",
		"T", "C SELECT 0", "Z T")
	c.query("rollback", "C ROLLBACK", "Z I")
	// A string that only mentions the catalog is ordinary data.
	c.query("insert into items values (1, 'pg_catalog.')", "C INSERT 0 1", "Z I")
}

func TestInferredAndBinaryParameters(t *testing.T) {
	c := login(t, start(t, Options{}))
	c.query("create table t (id int primary key, n numeric(10,4), at timestamptz)", "C CREATE TABLE", "Z I")
	c.send('P', buffer{}.str("i").str("insert into t values ($1, $2, $3)").int16(0))
	c.send('D', append(buffer{'S'}, "i\x00"...))
	c.send('S', nil)
	c.w.Flush()
	c.recv() // ParseComplete
	want := string(buffer{}.int16(3).int32(oidInt4).int32(oidNumeric).int32(oidTimestamptz))
	if m := c.recv(); m.kind != 't' || string(m.body) != want {
		t.Fatalf("parameter types %q, want %q", m.body, want)
	}
	c.until('Z')

	number := binaryNumeric("-12345.0001", 4)
	stamp := binary.BigEndian.AppendUint64(nil, 1_500_000)
	bind := buffer{}.str("").str("i").int16(1).int16(1).int16(3).int32(4).int32(1)
	bind = append(bind.int32(len(number)), number...)
	bind = append(bind.int32(8), stamp...)
	c.send('B', bind.int16(0))
	c.send('E', buffer{}.str("").int32(0))
	c.send('S', nil)
	c.expect('Z', "2", "C INSERT 0 1", "Z I")
	c.query("select n, at from t", "T", "D -12345.0001 2000-01-01 00:00:01.5+00", "C SELECT 1", "Z I")

	// The same values come back in the same bytes.
	c.send('P', buffer{}.str("").str("select n, at from t").int16(0))
	c.send('B', buffer{}.str("").str("").int16(0).int16(0).int16(1).int16(1))
	c.send('E', buffer{}.str("").int32(0))
	c.send('S', nil)
	c.expect('Z', "1", "2", "D "+string(number)+" "+string(stamp), "C SELECT 1", "Z I")
}
