// Package serve is the wire adapter the plan's P1-4 item calls for:
// landfirst serve --stdio (the custom landfirst/* JSON-RPC 2.0 protocol,
// plan §2.6, LSP-style Content-Length framing) and landfirst mcp (a Model
// Context Protocol shim over the same Engine, newline-delimited JSON per
// MCP's own stdio transport - see mcp.go's doc for why the framing differs
// between the two). Both are thin: every method here does "decode params,
// call the Engine, encode the result" and nothing else - derivation,
// safety checks and git all stay in internal/engine, exactly as that
// package's own doc describes itself relative to internal/model.
package serve

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// maxFrameBytes caps one message body. A landfirst/* request is a few hundred
// bytes; a larger Content-Length is refused before anything is allocated for it
// (an unchecked one panicked or exhausted memory: make([]byte, 9e18)).
const maxFrameBytes = 1 << 20

// maxHeaderLines caps a frame's header block; each line is capped by the
// reader's buffer (bufio's default, 4 KiB).
const maxHeaderLines = 32

// frameOrErr is one result of readFrame, passed from readFrames to Run.
type frameOrErr struct {
	frame []byte
	err   error
}

// readFrames reads frames until an error (EOF included, which it also sends) or
// until ctx is done. It runs in its own goroutine so Run can stop on ctx while a
// read is still blocked; a Read on stdin cannot itself be interrupted.
func readFrames(ctx context.Context, r *bufio.Reader, out chan<- frameOrErr) {
	for {
		b, err := readFrame(r)
		select {
		case out <- frameOrErr{b, err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// writeFrame writes payload as one Content-Length-framed message: a header
// block terminated by a blank line, then the raw bytes - the plan's own
// spec, verbatim: "Content-Length: N\r\n\r\n<json>".
func writeFrame(w io.Writer, payload []byte) error {
	if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(payload)); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// readFrame reads one Content-Length-framed message from r. Header lines
// are read with bufio.Reader.ReadString and the body with io.ReadFull, both
// of which already loop internally over however many partial underlying
// Read calls it takes to gather what they were asked for - so a reader that
// hands back one byte at a time (a slow pipe, a Windows named pipe filling
// gradually) is handled correctly with no extra buffering logic here.
//
// Line endings are read leniently (bare \n as well as \r\n): the plan
// writes \r\n, and writeFrame above always does, but a stricter read side
// buys nothing and only makes this fussier to test.
func readFrame(r *bufio.Reader) ([]byte, error) {
	length := -1
	first := true
	for n := 0; ; n++ {
		if n == maxHeaderLines {
			return nil, fmt.Errorf("serve: frame header has more than %d lines", maxHeaderLines)
		}
		raw, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, fmt.Errorf("serve: frame header line longer than %d bytes", r.Size())
		}
		line := string(raw)
		if err != nil {
			if err == io.EOF && line == "" && first {
				// Clean shutdown: the stream ended exactly at a frame
				// boundary, not partway through one - the caller's main
				// loop treats this differently from every other error.
				return nil, io.EOF
			}
			// %v, not %w: an EOF hit anywhere else (mid-header, or a
			// partial first line) is a truncated frame, not the clean
			// shutdown above - deliberately not chained to io.EOF so a
			// caller's errors.Is(err, io.EOF) can't mistake the two.
			return nil, fmt.Errorf("serve: reading frame header: %v", err)
		}
		first = false
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break // blank line ends the header block
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("serve: malformed header %q", line)
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("serve: invalid Content-Length %q", value)
			}
			if n > maxFrameBytes {
				return nil, fmt.Errorf("serve: Content-Length %d is over the %d-byte limit", n, maxFrameBytes)
			}
			length = n
		}
		// Any other header (Content-Type, per LSP) is accepted and ignored.
	}
	if length < 0 {
		return nil, fmt.Errorf("serve: frame missing Content-Length header")
	}

	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		// %v: a Content-Length announced but never delivered (all of it, or
		// part of it) is a truncated frame either way. If none of the body
		// arrived, io.ReadFull's own err is bare io.EOF - %w would chain
		// that into this error and risk the same false "clean shutdown"
		// read a caller's errors.Is(err, io.EOF) is meant to catch only via
		// the one explicit case above.
		return nil, fmt.Errorf("serve: reading frame body: %v", err)
	}
	return buf, nil
}
