package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs the real binary: --if is typed (null vs "", 10 vs 10.0) and --where null works.
func TestStorePatchIfTypedByCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bkn")
	if b, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	run := func(args ...string) (int, map[string]any) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(cmd.Environ(), "BKN_DATA="+filepath.Join(dir, "bkn.db"), "HOME="+dir)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		b, err := cmd.Output()
		if len(b) == 0 {
			b = []byte(stderr.String())
		}
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%v: not JSON: %q", args, b)
		}
		return code, m
	}
	run("store", "create", "t/c")
	if code, m := run("store", "put", "t/c", "--id", "a", "--data", `{"name":null,"empty":"","count":10,"status":"open"}`); code != 0 {
		t.Fatalf("put %d %v", code, m)
	}
	for _, c := range []struct {
		cond string
		code int
	}{
		{"name=", 95}, {"name=null", 0}, {"empty=", 0}, {"empty=null", 95},
		{"count=10.0", 0}, {"count=1", 95}, {"count=10", 0}, {"status=open", 0},
	} {
		code, m := run("store", "patch", "t/c", "a", "--data", `{"y":1}`, "--if", c.cond)
		if code != c.code {
			t.Errorf("--if %s = %d %v, want %d", c.cond, code, m, c.code)
		}
	}
	if _, m := run("store", "list", "t/c", "--where", "name=null"); m["count"] != float64(1) {
		t.Errorf("list name=null = %v", m)
	}
}
