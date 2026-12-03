package tmux

import (
	"bufio"
	"bytes"
	"errors"
	"io"

	"github.com/zigai/gotmux/internal/wire"
)

const (
	dscPreambleLength = 7
	dscTrailerLength  = 2
	dscEscapeByte     = 0x1b
)

type frameID struct {
	time   uint64
	number uint64
	flags  uint64
}
type controlFrame struct {
	id     frameID
	data   []byte
	failed bool
}
type controlUnit struct {
	frame *controlFrame
	event Event
}
type controlStreamReader struct {
	r io.Reader
	//exhaustruct:optional
	hasCR bool
	//exhaustruct:optional
	seenDSC bool
	//exhaustruct:optional
	pending []byte
}

func frameHeader(line []byte, kind string) (frameID, error) {
	rest, ok := stripFramePrefix(line, kind)
	if !ok {
		return frameID{}, ErrProtocol
	}

	var id frameID

	id.time, rest, ok = scanFrameUint(rest)
	if !ok {
		return frameID{}, ErrProtocol
	}

	id.number, rest, ok = scanFrameUint(rest)
	if !ok {
		return frameID{}, ErrProtocol
	}

	id.flags, rest, ok = scanFrameUint(rest)
	if !ok || id.flags > 1 || !isOnlyFrameSpace(rest) {
		return frameID{}, ErrProtocol
	}

	return id, nil
}

func stripFramePrefix(line []byte, kind string) ([]byte, bool) {
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}

	if len(line) <= len(kind)+1 || line[0] != '%' {
		return nil, false
	}

	rest := line[1:]
	if string(rest[:len(kind)]) != kind || !isFrameSpace(rest[len(kind)]) {
		return nil, false
	}

	return rest[len(kind):], true
}

func isOnlyFrameSpace(b []byte) bool {
	for _, ch := range b {
		if !isFrameSpace(ch) {
			return false
		}
	}

	return true
}

func isFrameSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}

func scanFrameUint(b []byte) (uint64, []byte, bool) {
	i := 0
	for i < len(b) && isFrameSpace(b[i]) {
		i++
	}

	if i == len(b) {
		return 0, nil, false
	}

	var (
		val    uint64
		digits int
	)

	for i < len(b) && !isFrameSpace(b[i]) {
		ch := b[i]
		if ch < '0' || ch > '9' {
			return 0, nil, false
		}

		digit := uint64(ch - '0')
		if val > (^uint64(0)-digit)/10 {
			return 0, nil, false
		}

		val = val*10 + digit //nolint:mnd // base 10 conversion
		digits++
		i++
	}

	return val, b[i:], digits > 0
}

func isDSCTrailer(b []byte) bool {
	return bytes.Equal(bytes.TrimSpace(b), []byte("\x1b\\"))
}

func boundedLine(r *bufio.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, ErrOutputLimit
	}

	part, err := r.ReadSlice('\n')
	if int64(len(part)) > limit {
		return nil, ErrOutputLimit
	}

	if err == nil {
		return finishBoundedLine(part)
	}

	if !errors.Is(err, bufio.ErrBufferFull) {
		return finishBoundedLineErr(part, err)
	}

	return readLongBoundedLine(r, part, limit)
}

func finishBoundedLine(line []byte) ([]byte, error) {
	if isDSCTrailer(line) {
		return nil, io.EOF
	}

	return line, nil
}

func finishBoundedLineErr(line []byte, err error) ([]byte, error) {
	if errors.Is(err, io.EOF) && isDSCTrailer(line) {
		return nil, io.EOF
	}

	return nil, err
}

func readLongBoundedLine(r *bufio.Reader, first []byte, limit int64) ([]byte, error) {
	out := append([]byte(nil), first...)

	for {
		part, err := r.ReadSlice('\n')
		if int64(len(part)) > limit-int64(len(out)) {
			return nil, ErrOutputLimit
		}

		out = append(out, part...)
		if err == nil {
			return finishBoundedLine(out)
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return finishBoundedLineErr(out, err)
		}
	}
}

// readControlUnit never scans for a frame delimiter inside a record.
// Arbitrary output-producing commands are not accepted on this transport.
func readControlUnit(r *bufio.Reader, maxBytes int64, publish func(Event)) (controlUnit, error) {
	if b, err := r.Peek(1); err == nil && b[0] == dscEscapeByte {
		if dsc, err := r.Peek(
			dscPreambleLength,
		); err == nil &&
			bytes.Equal(dsc, []byte("\x1bP1000p")) {
			_, _ = r.Discard(dscPreambleLength)
		} else if trailer, err := r.Peek(
			dscTrailerLength,
		); err == nil &&
			bytes.Equal(trailer, []byte("\x1b\\")) {
			_, _ = r.Discard(dscTrailerLength)
			return controlUnit{frame: nil, event: nil}, io.EOF
		}
	}

	line, err := boundedLine(r, maxBytes)
	if err != nil {
		return controlUnit{frame: nil, event: nil}, err
	}

	if !bytes.HasPrefix(line, []byte("%begin ")) {
		if bytes.HasPrefix(line, []byte("%end ")) || bytes.HasPrefix(line, []byte("%error ")) {
			return controlUnit{frame: nil, event: nil}, ErrProtocol
		}

		event, err := decodeEvent(line, maxBytes)

		return controlUnit{frame: nil, event: event}, err
	}

	f, err := readFrame(r, line, maxBytes, publish)
	if err != nil {
		return controlUnit{frame: nil, event: nil}, err
	}

	return controlUnit{frame: f, event: nil}, nil
}

func frameEnding(line []byte) string {
	if bytes.HasPrefix(line, []byte("%end ")) {
		return "end"
	}

	if bytes.HasPrefix(line, []byte("%error ")) {
		return "error"
	}

	return ""
}

func isAllowedMarker(line []byte) bool {
	return bytes.HasPrefix(line, []byte("TGO-GUARD-1:")) ||
		bytes.HasPrefix(line, []byte("TGO-DONE:")) ||
		bytes.HasPrefix(line, []byte("TGO-READY:"))
}

func checkFrameEnd(line []byte, ending string, id frameID, ordinary bool) (bool, error) {
	end, err := frameHeader(line, ending)
	if err != nil || end != id {
		return false, ErrProtocol
	}

	failed := ending == "error"
	if ordinary && !failed {
		return false, ErrProtocol
	}

	return failed, nil
}

func processFrameLine(
	line []byte,
	id frameID,
	maxBytes int64,
	f *controlFrame,
	ordinary *bool,
	publish func(Event),
) (bool, error) {
	if ending := frameEnding(line); ending != "" {
		failed, err := checkFrameEnd(line, ending, id, *ordinary)
		if err != nil {
			return false, err
		}

		f.failed = failed

		return true, nil
	}

	if bytes.HasPrefix(line, []byte("%begin ")) {
		return false, ErrProtocol
	}

	if len(line) > 0 && line[0] == '%' {
		event, err := decodeEvent(line, maxBytes)
		if err == nil {
			publish(event)

			return false, nil
		}
	}

	if !isAllowedMarker(line) {
		*ordinary = true
	}

	f.data = append(f.data, line...)

	return false, nil
}

func readFrame(
	r *bufio.Reader,
	beginLine []byte,
	maxBytes int64,
	publish func(Event),
) (*controlFrame, error) {
	id, err := frameHeader(beginLine, "begin")
	if err != nil {
		return nil, err
	}

	f := &controlFrame{id: id, data: nil, failed: false}
	used := int64(len(beginLine))
	ordinary := false

	for {
		prefix, peekErr := r.Peek(len(wire.RecordPrefix))
		if peekErr != nil {
			return nil, peekErr //nolint:wrapcheck // bufio.Reader error is propagated directly
		}

		if string(prefix) == wire.RecordPrefix {
			n, wireErr := appendRecordChunk(r, maxBytes, used, f)
			if wireErr != nil {
				return nil, wireErr
			}

			used += n

			continue
		}

		line, lineErr := boundedLine(r, maxBytes)
		if lineErr != nil {
			return nil, lineErr
		}

		before := len(f.data)

		done, lineProcessErr := processFrameLine(line, id, maxBytes, f, &ordinary, publish)
		if lineProcessErr != nil {
			return nil, lineProcessErr
		}

		if done {
			return f, nil
		}

		used += int64(len(f.data) - before)
		if used > maxBytes {
			return nil, ErrOutputLimit
		}
	}
}

func appendRecordChunk(
	r *bufio.Reader,
	maxBytes int64,
	used int64,
	f *controlFrame,
) (int64, error) {
	before := len(f.data)
	left := maxBytes - used

	var err error

	f.data, err = wire.AppendRecordWire(f.data, r, left)
	if err != nil {
		if errors.Is(err, wire.ErrRecord) {
			written := int64(len(f.data) - before)

			rest, readErr := boundedLine(r, left-written)
			if readErr != nil {
				return 0, errors.Join(ErrProtocol, err, readErr)
			}

			f.data = append(f.data, rest...)

			return int64(len(f.data) - before), nil
		}

		return 0, errors.Join(ErrProtocol, err)
	}

	return int64(len(f.data) - before), nil
}

func newControlStreamReader(r io.Reader) io.Reader {
	return &controlStreamReader{r: r}
}

func (c *controlStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for {
		if len(c.pending) > 0 {
			n := copy(p, c.pending)
			c.pending = c.pending[n:]

			return n, nil
		}

		readSlice := p
		if c.hasCR && len(p) > 1 {
			readSlice = p[1:]
		}

		n, err := c.r.Read(readSlice)
		if n == 0 {
			if c.hasCR {
				c.hasCR = false
				p[0] = '\r'

				return 1, err //nolint:wrapcheck // io.Reader contract propagates raw error
			}

			return 0, err //nolint:wrapcheck // io.Reader contract propagates raw error
		}

		src := c.filterDSC(readSlice[:n])
		dst := c.transform(src, p)

		if dst > 0 || err != nil {
			return dst, err //nolint:wrapcheck // io.Reader contract propagates raw error
		}
	}
}

func (c *controlStreamReader) filterDSC(src []byte) []byte {
	if !c.seenDSC {
		c.seenDSC = true

		if bytes.HasPrefix(src, []byte("\x1bP1000p")) {
			return src[dscPreambleLength:]
		}
	}

	return src
}

func (c *controlStreamReader) emit(p []byte, dst *int, b byte) {
	if *dst < len(p) {
		p[*dst] = b
		*dst++
	} else {
		c.pending = append(c.pending, b)
	}
}

func (c *controlStreamReader) transform(src []byte, p []byte) int {
	dst := 0

	for _, b := range src {
		if c.hasCR {
			c.hasCR = false
			if b != '\n' {
				c.emit(p, &dst, '\r')
			}
		}

		if b == '\r' {
			c.hasCR = true
			continue
		}

		c.emit(p, &dst, b)
	}

	return dst
}
