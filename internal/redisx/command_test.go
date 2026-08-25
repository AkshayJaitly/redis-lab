package redisx

import (
	"errors"
	"reflect"
	"testing"
)

func TestTokenize(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{`GET foo`, []string{"GET", "foo"}},
		{`  SET   a   b  `, []string{"SET", "a", "b"}},
		{`SET key "hello world"`, []string{"SET", "key", "hello world"}},
		{`SET key 'single quoted'`, []string{"SET", "key", "single quoted"}},
		{`SET key ""`, []string{"SET", "key", ""}},
		{`SET key "line\nbreak"`, []string{"SET", "key", "line\nbreak"}},
		{`SET key "tab\there"`, []string{"SET", "key", "tab\there"}},
		{`SET key "quote\"inside"`, []string{"SET", "key", `quote"inside`}},
		{`SET key "\x41\x42"`, []string{"SET", "key", "AB"}},
		{`SET key 'it\'s'`, []string{"SET", "key", "it's"}},
		{`HSET h f "v with spaces" g v2`, []string{"HSET", "h", "f", "v with spaces", "g", "v2"}},
	}

	for _, tt := range tests {
		got, err := Tokenize(tt.in)
		if err != nil {
			t.Errorf("Tokenize(%q): %v", tt.in, err)
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Tokenize(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestTokenizeErrors(t *testing.T) {
	for _, in := range []string{``, `   `, `SET key "unbalanced`, `SET key 'unbalanced`} {
		if _, err := Tokenize(in); err == nil {
			t.Errorf("Tokenize(%q) succeeded, want error", in)
		}
	}
}

func TestCheckReadOnlyMode(t *testing.T) {
	allowed := [][]string{{"GET", "k"}, {"SCAN", "0"}, {"INFO"}, {"ZRANGE", "z", "0", "-1"}, {"CONFIG", "GET", "maxmemory"}}
	for _, args := range allowed {
		if err := Check(ModeReadOnly, args); err != nil {
			t.Errorf("Check(readonly, %q) = %v, want nil", args, err)
		}
	}

	refused := [][]string{{"SET", "k", "v"}, {"DEL", "k"}, {"FLUSHDB"}, {"CONFIG", "SET", "maxmemory", "0"}}
	for _, args := range refused {
		if err := Check(ModeReadOnly, args); err == nil {
			t.Errorf("Check(readonly, %q) = nil, want refusal", args)
		}
	}
}

func TestCheckReadWriteMode(t *testing.T) {
	if err := Check(ModeReadWrite, []string{"SET", "k", "v"}); err != nil {
		t.Errorf("SET refused in readwrite: %v", err)
	}
	for _, args := range [][]string{{"FLUSHALL"}, {"SHUTDOWN"}, {"CONFIG", "SET", "appendonly", "no"}, {"DEBUG", "SLEEP", "1"}} {
		if err := Check(ModeReadWrite, args); err == nil {
			t.Errorf("Check(readwrite, %q) = nil, want refusal", args)
		}
	}
}

func TestCheckUnrestrictedStillRefusesBlocking(t *testing.T) {
	if err := Check(ModeUnrestricted, []string{"FLUSHALL"}); err != nil {
		t.Errorf("FLUSHALL refused in unrestricted: %v", err)
	}
	// Blocking commands would park a pooled connection indefinitely.
	for _, args := range [][]string{{"BLPOP", "q", "0"}, {"SUBSCRIBE", "ch"}, {"MONITOR"}} {
		if err := Check(ModeUnrestricted, args); err == nil {
			t.Errorf("Check(unrestricted, %q) = nil, want refusal", args)
		}
	}
}

func TestCheckIsCaseInsensitive(t *testing.T) {
	if err := Check(ModeReadOnly, []string{"get", "k"}); err != nil {
		t.Errorf("lowercase get refused: %v", err)
	}
	if err := Check(ModeReadWrite, []string{"flushdb"}); err == nil {
		t.Error("lowercase flushdb allowed, want refusal")
	}
}

func TestCheckRefusalCarriesDetail(t *testing.T) {
	err := Check(ModeReadOnly, []string{"SET", "k", "v"})
	var refused *ErrRefused
	if !errors.As(err, &refused) {
		t.Fatalf("got %T, want *ErrRefused", err)
	}
	if refused.Command != "SET" || refused.Mode != ModeReadOnly {
		t.Errorf("got %+v", refused)
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{
		"readonly": ModeReadOnly, "READWRITE": ModeReadWrite,
		"": ModeReadWrite, " unrestricted ": ModeUnrestricted,
	} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseMode("yolo"); err == nil {
		t.Error("ParseMode(yolo) succeeded, want error")
	}
}
