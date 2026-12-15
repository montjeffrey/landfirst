package serve

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWriteFrameFormat(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"a":1}`)
	if err := writeFrame(&buf, payload); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	want := "Content-Length: 7\r\n\r\n" + `{"a":1}`
	if buf.String() != want {
		t.Fatalf("writeFrame output = %q, want %q", buf.String(), want)
	}
}

func TestReadFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"landfirst/snapshot"}`)
	if err := writeFrame(&buf, payload); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}

	got, err := readFrame(bufio.NewReader(&buf))
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("readFrame = %q, want %q", got, payload)
	}
}

// TestReadFramePartialReads proves the framing bar's "partial reads" case:
// a frame delivered one byte at a time (iotest.OneByteReader) - a slow pipe
// or a Windows named pipe filling gradually - still parses correctly,
// because ReadString/io.ReadFull both loop internally over as many
// underlying Read calls as it takes.
func TestReadFramePartialReads(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"jsonrpc":"2.0","id":2,"method":"landfirst/graph","params":{"limit":10}}`)
	if err := writeFrame(&buf, payload); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}

	slow := iotest.OneByteReader(bytes.NewReader(buf.Bytes()))
	got, err := readFrame(bufio.NewReader(slow))
	if err != nil {
		t.Fatalf("readFrame over a one-byte-at-a-time reader: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("readFrame = %q, want %q", got, payload)
	}
}

func TestReadFrameMultipleFramesOnOneStream(t *testing.T) {
	var buf bytes.Buffer
	first := []byte(`{"id":1}`)
	second := []byte(`{"id":2}`)
	if err := writeFrame(&buf, first); err != nil {
		t.Fatalf("writeFrame 1: %v", err)
	}
	if err := writeFrame(&buf, second); err != nil {
		t.Fatalf("writeFrame 2: %v", err)
	}

	r := bufio.NewReader(&buf)
	got1, err := readFrame(r)
	if err != nil {
		t.Fatalf("readFrame 1: %v", err)
	}
	if !bytes.Equal(got1, first) {
		t.Fatalf("frame 1 = %q, want %q", got1, first)
	}
	got2, err := readFrame(r)
	if err != nil {
		t.Fatalf("readFrame 2: %v", err)
	}
	if !bytes.Equal(got2, second) {
		t.Fatalf("frame 2 = %q, want %q", got2, second)
	}
}

func TestReadFrameCleanEOF(t *testing.T) {
	_, err := readFrame(bufio.NewReader(strings.NewReader("")))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("readFrame on empty stream = %v, want io.EOF", err)
	}
}

func TestReadFrameLenientLineEndings(t *testing.T) {
	// A bare \n, not writeFrame's own \r\n - accepted leniently on the read
	// side (see readFrame's own doc).
	raw := "Content-Length: 5\n\nhello"
	got, err := readFrame(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("readFrame = %q, want %q", got, "hello")
	}
}

func TestReadFrameMalformed(t *testing.T) {
	cases := map[string]string{
		"missing Content-Length header": "X-Other: 1\r\n\r\nhello",
		"non-numeric Content-Length":    "Content-Length: abc\r\n\r\nhello",
		"negative Content-Length":       "Content-Length: -1\r\n\r\nhello",
		"header with no colon":          "Content-Length 5\r\n\r\nhello",
		"headers never terminated":      "Content-Length: 5\r\n",
		"truncated body":                "Content-Length: 100\r\n\r\nhello",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := readFrame(bufio.NewReader(strings.NewReader(raw)))
			if err == nil {
				t.Fatalf("readFrame(%q) succeeded, want an error", raw)
			}
			if errors.Is(err, io.EOF) {
				t.Fatalf("readFrame(%q) = io.EOF, want a distinguishable malformed-frame error", raw)
			}
		})
	}
}
