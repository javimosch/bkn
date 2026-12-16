package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type daemonEnv struct {
	t    *testing.T
	bin  string
	home string
	port int
}

func newDaemonEnv(t *testing.T) *daemonEnv {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bkn")
	if b, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	e := &daemonEnv{t: t, bin: bin, home: filepath.Join(dir, "home"), port: port}
	_ = os.MkdirAll(e.home, 0o700)
	// Cleanup: resume and kill anything still listening, whoever started it.
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(e.home, "daemon-"+strconv.Itoa(port)+".json")); err == nil {
			if i := strings.Index(string(b), `"pid":`); i >= 0 {
				n, _ := strconv.Atoi(strings.TrimFunc(strings.SplitN(string(b[i+6:]), ",", 2)[0], func(r rune) bool { return r < '0' || r > '9' }))
				if n > 0 {
					_ = syscall.Kill(n, syscall.SIGCONT)
					_ = syscall.Kill(n, syscall.SIGKILL)
				}
			}
		}
	})
	return e
}

func (e *daemonEnv) cmd(args ...string) *exec.Cmd {
	c := exec.Command(e.bin, args...)
	c.Env = append(os.Environ(), "BKN_HOME="+e.home, "HOME="+e.home, "BKN_DATA="+filepath.Join(e.home, "bkn.db"),
		"BKN_ADMIN_TOKEN=")
	return c
}

func (e *daemonEnv) run(args ...string) (int, string) {
	b, err := e.cmd(args...).CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(b)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return 0, string(b)
}

func (e *daemonEnv) url(p string) string { return "http://127.0.0.1:" + strconv.Itoa(e.port) + p }

func (e *daemonEnv) healthy() bool {
	c := &http.Client{Timeout: 700 * time.Millisecond}
	r, err := c.Get(e.url("/_health"))
	if err != nil {
		return false
	}
	r.Body.Close()
	return r.StatusCode == 200
}

func (e *daemonEnv) waitHealthy() {
	for i := 0; i < 50; i++ {
		if e.healthy() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatal("server never became healthy")
}

func (e *daemonEnv) startServe() *exec.Cmd {
	c := e.cmd("serve", "--host", "127.0.0.1", "--port", strconv.Itoa(e.port))
	if err := c.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = c.Process.Kill(); _, _ = c.Process.Wait() })
	e.waitHealthy()
	return c
}

func (e *daemonEnv) shutdown(token string) int {
	req, _ := http.NewRequest("POST", e.url("/_shutdown"), strings.NewReader(""))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	r, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	io.Copy(io.Discard, r.Body)
	r.Body.Close()
	return r.StatusCode
}

func TestShutdownRequiresToken(t *testing.T) {
	e := newDaemonEnv(t)
	c := e.startServe()
	if got := e.shutdown(""); got != 403 {
		t.Fatalf("unauthenticated shutdown = %d, want 403", got)
	}
	if got := e.shutdown("wrong"); got != 403 {
		t.Fatalf("wrong-token shutdown = %d, want 403", got)
	}
	time.Sleep(300 * time.Millisecond)
	if !e.healthy() {
		t.Fatal("server stopped after rejected shutdown")
	}
	tok, err := os.ReadFile(filepath.Join(e.home, "shutdown-"+strconv.Itoa(e.port)+".token"))
	if err != nil || len(tok) == 0 {
		t.Fatalf("token not written: %v", err)
	}
	if got := e.shutdown(string(tok)); got != 200 {
		t.Fatalf("authenticated shutdown = %d", got)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not exit after authenticated shutdown")
	}
}

func TestServeFailsClosedWithoutTokenStorage(t *testing.T) {
	e := newDaemonEnv(t)
	// BKN_HOME is a file, so the token cannot be stored.
	bad := filepath.Join(e.home, "afile")
	_ = os.WriteFile(bad, nil, 0o600)
	c := e.cmd("serve", "--port", strconv.Itoa(e.port))
	c.Env = append(c.Env, "BKN_HOME="+bad)
	b, err := c.CombinedOutput()
	if err == nil {
		t.Fatalf("serve started without token storage: %s", b)
	}
}

func TestDaemonStopRefusesUnmanaged(t *testing.T) {
	e := newDaemonEnv(t)
	e.startServe()
	code, out := e.run("daemon", "stop", "--port", strconv.Itoa(e.port))
	if code != 110 {
		t.Fatalf("stop unmanaged = %d %s, want 110", code, out)
	}
	if !e.healthy() {
		t.Fatal("unmanaged server was stopped")
	}
}

func TestDaemonLifecycleAndStatusExit(t *testing.T) {
	e := newDaemonEnv(t)
	p := strconv.Itoa(e.port)
	code, out := e.run("daemon", "status", "--port", p)
	if code != 3 || !strings.Contains(out, `"running":false`) {
		t.Fatalf("status stopped = %d %s, want 3 + JSON", code, out)
	}
	if code, out = e.run("daemon", "start", "--port", p); code != 0 {
		t.Fatalf("start = %d %s", code, out)
	}
	if code, out = e.run("daemon", "status", "--port", p); code != 0 || !strings.Contains(out, `"running":true`) {
		t.Fatalf("status running = %d %s", code, out)
	}
	for i := 0; i < 2; i++ { // second stop proves idempotence
		code, out = e.run("daemon", "stop", "--port", p)
		if code != 0 || !strings.Contains(out, `"daemon":"stopped"`) {
			t.Fatalf("stop #%d = %d %s", i, code, out)
		}
	}
	if e.healthy() {
		t.Fatal("daemon still up after stop")
	}
}

func TestDaemonStopHungExits110(t *testing.T) {
	e := newDaemonEnv(t)
	p := strconv.Itoa(e.port)
	if code, out := e.run("daemon", "start", "--port", p); code != 0 {
		t.Fatalf("start = %d %s", code, out)
	}
	rec := filepath.Join(e.home, "daemon-"+p+".json")
	b, err := os.ReadFile(rec)
	if err != nil {
		t.Fatalf("no record: %v", err)
	}
	var pid int
	for _, f := range strings.FieldsFunc(string(b), func(r rune) bool { return r == ',' || r == '{' || r == '}' }) {
		if strings.HasPrefix(f, `"pid":`) {
			pid, _ = strconv.Atoi(strings.TrimPrefix(f, `"pid":`))
		}
	}
	if pid == 0 {
		t.Fatalf("pid not in record %s", b)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGCONT); _ = syscall.Kill(pid, syscall.SIGKILL) }()
	code, out := e.run("daemon", "stop", "--port", p)
	if code != 110 {
		t.Fatalf("stop hung = %d %s, want 110", code, out)
	}
	if _, err := os.Stat(rec); err != nil {
		t.Fatal("record was removed for a hung daemon")
	}
	_ = syscall.Kill(pid, syscall.SIGCONT)
	if code, out = e.run("daemon", "stop", "--port", p); code != 0 {
		t.Fatalf("stop after resume = %d %s", code, out)
	}
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestTwoDaemonsAndPlainServeKeepSeparateTokens(t *testing.T) {
	e := newDaemonEnv(t)
	pa, pb, pc := strconv.Itoa(e.port), strconv.Itoa(freePort(t)), strconv.Itoa(freePort(t))
	t.Cleanup(func() { e.run("daemon", "stop", "--port", pa); e.run("daemon", "stop", "--port", pb) })
	for _, p := range []string{pa, pb} {
		if code, out := e.run("daemon", "start", "--port", p); code != 0 {
			t.Fatalf("start %s = %d %s", p, code, out)
		}
	}
	// A plain serve on a third port must not disturb either daemon's token.
	plain := e.cmd("serve", "--host", "127.0.0.1", "--port", pc)
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Process.Kill(); _, _ = plain.Process.Wait() })
	time.Sleep(500 * time.Millisecond)
	// A serve that loses the port race must not clobber the owner's token.
	if b, err := e.cmd("serve", "--host", "127.0.0.1", "--port", pa).CombinedOutput(); err == nil {
		t.Fatalf("second serve on a taken port succeeded: %s", b)
	}
	for _, p := range []string{pa, pb} {
		if code, out := e.run("daemon", "stop", "--port", p); code != 0 {
			t.Fatalf("stop %s = %d %s", p, code, out)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, "shutdown-"+pa+".token")); err == nil {
		t.Error("token file left behind after stop")
	}
	if code, out := e.run("daemon", "stop", "--port", pc); code != 110 {
		t.Fatalf("plain serve stop = %d %s, want 110", code, out)
	}
}

func TestStaleRecordWithForeignPidIsNotHung(t *testing.T) {
	e := newDaemonEnv(t)
	sleep := exec.Command("sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleep.Process.Kill(); _, _ = sleep.Process.Wait() }()
	p := strconv.Itoa(e.port)
	rec := filepath.Join(e.home, "daemon-"+p+".json")
	_ = os.WriteFile(rec, []byte(`{"pid":`+strconv.Itoa(sleep.Process.Pid)+`,"host":"127.0.0.1","port":`+p+`}`), 0o600)
	code, out := e.run("daemon", "stop", "--port", p)
	if code != 0 {
		t.Fatalf("stop with foreign-pid record = %d %s, want 0", code, out)
	}
	if _, err := os.Stat(rec); err == nil {
		t.Error("stale record not removed")
	}
	if err := sleep.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unrelated process was signaled/killed: %v", err)
	}
}
