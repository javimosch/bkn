package main

import (
	"strings"
	"testing"
)

func TestScriptShapeHint(t *testing.T) {
	for _, m := range []string{
		"SyntaxError: SyntaxError: (anonymous): Line 1:1 Illegal return statement",
		"script must define a top-level function main(input); nothing else is called",
	} {
		if h := scriptShapeHint(m); !strings.Contains(h, "function main(input)") {
			t.Errorf("no hint for %q: %q", m, h)
		}
	}
	if h := scriptShapeHint("ReferenceError: x is not defined"); h != "" {
		t.Errorf("unexpected hint %q", h)
	}
}
