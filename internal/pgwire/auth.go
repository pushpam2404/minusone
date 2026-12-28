package pgwire

import (
	"bufio"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"io"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/sql"
)

const (
	scramName       = "SCRAM-SHA-256"
	scramIterations = 4096
)

// scram is what the server keeps of the password. It is derived once, so that a
// flood of logins costs a few hashes each and not the whole key derivation.
type scram struct {
	salt, storedKey, serverKey []byte
}

func newScram(password string) (*scram, error) {
	s := &scram{salt: make([]byte, 16)}
	rand.Read(s.salt)
	salted, err := pbkdf2.Key(sha256.New, password, s.salt, scramIterations, sha256.Size)
	if err != nil {
		return nil, err
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	s.storedKey, s.serverKey = stored[:], mac(salted, "Server Key")
	return s, nil
}

func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}

// startup reports whether the client is now logged in. Without a password,
// anyone who can reach the port is trusted.
func (c *conn) startup() bool {
	// A client may ask for SSL and then GSS before it gives up on encryption.
	for range 3 {
		var head [8]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return false
		}
		size := binary.BigEndian.Uint32(head[:])
		code := binary.BigEndian.Uint32(head[4:])
		if size < 8 || size > maxStartup {
			return false
		}
		body := make([]byte, size-8)
		if _, err := io.ReadFull(c.r, body); err != nil {
			return false
		}
		switch {
		case code == sslRequest || code == gssRequest:
			if !c.encrypt(code == sslRequest) {
				return false
			}
		case code == cancelRequest:
			if len(body) == 8 {
				c.srv.cancelConn(binary.BigEndian.Uint32(body), binary.BigEndian.Uint32(body[4:]))
			}
			return false
		case code>>16 != 3:
			c.refuse(sql.Errorf(sql.CodeUnsupported, "unsupported protocol version"))
			return false
		default:
			return c.welcome(code, body)
		}
	}
	return false
}

func (c *conn) refuse(err error) {
	c.sendError("FATAL", err)
	c.w.Flush()
}

// encrypt answers a request for encryption and reports whether the connection
// can go on.
func (c *conn) encrypt(ssl bool) bool {
	_, already := c.nc.(*tls.Conn)
	if !ssl || already || c.srv.opts.TLS == nil {
		c.w.WriteByte('N')
		return c.w.Flush() == nil
	}
	// Bytes sent before the handshake could come from anyone on the path and
	// would pass for encrypted ones afterwards (CVE-2021-23222).
	if c.r.Buffered() > 0 {
		return false
	}
	c.w.WriteByte('S')
	if c.w.Flush() != nil {
		return false
	}
	t := tls.Server(c.nc, c.srv.opts.TLS)
	if t.Handshake() != nil {
		return false
	}
	c.nc, c.r, c.w = t, bufio.NewReader(t), bufio.NewWriter(t)
	return true
}

func (c *conn) welcome(version uint32, body []byte) bool {
	var unknown []string
	fields := strings.Split(string(body), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if strings.HasPrefix(fields[i], "_pq_.") {
			unknown = append(unknown, fields[i])
		}
		if fields[i] == "user" {
			c.user = fields[i+1]
		}
	}
	if version != protocol3 || len(unknown) > 0 {
		m := buffer{}.int32(protocol3).int32(len(unknown))
		for _, name := range unknown {
			m = m.str(name)
		}
		c.send('v', m)
	}
	if c.srv.scram != nil && !c.authenticate() {
		return false
	}
	if !c.srv.register(c) {
		c.refuse(sql.Errorf("53300", "sorry, too many clients already"))
		return false
	}
	c.send('R', buffer{}.int32(0))
	for _, p := range [][2]string{
		{"server_version", "17.0"}, {"server_encoding", "UTF8"}, {"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"}, {"TimeZone", "UTC"},
		{"integer_datetimes", "on"}, {"standard_conforming_strings", "on"},
	} {
		c.send('S', buffer{}.str(p[0]).str(p[1]))
	}
	c.send('K', buffer{}.int32(int(c.pid)).int32(int(c.secret)))
	c.ready()
	return true
}

// authenticate runs the server side of SCRAM-SHA-256 (RFC 5802) without channel
// binding. It accepts any user name.
func (c *conn) authenticate() bool {
	fail := func() bool {
		c.refuse(sql.Errorf("28P01", "password authentication failed for user %q", c.user))
		return false
	}
	malformed := func() bool {
		c.refuse(sql.Errorf("08P01", "malformed SASL message"))
		return false
	}
	// ask sends an authentication request and returns the client's answer.
	ask := func(kind int, data []byte) ([]byte, bool) {
		c.send('R', append(buffer{}.int32(kind), data...))
		if c.w.Flush() != nil {
			return nil, false
		}
		m, err := readLimited(c.r, maxStartup)
		return m.body, err == nil && m.kind == 'p'
	}

	body, ok := ask(10, []byte(scramName+"\x00\x00"))
	if !ok {
		return false
	}
	d := &decoder{b: body}
	mechanism := d.str()
	first := string(d.take(d.int32()))
	if d.done() != nil || mechanism != scramName {
		return malformed()
	}
	// The header says the client does no channel binding (n), or would have if
	// we had offered it (y).
	gs2, bare := first[:min(3, len(first))], first[min(3, len(first)):]
	nonce := attribute(bare, "r=")
	if gs2 != "n,," && gs2 != "y,," || nonce == "" {
		return malformed()
	}
	random := make([]byte, 18)
	rand.Read(random)
	nonce += base64.StdEncoding.EncodeToString(random)
	s := c.srv.scram
	challenge := "r=" + nonce + ",s=" + base64.StdEncoding.EncodeToString(s.salt) + ",i=" + itoa(scramIterations)

	body, ok = ask(11, []byte(challenge))
	if !ok {
		return false
	}
	final := string(body)
	at := strings.LastIndex(final, ",p=")
	if at < 0 {
		return malformed()
	}
	answer := final[:at]
	if attribute(answer, "c=") != base64.StdEncoding.EncodeToString([]byte(gs2)) || attribute(answer, "r=") != nonce {
		return malformed()
	}
	proof, err := base64.StdEncoding.DecodeString(final[at+3:])
	if err != nil || len(proof) != sha256.Size {
		return malformed()
	}
	signed := bare + "," + challenge + "," + answer
	key := mac(s.storedKey, signed)
	subtle.XORBytes(key, key, proof)
	got := sha256.Sum256(key)
	if subtle.ConstantTimeCompare(got[:], s.storedKey) != 1 {
		return fail()
	}
	c.send('R', append(buffer{}.int32(12), "v="+base64.StdEncoding.EncodeToString(mac(s.serverKey, signed))...))
	return true
}

func attribute(message, prefix string) string {
	parts := strings.Split(message, ",")
	i := slices.IndexFunc(parts, func(p string) bool { return strings.HasPrefix(p, prefix) })
	if i < 0 {
		return ""
	}
	return parts[i][len(prefix):]
}
