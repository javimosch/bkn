package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs the real binary: Fail exits the process, so exit codes are the contract.
func TestStoreListLimitAndOrderByCLI(t *testing.T) {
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
			b = []byte(stderr.String()) // typed errors are written to stderr
		}
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return code, m
	}
	for i := 0; i < 2; i++ {
		if code, _ := run("store", "put", "t/c", "--data", `{"n":1}`); code != 0 {
			t.Fatalf("put exit %d", code)
		}
	}
	for _, a := range []string{"--limit=-1", "--offset=-1"} {
		code, m := run("store", "list", "t/c", a)
		e, _ := m["error"].(map[string]any)
		if code != 85 || e["type"] != "invalid_page" {
			t.Errorf("%s = exit %d %v, want 85 invalid_page", a, code, m)
		}
	}
	code, m := run("store", "list", "t/c", "--limit=0")
	if code != 0 || m["count"] != float64(0) || m["total"] != float64(2) {
		t.Errorf("--limit=0 = exit %d %v", code, m)
	}
	code, m = run("store", "list", "t/c", "--order-by=nosuch")
	w, _ := m["warnings"].([]any)
	if code != 0 || len(w) != 1 || !strings.Contains(w[0].(string), "nosuch") {
		t.Errorf("--order-by=nosuch = exit %d %v", code, m)
	}
}
