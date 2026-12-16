// Package daemon implements cli-daemon-spec v1.0 process lifecycle:
// start / stop / status built on GET /_health and POST /_shutdown.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/javimosch/bkn/internal/server"
	"github.com/javimosch/bkn/internal/update"
)

// Status is what a health probe learned about a daemon.
type Status struct {
	Running bool   `json:"running"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	PID     int    `json:"pid,omitempty"`
	URL     string `json:"url"`
}

func baseURL(host string, port int) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// LogPath is where a detached daemon's stdio goes.
func LogPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "bkn-daemon.log"
	}
	return filepath.Join(home, ".bkn", "daemon.log")
}

// Probe asks /_health whether a daemon is up. It never retries internally.
func Probe(host string, port int) Status {
	st := Status{Host: host, Port: port, URL: baseURL(host, port)}
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(st.URL + "/_health")
	if err != nil {
		return st
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return st
	}
	var body struct {
		OK  bool `json:"ok"`
		PID int  `json:"pid"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return st
	}
	st.Running = body.OK
	st.PID = body.PID
	return st
}

// Start launches `bkn serve` detached and polls until it is healthy.
// It is idempotent: an already-running daemon is reported, not duplicated.
func Start(host string, port int) (Status, error) {
	if st := Probe(host, port); st.Running {
		return st, nil
	}

	self, err := os.Executable()
	if err != nil {
		return Status{}, err
	}
	logPath := LogPath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return Status{}, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Status{}, err
	}
	defer logFile.Close()

	cmd := exec.Command(self, "serve", "--host", host, "--port", strconv.Itoa(port))
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	detach(cmd) // platform-specific: new session, survives the parent
	if err := cmd.Start(); err != nil {
		return Status{}, err
	}
	_ = cmd.Process.Release()

	// Poll for health rather than sleeping a fixed interval: a bad config
	// should surface as a timeout with a log path, not a false success.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := Probe(host, port); st.Running {
			if err := writeRecord(st); err != nil {
				return st, err
			}
			return st, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return Status{Host: host, Port: port, URL: baseURL(host, port)},
		fmt.Errorf("daemon did not become healthy within 5s; see %s", logPath)
}

// ErrUnmanaged means a server answers on the port but `daemon start` did not
// launch it, so `daemon stop` refuses to touch it.
var ErrUnmanaged = errors.New("a bkn server is listening but was not started by `bkn daemon start`; refusing to stop it")

// ErrHung means the managed daemon process is alive but not answering health.
var ErrHung = errors.New("daemon process is alive but not answering health; record kept")

// record is the proof that `daemon start` launched the process on a port.
type record struct {
	PID  int    `json:"pid"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

func recordPath(port int) string {
	return filepath.Join(update.Home(), "daemon-"+strconv.Itoa(port)+".json")
}

func writeRecord(st Status) error {
	if err := os.MkdirAll(filepath.Dir(recordPath(st.Port)), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(record{PID: st.PID, Host: st.Host, Port: st.Port})
	return os.WriteFile(recordPath(st.Port), b, 0o600)
}

func readRecord(port int) (record, bool) {
	var r record
	b, err := os.ReadFile(recordPath(port))
	if err != nil || json.Unmarshal(b, &r) != nil || r.PID <= 0 {
		return r, false
	}
	return r, true
}

// isOurDaemon reports whether pid is a live `bkn serve` on this port. A pid
// that is gone, foreign (EPERM) or reused by an unrelated process is not.
func isOurDaemon(pid, port int) bool {
	p, err := os.FindProcess(pid)
	if err != nil || p.Signal(syscall.Signal(0)) != nil {
		return false // dead, or EPERM: alive but not ours
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return true // no /proc: cannot verify, assume the record is right
	}
	return argvIsDaemon(strings.Split(strings.TrimRight(string(b), "\x00"), "\x00"), port)
}

// argvIsDaemon matches a `bkn serve` argv on exactly this port, as tokens, so
// 4795 never matches 47951 and `--port=N` works.
func argvIsDaemon(argv []string, port int) bool {
	ps := strconv.Itoa(port)
	if len(argv) == 0 || !strings.Contains(filepath.Base(argv[0]), "bkn") {
		return false
	}
	serve, portOK := false, false
	for i, a := range argv[1:] {
		switch {
		case a == "serve":
			serve = true
		case a == "--port" && i+2 < len(argv) && argv[i+2] == ps:
			portOK = true
		case a == "--port="+ps:
			portOK = true
		}
	}
	return serve && portOK
}

// Stop asks a managed daemon to exit. Stopping a stopped daemon is a success
// (false, nil). An unmanaged listener yields ErrUnmanaged; a live but silent
// managed process yields ErrHung and its record is kept.
func Stop(host string, port int) (bool, error) {
	st := Probe(host, port)
	rec, managed := readRecord(port)
	if !st.Running {
		if managed && isOurDaemon(rec.PID, port) {
			return false, ErrHung
		}
		if managed {
			_ = os.Remove(recordPath(port)) // stale: the process is gone
		}
		_ = os.Remove(server.TokenPath(port)) // stale token of a dead server
		return false, nil
	}
	if !managed || rec.PID != st.PID {
		return false, ErrUnmanaged
	}
	req, err := http.NewRequest(http.MethodPost, st.URL+"/_shutdown", nil)
	if err != nil {
		return false, err
	}
	tok, err := os.ReadFile(server.TokenPath(port))
	if err != nil || strings.TrimSpace(string(tok)) == "" {
		return false, fmt.Errorf("shutdown needs the token at %s: %v", server.TokenPath(port), err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("shutdown refused: HTTP %d", resp.StatusCode)
	}
	for i := 0; i < 30; i++ {
		if !Probe(host, port).Running {
			_ = os.Remove(recordPath(port))
			return true, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, fmt.Errorf("daemon accepted shutdown but is still answering health")
}
