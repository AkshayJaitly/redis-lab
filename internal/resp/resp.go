// Package resp implements the Redis Serialization Protocol (RESP2 plus the
// additional RESP3 types) with no third-party dependencies.
package resp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Kind is the leading type byte of a RESP value.
type Kind byte

const (
	KindSimpleString Kind = '+'
	KindError        Kind = '-'
	KindInteger      Kind = ':'
	KindBulk         Kind = '$'
	KindArray        Kind = '*'

	// RESP3 additions.
	KindNull      Kind = '_'
	KindDouble    Kind = ','
	KindBoolean   Kind = '#'
	KindBlobError Kind = '!'
	KindVerbatim  Kind = '='
	KindBigNumber Kind = '('
	KindMap       Kind = '%'
	KindSet       Kind = '~'
	KindPush      Kind = '>'
)

// ErrProtocol is returned when the peer sends bytes that are not valid RESP.
var ErrProtocol = errors.New("resp: protocol error")

// Value is a decoded RESP value. Maps keep their entries in Elems as a
// flattened key, value, key, value sequence, matching the wire order.
type Value struct {
	Kind  Kind
	Str   string
	Int   int64
	Float float64
	Bool  bool
	Null  bool
	Elems []Value
}

// IsError reports whether the value is a RESP error reply.
func (v Value) IsError() bool { return v.Kind == KindError || v.Kind == KindBlobError }

// Err converts an error reply into a Go error, or returns nil.
func (v Value) Err() error {
	if v.IsError() {
		return errors.New(v.Str)
	}
	return nil
}

// String renders the value the way redis-cli prints it. Used by the console.
func (v Value) String() string {
	var b strings.Builder
	v.write(&b, 0)
	return b.String()
}

func (v Value) write(b *strings.Builder, depth int) {
	switch v.Kind {
	case KindSimpleString, KindError, KindBlobError, KindBigNumber, KindVerbatim:
		b.WriteString(v.Str)
	case KindBulk:
		if v.Null {
			b.WriteString("(nil)")
			return
		}
		b.WriteString(v.Str)
	case KindInteger:
		b.WriteString(strconv.FormatInt(v.Int, 10))
	case KindDouble:
		b.WriteString(strconv.FormatFloat(v.Float, 'g', -1, 64))
	case KindBoolean:
		b.WriteString(strconv.FormatBool(v.Bool))
	case KindNull:
		b.WriteString("(nil)")
	case KindArray, KindSet, KindPush, KindMap:
		if v.Null {
			b.WriteString("(nil)")
			return
		}
		if len(v.Elems) == 0 {
			b.WriteString("(empty)")
			return
		}
		for i, e := range v.Elems {
			if i > 0 {
				b.WriteByte('\n')
				for j := 0; j < depth; j++ {
					b.WriteString("  ")
				}
			}
			b.WriteString(strconv.Itoa(i + 1))
			b.WriteString(") ")
			e.write(b, depth+1)
		}
	}
}

// Strings flattens an aggregate value into a string slice. Nulls become "".
func (v Value) Strings() []string {
	out := make([]string, 0, len(v.Elems))
	for _, e := range v.Elems {
		out = append(out, e.Text())
	}
	return out
}

// Text renders a scalar as a plain string, with no redis-cli decoration.
func (v Value) Text() string {
	switch v.Kind {
	case KindInteger:
		return strconv.FormatInt(v.Int, 10)
	case KindDouble:
		return strconv.FormatFloat(v.Float, 'g', -1, 64)
	case KindBoolean:
		return strconv.FormatBool(v.Bool)
	case KindNull:
		return ""
	default:
		return v.Str
	}
}

// Reader decodes RESP values from a buffered stream.
type Reader struct{ br *bufio.Reader }

// NewReader wraps r in a RESP decoder.
func NewReader(r io.Reader) *Reader { return &Reader{br: bufio.NewReaderSize(r, 32*1024)} }

// ReadValue decodes exactly one value from the stream.
func (r *Reader) ReadValue() (Value, error) {
	prefix, err := r.br.ReadByte()
	if err != nil {
		return Value{}, err
	}
	line, err := r.readLine()
	if err != nil {
		return Value{}, err
	}

	switch Kind(prefix) {
	case KindSimpleString:
		return Value{Kind: KindSimpleString, Str: line}, nil
	case KindError:
		return Value{Kind: KindError, Str: line}, nil
	case KindBigNumber:
		return Value{Kind: KindBigNumber, Str: line}, nil
	case KindNull:
		return Value{Kind: KindNull, Null: true}, nil
	case KindBoolean:
		return Value{Kind: KindBoolean, Bool: line == "t"}, nil

	case KindInteger:
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("%w: bad integer %q", ErrProtocol, line)
		}
		return Value{Kind: KindInteger, Int: n}, nil

	case KindDouble:
		f, err := parseDouble(line)
		if err != nil {
			return Value{}, fmt.Errorf("%w: bad double %q", ErrProtocol, line)
		}
		return Value{Kind: KindDouble, Float: f}, nil

	case KindBulk, KindVerbatim, KindBlobError:
		n, err := strconv.Atoi(line)
		if err != nil {
			return Value{}, fmt.Errorf("%w: bad bulk length %q", ErrProtocol, line)
		}
		if n < 0 { // RESP2 null bulk string
			return Value{Kind: KindBulk, Null: true}, nil
		}
		buf := make([]byte, n+2) // payload plus CRLF
		if _, err := io.ReadFull(r.br, buf); err != nil {
			return Value{}, err
		}
		s := string(buf[:n])
		if Kind(prefix) == KindVerbatim && len(s) > 4 && s[3] == ':' {
			s = s[4:] // strip the "txt:" / "mkd:" format hint
		}
		return Value{Kind: Kind(prefix), Str: s}, nil

	case KindArray, KindSet, KindPush:
		n, err := strconv.Atoi(line)
		if err != nil {
			return Value{}, fmt.Errorf("%w: bad array length %q", ErrProtocol, line)
		}
		if n < 0 { // RESP2 null array
			return Value{Kind: Kind(prefix), Null: true}, nil
		}
		elems, err := r.readN(n)
		if err != nil {
			return Value{}, err
		}
		return Value{Kind: Kind(prefix), Elems: elems}, nil

	case KindMap:
		n, err := strconv.Atoi(line)
		if err != nil {
			return Value{}, fmt.Errorf("%w: bad map length %q", ErrProtocol, line)
		}
		if n < 0 {
			return Value{Kind: KindMap, Null: true}, nil
		}
		elems, err := r.readN(n * 2) // n key/value pairs
		if err != nil {
			return Value{}, err
		}
		return Value{Kind: KindMap, Elems: elems}, nil
	}

	return Value{}, fmt.Errorf("%w: unknown type byte %q", ErrProtocol, prefix)
}

func (r *Reader) readN(n int) ([]Value, error) {
	elems := make([]Value, 0, n)
	for i := 0; i < n; i++ {
		e, err := r.ReadValue()
		if err != nil {
			return nil, err
		}
		elems = append(elems, e)
	}
	return elems, nil
}

// readLine consumes bytes up to and including CRLF, returning the payload.
func (r *Reader) readLine() (string, error) {
	line, err := r.br.ReadString('\n')
	if err != nil {
		return "", err
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", fmt.Errorf("%w: line not CRLF terminated", ErrProtocol)
	}
	return line[:len(line)-2], nil
}

// parseDouble also handles the infinity spellings RESP3 uses.
func parseDouble(s string) (float64, error) {
	switch s {
	case "inf", "+inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	}
	return strconv.ParseFloat(s, 64)
}

// WriteCommand encodes args as a RESP array of bulk strings, the only request
// form a Redis server accepts.
func WriteCommand(w io.Writer, args ...string) error {
	var b strings.Builder
	b.WriteByte('*')
	b.WriteString(strconv.Itoa(len(args)))
	b.WriteString("\r\n")
	for _, a := range args {
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(len(a)))
		b.WriteString("\r\n")
		b.WriteString(a)
		b.WriteString("\r\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
