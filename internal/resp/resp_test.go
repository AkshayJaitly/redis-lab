package resp

import (
	"math"
	"strings"
	"testing"
)

func decode(t *testing.T, wire string) Value {
	t.Helper()
	v, err := NewReader(strings.NewReader(wire)).ReadValue()
	if err != nil {
		t.Fatalf("ReadValue(%q): %v", wire, err)
	}
	return v
}

func TestReadScalars(t *testing.T) {
	tests := []struct {
		name string
		wire string
		want Value
	}{
		{"simple string", "+OK\r\n", Value{Kind: KindSimpleString, Str: "OK"}},
		{"error", "-ERR nope\r\n", Value{Kind: KindError, Str: "ERR nope"}},
		{"integer", ":42\r\n", Value{Kind: KindInteger, Int: 42}},
		{"negative integer", ":-7\r\n", Value{Kind: KindInteger, Int: -7}},
		{"bulk", "$5\r\nhello\r\n", Value{Kind: KindBulk, Str: "hello"}},
		{"empty bulk", "$0\r\n\r\n", Value{Kind: KindBulk, Str: ""}},
		{"null bulk", "$-1\r\n", Value{Kind: KindBulk, Null: true}},
		{"resp3 null", "_\r\n", Value{Kind: KindNull, Null: true}},
		{"boolean true", "#t\r\n", Value{Kind: KindBoolean, Bool: true}},
		{"boolean false", "#f\r\n", Value{Kind: KindBoolean, Bool: false}},
		{"double", ",3.25\r\n", Value{Kind: KindDouble, Float: 3.25}},
		{"big number", "(123456789\r\n", Value{Kind: KindBigNumber, Str: "123456789"}},
		{"blob error", "!9\r\nERR wrong\r\n", Value{Kind: KindBlobError, Str: "ERR wrong"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decode(t, tt.wire)
			if got.Kind != tt.want.Kind || got.Str != tt.want.Str ||
				got.Int != tt.want.Int || got.Float != tt.want.Float ||
				got.Bool != tt.want.Bool || got.Null != tt.want.Null {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestBulkPreservesBinary(t *testing.T) {
	// A bulk string may contain CRLF; the length prefix is authoritative.
	v := decode(t, "$7\r\na\r\nb\r\nc\r\n")
	if v.Str != "a\r\nb\r\nc" {
		t.Errorf("got %q, want %q", v.Str, "a\r\nb\r\nc")
	}
}

func TestVerbatimStripsFormatHint(t *testing.T) {
	v := decode(t, "=15\r\ntxt:hello world\r\n")
	if v.Str != "hello world" {
		t.Errorf("got %q, want %q", v.Str, "hello world")
	}
}

func TestReadArray(t *testing.T) {
	v := decode(t, "*3\r\n$3\r\nfoo\r\n:7\r\n$-1\r\n")
	if v.Kind != KindArray || len(v.Elems) != 3 {
		t.Fatalf("got kind %q with %d elems", rune(v.Kind), len(v.Elems))
	}
	if got := v.Strings(); got[0] != "foo" || got[1] != "7" || got[2] != "" {
		t.Errorf("Strings() = %q", got)
	}
}

func TestReadNestedArray(t *testing.T) {
	v := decode(t, "*2\r\n*2\r\n$1\r\na\r\n$1\r\nb\r\n:9\r\n")
	if len(v.Elems) != 2 || len(v.Elems[0].Elems) != 2 {
		t.Fatalf("bad nesting: %+v", v)
	}
	if v.Elems[0].Elems[1].Str != "b" {
		t.Errorf("inner[1] = %q, want b", v.Elems[0].Elems[1].Str)
	}
}

func TestReadNullArray(t *testing.T) {
	v := decode(t, "*-1\r\n")
	if !v.Null || v.Kind != KindArray {
		t.Errorf("got %+v, want null array", v)
	}
}

func TestReadMapFlattens(t *testing.T) {
	v := decode(t, "%2\r\n$3\r\nfoo\r\n:1\r\n$3\r\nbar\r\n:2\r\n")
	if v.Kind != KindMap || len(v.Elems) != 4 {
		t.Fatalf("got kind %q with %d elems, want map with 4", rune(v.Kind), len(v.Elems))
	}
	got := v.Strings()
	want := []string{"foo", "1", "bar", "2"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("elem %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestReadInfinity(t *testing.T) {
	if v := decode(t, ",inf\r\n"); !math.IsInf(v.Float, 1) {
		t.Errorf("+inf decoded as %v", v.Float)
	}
	if v := decode(t, ",-inf\r\n"); !math.IsInf(v.Float, -1) {
		t.Errorf("-inf decoded as %v", v.Float)
	}
}

func TestReadRejectsGarbage(t *testing.T) {
	for _, wire := range []string{"?bogus\r\n", ":notanumber\r\n", "$abc\r\n", "+missing-crlf\n"} {
		if _, err := NewReader(strings.NewReader(wire)).ReadValue(); err == nil {
			t.Errorf("ReadValue(%q) succeeded, want error", wire)
		}
	}
}

func TestWriteCommand(t *testing.T) {
	var b strings.Builder
	if err := WriteCommand(&b, "SET", "key", "a b"); err != nil {
		t.Fatal(err)
	}
	want := "*3\r\n$3\r\nSET\r\n$3\r\nkey\r\n$3\r\na b\r\n"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

func TestWriteThenReadRoundTrip(t *testing.T) {
	var b strings.Builder
	args := []string{"HSET", "h", "field", "value with \r\n inside"}
	if err := WriteCommand(&b, args...); err != nil {
		t.Fatal(err)
	}
	v := decode(t, b.String())
	got := v.Strings()
	for i := range args {
		if got[i] != args[i] {
			t.Errorf("arg %d = %q, want %q", i, got[i], args[i])
		}
	}
}

func TestErrIsSurfacedAsGoError(t *testing.T) {
	v := decode(t, "-WRONGTYPE bad\r\n")
	if err := v.Err(); err == nil || err.Error() != "WRONGTYPE bad" {
		t.Errorf("Err() = %v, want WRONGTYPE bad", err)
	}
	if err := decode(t, "+OK\r\n").Err(); err != nil {
		t.Errorf("Err() on OK = %v, want nil", err)
	}
}
