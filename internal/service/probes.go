package service

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
)

// probePostgres verifies that a Postgres server on conn accepts v3 startups
// and is no longer in startup recovery (SQLSTATE 57P03). It handles both
// trust (AuthenticationOk) and password/SCRAM servers without executing
// pg_isready inside the container.
func probePostgres(conn net.Conn, user string) error {
	if user == "" {
		user = "postgres"
	}
	var payload bytes.Buffer
	payload.Write([]byte{0, 3, 0, 0}) // protocol 3.0
	payload.WriteString("user\x00" + user + "\x00database\x00postgres\x00\x00")
	var msg bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(4+payload.Len()))
	msg.Write(hdr[:])
	msg.Write(payload.Bytes())
	if _, err := conn.Write(msg.Bytes()); err != nil {
		return err
	}
	r := bufio.NewReader(conn)
	typ, err := r.ReadByte()
	if err != nil {
		return fmt.Errorf("reading postgres startup response: %w", err)
	}
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return fmt.Errorf("reading postgres message length: %w", err)
	}
	n := int(binary.BigEndian.Uint32(lenBuf[:])) - 4
	if n < 0 || n > 64<<10 {
		return fmt.Errorf("invalid postgres message length %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return fmt.Errorf("reading postgres message body: %w", err)
	}
	switch typ {
	case 'R': // Authentication request (Ok, Cleartext, MD5, SASL/SCRAM, ...)
		// Send clean Terminate ('X') so the backend exits without logging
		// an unexpected EOF.
		_, _ = conn.Write([]byte{'X', 0, 0, 0, 4})
		return nil
	case 'E': // ErrorResponse: extract SQLSTATE ('C') and message ('M')
		var code, text string
		for i := 0; i < len(body) && body[i] != 0; {
			field := body[i]
			i++
			end := bytes.IndexByte(body[i:], 0)
			if end < 0 {
				break
			}
			val := string(body[i : i+end])
			i += end + 1
			switch field {
			case 'C':
				code = val
			case 'M':
				text = val
			}
		}
		return fmt.Errorf("postgres not ready (%s): %s", code, text)
	default:
		return fmt.Errorf("unexpected postgres response type %q", typ)
	}
}

// probeMySQL verifies that a MySQL or MariaDB server on conn sends a valid
// protocol v10 initial handshake greeting packet.
func probeMySQL(conn net.Conn) error {
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("reading mysql greeting header: %w", err)
	}
	length := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	if length < 1 || length > 64<<10 {
		return fmt.Errorf("invalid mysql greeting length %d", length)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return fmt.Errorf("reading mysql greeting payload: %w", err)
	}
	switch payload[0] {
	case 0x0a: // Protocol v10 Initial Handshake Packet
		return nil
	case 0xff: // ERR_Packet
		return fmt.Errorf("mysql returned error packet during greeting")
	default:
		return fmt.Errorf("unexpected mysql greeting byte 0x%02x", payload[0])
	}
}
