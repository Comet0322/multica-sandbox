package main

import (
	"bytes"
	"strings"
	"testing"
)

func setBuild(t *testing.T, v, c string) {
	t.Helper()
	oldV, oldC := version, commit
	t.Cleanup(func() { version, commit = oldV, oldC })
	version, commit = v, c
}

func TestPrintVersion(t *testing.T) {
	setBuild(t, "v0.1.0", "abc1234")
	for _, arg := range []string{"-version", "--version", "version"} {
		var out bytes.Buffer
		if !printVersion(&out, []string{arg}) {
			t.Fatalf("%q not answered", arg)
		}
		if got, want := out.String(), "sandbox-manager v0.1.0 (commit abc1234)\n"; got != want {
			t.Fatalf("%q printed %q, want %q", arg, got, want)
		}
	}
	for _, args := range [][]string{nil, {"-help"}, {"-version", "x"}} {
		var out bytes.Buffer
		if printVersion(&out, args) || out.Len() != 0 {
			t.Fatalf("%q answered as a version request", args)
		}
	}
}

func TestVersionLineWithoutBuildStamps(t *testing.T) {
	setBuild(t, "dev", "")
	if got := versionLine(); !strings.HasPrefix(got, "sandbox-manager dev (commit ") {
		t.Fatalf("got %q", got)
	}
}
