package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runs the real binary against an isolated data dir.
func TestLockOwnerAndTTLByCLI(t *testing.T) {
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
	errType := func(m map[string]any) any { e, _ := m["error"].(map[string]any); return e["type"] }

	code, m := run("lock", "acquire", "L1", "--ttl", "1m")
	if code != 0 {
		t.Fatalf("acquire exit %d %v", code, m)
	}
	owner := m["lock"].(map[string]any)["owner"].(string)

	code, m = run("lock", "release", "L1", "wrongowner")
	if code != 95 || errType(m) != "lock_not_owned" || m["ok"] != false {
		t.Errorf("wrong-owner release = %d %v", code, m)
	}
	if _, m = run("lock", "list"); m["count"] != float64(1) {
		t.Errorf("lock was released by wrong owner: %v", m)
	}
	if code, m = run("lock", "release", "L1", owner); code != 0 || m["released"] != true {
		t.Errorf("owner release = %d %v", code, m)
	}
	// Releasing a lock that no longer exists stays idempotent.
	if code, m = run("lock", "release", "L1", owner); code != 0 || m["released"] != false {
		t.Errorf("repeat release = %d %v", code, m)
	}
	run("lock", "acquire", "L2", "--ttl", "1m")
	if code, m = run("lock", "release", "L2", "x", "--force"); code != 0 || m["released"] != true {
		t.Errorf("force release = %d %v", code, m)
	}

	for _, ttl := range []string{"0s", "-5s"} {
		code, m = run("lock", "acquire", "L3", "--ttl="+ttl)
		if code != 85 || errType(m) != "invalid_ttl" {
			t.Errorf("--ttl=%s = %d %v", ttl, code, m)
		}
	}
	code, m = run("lock", "acquire", "L4", "--ttl", "banana")
	if code != 80 || errType(m) != "invalid_arguments" {
		t.Errorf("--ttl banana = %d %v", code, m)
	}
	if _, m = run("lock", "list"); m["count"] != float64(0) {
		t.Errorf("invalid ttl created locks: %v", m)
	}
}

func TestFlagHelpAndErrorsByCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bkn")
	if b, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	run := func(args ...string) (int, string, string) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(cmd.Environ(), "BKN_DATA="+filepath.Join(dir, "bkn.db"), "HOME="+dir)
		var so, se strings.Builder
		cmd.Stdout, cmd.Stderr = &so, &se
		code := 0
		var ee *exec.ExitError
		if err := cmd.Run(); errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, so.String(), se.String()
	}
	for _, a := range [][]string{{"lock", "acquire", "--help"}, {"store", "list", "-h"}, {"script", "run", "--help"}} {
		code, so, se := run(a...)
		if code != 0 || !strings.Contains(so+se, "Usage of") {
			t.Errorf("%v = %d %q %q, want exit 0 + usage", a, code, so, se)
		}
	}
	code, _, se := run("lock", "acquire", "k", "--nosuch")
	if code != 80 || !strings.Contains(se, "invalid_arguments") || !strings.Contains(se, "--ttl") || !strings.Contains(se, "--help") {
		t.Errorf("unknown flag = %d %q", code, se)
	}
	code, _, se = run("lock", "acquire", "k", "--ttl", "banana")
	if code != 80 || !strings.Contains(se, "invalid_arguments") {
		t.Errorf("bad ttl = %d %q", code, se)
	}
}
