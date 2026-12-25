package main

import (
	"errors"
	"strings"
	"testing"
)

func TestPrintErrorStripsTerminalSequences(t *testing.T) {
	var out strings.Builder
	printError(&out, errors.New("declined: \x1b]0;title\x07\x1b[31mred\x1b[0m \u202eevil\r\nsecond line"))
	if want := "zut: declined: red evil\nsecond line\n"; out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}
