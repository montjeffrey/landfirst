package main

import (
	"flag"
	"io"
	"testing"
)

func TestParseArgs(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOK   bool
	}{
		{"no arguments", nil, 0, true},
		{"known flag", []string{"-stdio"}, 0, true},
		{"help is not an error", []string{"-h"}, 0, false},
		{"unknown flag", []string{"-nope"}, 2, false},
		{"stray argument", []string{"extra"}, 2, false},
		{"stray argument after a flag", []string{"-stdio", "extra"}, 2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("serve", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			fs.Bool("stdio", false, "")
			code, ok := parseArgs(fs, tc.args)
			if code != tc.wantCode || ok != tc.wantOK {
				t.Fatalf("parseArgs(%q) = (%d, %v), want (%d, %v)", tc.args, code, ok, tc.wantCode, tc.wantOK)
			}
		})
	}
}
