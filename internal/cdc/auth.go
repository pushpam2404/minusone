package cdc

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (c *conn) authMessage() (uint32, []byte, error) {
	typ, msg, err := c.read()
	switch {
	case err != nil:
		return 0, nil, err
	case typ == 'E':
		return 0, nil, serverError(msg)
	case typ != 'R' || len(msg) < 4:
		return 0, nil, fmt.Errorf("unexpected %q message during authentication", typ)
	}
	return binary.BigEndian.Uint32(msg), msg[4:], nil
}

func (c *conn) authenticate(d dsn) error {
	code, data, err := c.authMessage()
	if err != nil {
		return err
	}
	switch code {
	case 0:
		return nil
	case 3:
		if err := c.send('p', append([]byte(d.password), 0)); err != nil {
			return err
		}
	case 10:
		if !strings.Contains("\x00"+string(data), "\x00SCRAM-SHA-256\x00") {
			return errors.New("postgres offers no SCRAM-SHA-256")
		}
		if err := c.scram(saslprep(d.password)); err != nil {
			return err
		}
	case 5:
		inner := md5.Sum([]byte(d.password + d.user))
		outer := md5.Sum(append(hex.AppendEncode(nil, inner[:]), data...))
		if err := c.send('p', append(hex.AppendEncode([]byte("md5"), outer[:]), 0)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("postgres asks for authentication method %d, which is not supported", code)
	}
	code, _, err = c.authMessage()
	if err == nil && code != 0 {
		err = fmt.Errorf("authentication did not finish (code %d)", code)
	}
	return err
}

func mac(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

func (c *conn) scram(password string) error {
	nonce := rand.Text()
	first := "n=,r=" + nonce
	init := append([]byte("SCRAM-SHA-256\x00"), binary.BigEndian.AppendUint32(nil, uint32(len(first)+3))...)
	if err := c.send('p', append(init, "n,,"+first...)); err != nil {
		return err
	}
	code, data, err := c.authMessage()
	if err != nil {
		return err
	}
	serverFirst := string(data)
	attrs := map[string]string{}
	for _, a := range strings.Split(serverFirst, ",") {
		k, v, _ := strings.Cut(a, "=")
		attrs[k] = v
	}
	salt, err := base64.StdEncoding.DecodeString(attrs["s"])
	iterations, err2 := strconv.Atoi(attrs["i"])
	if code != 11 || err != nil || err2 != nil || iterations < 1 || !strings.HasPrefix(attrs["r"], nonce) {
		return errors.New("bad SCRAM challenge from postgres")
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return err
	}
	clientKey := mac(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	final := "c=biws,r=" + attrs["r"]
	authText := first + "," + serverFirst + "," + final
	proof := mac(stored[:], authText)
	for i := range proof {
		proof[i] ^= clientKey[i]
	}
	if err := c.send('p', []byte(final+",p="+base64.StdEncoding.EncodeToString(proof))); err != nil {
		return err
	}
	code, data, err = c.authMessage()
	if err != nil {
		return err
	}
	want := "v=" + base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), authText))
	if code != 12 || !hmac.Equal(data, []byte(want)) {
		return errors.New("postgres did not prove it knows the password")
	}
	return nil
}
