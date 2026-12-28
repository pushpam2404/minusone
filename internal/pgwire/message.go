package pgwire

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"strconv"

	"github.com/pushpam2404/minusone/internal/sql"
)

// maxMessage bounds one message from a logged-in client.
const maxMessage = 64 << 20

type message struct {
	kind byte
	body []byte
}

func readMessage(r *bufio.Reader) (message, error) { return readLimited(r, maxMessage) }

func readLimited(r *bufio.Reader, limit uint32) (message, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return message{}, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	if size < 4 || size > limit {
		return message{}, sql.Errorf("54000", "message of %d bytes is outside the limit of %d", size, limit)
	}
	// The buffer grows as bytes arrive, so a declared size alone costs nothing.
	var body bytes.Buffer
	_, err := io.CopyN(&body, r, int64(size-4))
	return message{head[0], body.Bytes()}, err
}

// send queues one message. A write error sticks in c.w and surfaces on Flush.
func (c *conn) send(kind byte, body buffer) {
	var head [5]byte
	head[0] = kind
	binary.BigEndian.PutUint32(head[1:], uint32(len(body)+4))
	c.w.Write(head[:])
	c.w.Write(body)
}

type buffer []byte

func (b buffer) int16(v int) buffer  { return binary.BigEndian.AppendUint16(b, uint16(v)) }
func (b buffer) int32(v int) buffer  { return binary.BigEndian.AppendUint32(b, uint32(v)) }
func (b buffer) str(s string) buffer { return append(append(b, s...), 0) }
func itoa(n int) string              { return strconv.Itoa(n) }

// decoder reads a message body. After a short read it returns zeros and done
// reports the message as malformed.
type decoder struct {
	b   []byte
	bad bool
}

func (d *decoder) take(n int) []byte {
	if n < 0 || n > len(d.b) {
		d.bad, d.b = true, nil
		return nil
	}
	out := d.b[:n]
	d.b = d.b[n:]
	return out
}

func (d *decoder) byte() byte {
	if b := d.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (d *decoder) int16() int {
	if b := d.take(2); b != nil {
		return int(binary.BigEndian.Uint16(b))
	}
	return 0
}

func (d *decoder) int32() int {
	if b := d.take(4); b != nil {
		return int(int32(binary.BigEndian.Uint32(b)))
	}
	return 0
}

func (d *decoder) str() string {
	i := bytes.IndexByte(d.b, 0)
	if i < 0 {
		d.bad, d.b = true, nil
		return ""
	}
	return string(d.take(i + 1)[:i])
}

func (d *decoder) int16s() []int {
	n := d.int16()
	var out []int
	for i := 0; i < n && !d.bad; i++ {
		out = append(out, d.int16())
	}
	return out
}

func (d *decoder) done() error {
	if d.bad || len(d.b) > 0 {
		return sql.Errorf("08P01", "malformed message")
	}
	return nil
}
