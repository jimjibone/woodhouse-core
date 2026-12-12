package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// DemuxLogs reads the multiplexed log stream of a container without a TTY:
// frames of an 8-byte header (stream byte, 3 zero bytes, big-endian uint32
// length) followed by the payload. Frames are split into lines; a line that
// spans frames is joined, and an unterminated last line is flushed at EOF.
// With timestamps each line starts with an RFC3339Nano time and a space.
func DemuxLogs(r io.Reader, timestamps bool, fn func(LogLine) error) error {
	var pending [3][]byte // Indexed by stream byte; 0 (stdin) is unused.
	emit := func(stream byte, line []byte) error {
		line = bytes.TrimSuffix(line, []byte("\r"))
		out := LogLine{Stderr: stream == 2}
		text := string(line)
		if timestamps {
			if i := bytes.IndexByte(line, ' '); i > 0 {
				if t, err := time.Parse(time.RFC3339Nano, string(line[:i])); err == nil {
					out.TimeMs = t.UnixMilli()
					text = string(line[i+1:])
				}
			}
		}
		out.Line = text
		return fn(out)
	}
	flush := func() error {
		for s := byte(1); s <= 2; s++ {
			if len(pending[s]) > 0 {
				if err := emit(s, pending[s]); err != nil {
					return err
				}
				pending[s] = nil
			}
		}
		return nil
	}

	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return flush()
			}
			return err
		}
		stream := header[0]
		size := binary.BigEndian.Uint32(header[4:])
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				return flush()
			}
			return err
		}
		if stream < 1 || stream > 2 {
			continue
		}
		data := append(pending[stream], payload...)
		pending[stream] = nil
		for {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				break
			}
			if err := emit(stream, data[:i]); err != nil {
				return err
			}
			data = data[i+1:]
		}
		if len(data) > 0 {
			pending[stream] = append([]byte(nil), data...)
		}
	}
}
