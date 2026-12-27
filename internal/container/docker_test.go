package container

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func makeDemuxPayload(frames int, size int) []byte {
	var buf bytes.Buffer
	chunk := bytes.Repeat([]byte("a"), size)
	for i := range frames {
		var hdr [8]byte
		if i%2 == 0 {
			hdr[0] = 1
		} else {
			hdr[0] = 2
		}
		binary.BigEndian.PutUint32(hdr[4:], uint32(size))
		buf.Write(hdr[:])
		buf.Write(chunk)
	}
	return buf.Bytes()
}

func TestDemux(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	writeFrame := func(stream byte, data string) {
		var hdr [8]byte
		hdr[0] = stream
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(data)))
		buf.Write(hdr[:])
		buf.WriteString(data)
	}
	writeFrame(1, "hello ")
	writeFrame(2, "warn ")
	writeFrame(3, "ignored")
	writeFrame(1, "world")
	writeFrame(2, "err")

	var out Output
	if err := demux(&buf, &out); err != nil {
		t.Fatalf("demux: %v", err)
	}
	if string(out.Stdout) != "hello world" {
		t.Fatalf("stdout = %q, want %q", out.Stdout, "hello world")
	}
	if string(out.Stderr) != "warn err" {
		t.Fatalf("stderr = %q, want %q", out.Stderr, "warn err")
	}
}

func BenchmarkDemux(b *testing.B) {
	payload := makeDemuxPayload(200, 128)
	b.ResetTimer()
	for b.Loop() {
		var out Output
		if err := demux(bytes.NewReader(payload), &out); err != nil {
			b.Fatal(err)
		}
	}
}
