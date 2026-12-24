// Package pktline reads and writes Git's pkt-line framing, including the
// special packets of protocol v2 (delim and response-end).
package pktline

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

// MaxPayload is the largest payload one packet may carry.
const MaxPayload = 65516

// Kind is the type of a packet.
type Kind int

const (
	Data        Kind = iota
	Flush            // 0000
	Delim            // 0001
	ResponseEnd      // 0002
)

func (k Kind) String() string {
	switch k {
	case Data:
		return "data"
	case Flush:
		return "flush"
	case Delim:
		return "delim"
	case ResponseEnd:
		return "response-end"
	}
	return fmt.Sprintf("Kind(%d)", int(k))
}

// ErrInvalid is returned for a malformed packet.
var ErrInvalid = errors.New("pktline: invalid packet")

// Reader reads packets.
type Reader struct {
	r   *bufio.Reader
	buf []byte
}

// NewReader returns a Reader on r.
func NewReader(r io.Reader) *Reader {
	if br, ok := r.(*bufio.Reader); ok {
		return &Reader{r: br}
	}
	return &Reader{r: bufio.NewReader(r)}
}

// Buffered returns the underlying reader, positioned after the last packet
// read, for data that follows the packets (a pack after push commands).
func (r *Reader) Buffered() io.Reader { return r.r }

// Read returns the next packet. The payload is valid until the next call.
// At a clean end of input it returns io.EOF.
func (r *Reader) Read() (Kind, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r.r, hdr[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			return 0, nil, ErrInvalid
		}
		return 0, nil, err
	}
	n := 0
	for _, c := range hdr {
		var v byte
		switch {
		case c >= '0' && c <= '9':
			v = c - '0'
		case c >= 'a' && c <= 'f':
			v = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			v = c - 'A' + 10
		default:
			return 0, nil, fmt.Errorf("%w: length %q", ErrInvalid, hdr[:])
		}
		n = n<<4 | int(v)
	}
	switch n {
	case 0:
		return Flush, nil, nil
	case 1:
		return Delim, nil, nil
	case 2:
		return ResponseEnd, nil, nil
	case 3:
		return 0, nil, fmt.Errorf("%w: length 3", ErrInvalid)
	}
	n -= 4
	if n > MaxPayload {
		return 0, nil, fmt.Errorf("%w: length %d", ErrInvalid, n+4)
	}
	if cap(r.buf) < n {
		r.buf = make([]byte, n)
	}
	r.buf = r.buf[:n]
	if _, err := io.ReadFull(r.r, r.buf); err != nil {
		return 0, nil, ErrInvalid
	}
	return Data, r.buf, nil
}

// ReadLine reads a data packet and returns its payload without a trailing
// newline. Any other packet kind is returned with an empty line.
func (r *Reader) ReadLine() (Kind, string, error) {
	k, p, err := r.Read()
	if err != nil || k != Data {
		return k, "", err
	}
	if len(p) > 0 && p[len(p)-1] == '\n' {
		p = p[:len(p)-1]
	}
	return Data, string(p), nil
}

// Writer writes packets. Errors are sticky: after the first, every call
// returns it.
type Writer struct {
	w   io.Writer
	err error
}

// NewWriter returns a Writer on w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Err returns the first error the Writer met.
func (w *Writer) Err() error { return w.err }

// Data writes p as one or more data packets.
func (w *Writer) Data(p []byte) error {
	for len(p) > 0 && w.err == nil {
		n := min(len(p), MaxPayload)
		w.write(fmt.Appendf(nil, "%04x", n+4), p[:n])
		p = p[n:]
	}
	return w.err
}

// Line writes one data packet holding the formatted text and a newline.
func (w *Writer) Line(format string, a ...any) error {
	s := fmt.Sprintf(format, a...) + "\n"
	if len(s) > MaxPayload {
		w.err = fmt.Errorf("pktline: line of %d bytes too long", len(s))
		return w.err
	}
	return w.Data([]byte(s))
}

// Raw writes p unframed, for data that follows the packets (a v0 pack
// without side-band).
func (w *Writer) Raw(p []byte) (int, error) {
	if err := w.write(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush writes a flush packet.
func (w *Writer) Flush() error { return w.write([]byte("0000")) }

// Delim writes a delim packet.
func (w *Writer) Delim() error { return w.write([]byte("0001")) }

func (w *Writer) write(bs ...[]byte) error {
	for _, b := range bs {
		if w.err != nil {
			return w.err
		}
		_, w.err = w.w.Write(b)
	}
	return w.err
}

// Band is a side-band channel.
type Band byte

const (
	BandData     Band = 1
	BandProgress Band = 2
	BandError    Band = 3
)

// Sideband writes to one band of a side-band-64k stream.
type Sideband struct {
	w    *Writer
	band Band
}

// NewSideband returns an io.Writer that frames everything written to it
// as packets on band.
func NewSideband(w *Writer, band Band) *Sideband { return &Sideband{w: w, band: band} }

func (s *Sideband) Write(p []byte) (int, error) {
	const max = MaxPayload - 1
	total := len(p)
	for len(p) > 0 {
		n := min(len(p), max)
		pkt := make([]byte, 0, n+1)
		pkt = append(pkt, byte(s.band))
		pkt = append(pkt, p[:n]...)
		if err := s.w.Data(pkt); err != nil {
			return total - len(p), err
		}
		p = p[n:]
	}
	return total, nil
}
