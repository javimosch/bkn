package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// store put must not create a collection: a mistyped ref used to succeed
// silently and write data where nobody would look.
func TestStorePutRequiresCollectionCLI(t *testing.T) {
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
		_ = json.Unmarshal(b, &m)
		return code, m
	}
	run("store", "create", "t/c")
	for _, extra := range [][]string{nil, {"--if-absent"}} {
		args := append([]string{"store", "put", "t/cc", "--id", "a", "--data", `{"count":1}`}, extra...)
		code, m := run(args...)
		e, _ := m["error"].(map[string]any)
		if code != 92 || e["type"] != "no_collection" {
			t.Fatalf("%v = %d %v, want 92 no_collection", args, code, m)
		}
		sug, _ := json.Marshal(e["suggestions"])
		if !strings.Contains(string(sug), "bkn store create t/cc") || !strings.Contains(string(sug), "t/c?") {
			t.Errorf("suggestions = %s", sug)
		}
	}
	if _, m := run("store", "collections"); m["count"] != float64(1) {
		t.Errorf("failed put created a collection: %v", m)
	}
	if code, m := run("store", "put", "t/c", "--id", "a", "--data", `{"count":1}`); code != 0 {
		t.Errorf("put to existing = %d %v", code, m)
	}
	if code, _ := run("store", "put", "--help"); code != 0 {
		t.Errorf("put --help exit %d", code)
	}
}
