// Package server exposes the primitives over HTTP and implements the
// cli-daemon-spec v1.0 lifecycle endpoints.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/javimosch/bkn/internal/access"
	"github.com/javimosch/bkn/internal/auth"
	"github.com/javimosch/bkn/internal/cron"
	"github.com/javimosch/bkn/internal/events"
	"github.com/javimosch/bkn/internal/files"
	"github.com/javimosch/bkn/internal/guide"
	"github.com/javimosch/bkn/internal/hooks"
	"github.com/javimosch/bkn/internal/kv"
	"github.com/javimosch/bkn/internal/script"
	"github.com/javimosch/bkn/internal/store"
	"github.com/javimosch/bkn/internal/update"
)

// Config configures a serve run.
type Config struct {
	Host    string
	Port    int
	Version string
}

// Server wires the primitives to HTTP routes.
type Server struct {
	cfg           Config
	st            *store.Store
	kv            *kv.KV
	reg           *script.Registry
	runner        *script.Runner
	auth          *auth.Auth
	files         *files.Store
	events        *events.Log
	cron          *cron.Registry
	scheduler     *cron.Scheduler
	hooks         *hooks.Registry
	dispatcher    *hooks.Dispatcher
	hookLimit     *hookLimiter
	feedbackLimit *hookLimiter
	throttle      *loginThrottle
	token         string // shutdown token, non-empty only when bound off-loopback
	admin         string // BKN_ADMIN_TOKEN, gates every non-public route
	srv           *http.Server
}

// IsLoopback reports whether host addresses only the local machine.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// TokenPath is where the shutdown token is written so `daemon stop` can read
// it. It resolves through the tool's home directory rather than hardcoding
// ~/.bkn, so a deployment that relocates BKN_HOME does not scatter one file
// outside it.
func TokenPath(port int) string {
	return filepath.Join(update.Home(), "shutdown-"+strconv.Itoa(port)+".token")
}

// writeToken stores the shutdown token for this port (dir 0700, file 0600).
// It runs only after the listen succeeded, so a second serve that loses the
// port race cannot clobber the token of the daemon that owns it.
func (s *Server) writeToken() error {
	p := TokenPath(s.cfg.Port)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s.token), 0o600)
}

// New builds a Server, enforcing the bind-safety rules before anything listens.
func New(cfg Config, st *store.Store, k *kv.KV, reg *script.Registry, runner *script.Runner, a *auth.Auth, f *files.Store, e *events.Log,
	cronReg *cron.Registry, scheduler *cron.Scheduler,
	hookReg *hooks.Registry, dispatcher *hooks.Dispatcher) (*Server, error) {
	s := &Server{
		cfg: cfg, st: st, kv: k, reg: reg, runner: runner, auth: a, files: f,
		events: e, cron: cronReg, scheduler: scheduler,
		hooks: hookReg, dispatcher: dispatcher,
		hookLimit: newHookLimiter(), feedbackLimit: newHookLimiter(),
		throttle: newLoginThrottle(), admin: os.Getenv("BKN_ADMIN_TOKEN"),
	}

	if !IsLoopback(cfg.Host) && s.admin == "" {
		return nil, errors.New("refusing to bind " + cfg.Host + " without BKN_ADMIN_TOKEN set")
	}
	// cli-daemon-spec §3: shutdown is always token-protected, loopback or
	// not. Fail closed: if the token cannot be stored for `daemon stop` to
	// read, refuse to start rather than serve an unprotected shutdown.
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	s.token = hex.EncodeToString(buf)
	return s, nil
}

// --- helpers --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeJSONNoType(w, status, v)
}

// writeJSONNoType encodes without touching Content-Type, for callers that
// have already chosen one.
func writeJSONNoType(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"ok":    false,
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if after, ok := strings.CutPrefix(h, "Bearer "); ok {
		return after
	}
	return ""
}

// proxied reports that a request reached us through a reverse proxy rather
// than directly.
//
// This is the difference between a safe deployment and an open one. The
// loopback exemption below reasons that only a co-resident process can reach
// 127.0.0.1 — true of a laptop, false the moment nginx, Caddy or Traefik
// listens publicly and forwards to a loopback-bound backend, which is the
// standard way to deploy this. A forwarded request is not a local one, so it
// never gets the exemption.
func proxied(r *http.Request) bool {
	for _, header := range []string{"X-Forwarded-For", "X-Forwarded-Host",
		"X-Real-Ip", "Forwarded", "X-Forwarded-Proto"} {
		if r.Header.Get(header) != "" {
			return true
		}
	}
	return false
}

// authed gates every route that is not explicitly public. With no admin token
// configured, a directly-reached loopback server is open (the single-user dev
// default); an off-loopback one never reaches here because New refuses to
// build it.
func (s *Server) authed(r *http.Request) bool {
	if s.admin == "" {
		return IsLoopback(s.cfg.Host) && !proxied(r)
	}
	return subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.admin)) == 1
}

func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			writeErr(w, http.StatusForbidden, "not_authenticated", "missing or invalid bearer token")
			return
		}
		next(w, r)
	}
}

func decodeBody(r *http.Request) (map[string]any, error) {
	var m map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// --- routes ---------------------------------------------------------------

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	// cli-daemon-spec: health is open so a broken auth config is still probeable.
	mux.HandleFunc("GET /_health", s.handleHealth)
	mux.HandleFunc("POST /_shutdown", s.handleShutdown)

	// cli-guide-spec: the guide is documentation, so it is public.
	mux.HandleFunc("GET /guide", func(w http.ResponseWriter, r *http.Request) {
		body, err := guide.Body(s.cfg.Version)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": "1.0", "guide": body})
	})
	mux.HandleFunc("GET /llms.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, guide.LLMsTxt(s.cfg.Version))
	})

	// Store routes are authorized by the collection's declared policy rather
	// than by the admin token alone. An undeclared collection is admin-only,
	// so this is the same gate it always was until somebody says otherwise.
	mux.HandleFunc("GET /v1/collections", s.guard(s.collectionList))
	mux.HandleFunc("PUT /v1/store/{ns}/{coll}", s.guard(s.collectionDeclare))
	mux.HandleFunc("GET /v1/store/{ns}/{coll}", s.policed("read", s.storeList))
	mux.HandleFunc("POST /v1/store/{ns}/{coll}", s.policed("create", s.storePut))
	mux.HandleFunc("GET /v1/store/{ns}/{coll}/{id}", s.policed("read", s.storeGet))
	mux.HandleFunc("PATCH /v1/store/{ns}/{coll}/{id}", s.policed("update", s.storePatch))
	mux.HandleFunc("DELETE /v1/store/{ns}/{coll}/{id}", s.policed("delete", s.storeDelete))

	s.authRoutes(mux)
	s.filesRoutes(mux)
	s.eventsRoutes(mux)
	s.hooksRoutes(mux)
	s.lifecycleRoutes(mux)

	mux.HandleFunc("GET /v1/script", s.guard(s.scriptList))
	mux.HandleFunc("POST /v1/script/{name}/run", s.scriptRun)
	mux.HandleFunc("GET /v1/script/{name}/runs", s.guard(s.scriptRuns))

	mux.HandleFunc("GET /v1/kv", s.kvList)
	mux.HandleFunc("GET /v1/kv/{key}", s.kvGet)
	mux.HandleFunc("POST /v1/kv/{key}", s.guard(s.kvSet))
	mux.HandleFunc("DELETE /v1/kv/{key}", s.guard(s.kvDelete))

	return withCORS(corsOrigins(), mux)
}

// handleHealth reports liveness, and means it.
//
// Answering 200 because the listener is up says only that Go is running. This
// process is useless without its datastore, so the check touches it - with a
// trivial query and a hard deadline, because a liveness probe that can hang is
// worse than one that lies.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()

	if err := s.st.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok": false, "service": "bkn", "pid": os.Getpid(), "reason": "datastore unreachable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "service": "bkn", "pid": os.Getpid(),
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if s.token == "" || subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.token)) != 1 {
		writeErr(w, http.StatusForbidden, "not_authenticated", "shutdown requires the daemon token (Authorization: Bearer)")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopping": true})
	if f, ok := w.(http.Flusher); ok {
		f.Flush() // the response must land before the process goes away
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(ctx)
	}()
}

func isOp(candidate string) bool {
	for _, op := range store.Ops() {
		if op == candidate {
			return true
		}
	}
	return false
}

func parseRef(w http.ResponseWriter, r *http.Request) (store.Ref, bool) {
	ref, err := store.ParseRef(r.PathValue("ns") + "/" + r.PathValue("coll"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_arguments", err.Error())
		return store.Ref{}, false
	}
	return ref, true
}

func (s *Server) storeList(w http.ResponseWriter, r *http.Request, ref store.Ref, d access.Decision) {
	q := r.URL.Query()
	// The scope filter goes in first, so a caller-supplied filter on the same
	// field narrows the page further and can never widen it: the filters are
	// ANDed, and there is no OR to escape through.
	filters := d.Filter()
	for field, vals := range q {
		switch field {
		case "limit", "offset", "order_by", "order", "by", "by_limit":
			continue
		}
		// A query parameter may carry an operator: ?price=gt:20
		f := store.Filter{Field: field, Op: store.OpEq, Value: vals[0]}
		if op, value, ok := strings.Cut(vals[0], ":"); ok && isOp(op) {
			f.Op = store.Op(op)
			f.Value = value
			if f.Op == store.OpIn {
				f.Values = strings.Split(value, ",")
			}
		}
		filters = append(filters, f)
	}
	// ?by=<field> asks a different question of the same collection: how many
	// documents in each group, rather than which documents. The reserved
	// parameter names above already work this way for limit and order_by.
	if by := q.Get("by"); by != "" {
		byLimit, _ := strconv.Atoi(q.Get("by_limit"))
		rollup, err := s.st.CountBy(ref, filters, by, byLimit)
		if errors.Is(err, store.ErrBadGroupBy) {
			writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "storage_error", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "collection": ref.String(), "by": rollup.By,
			"total": rollup.Total, "groups": rollup.Groups,
			"truncated": rollup.Truncated(), "buckets": rollup.Buckets,
		})
		return
	}

	limit, offset := 0, 0
	limitSet := q.Get("limit") != ""
	for name, dst := range map[string]*int{"limit": &limit, "offset": &offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "validation_error", name+" must be an integer, got "+v)
				return
			}
			*dst = n
		}
	}
	if err := store.ValidatePage(limit, offset); err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	recs := []store.Record{}
	if limit > 0 || !limitSet { // explicit limit=0 is an empty page
		var err error
		recs, err = s.st.List(ref, store.ListOptions{
			Filters: filters, OrderBy: q.Get("order_by"),
			Desc:  q.Get("order") != "asc",
			Limit: limit, Offset: offset,
		})
		if err != nil {
			writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
			return
		}
	}
	warnings := []string{}
	if unknown, err := s.st.UnknownOrderField(ref, q.Get("order_by")); err == nil && unknown {
		warnings = append(warnings, "order_by field \""+q.Get("order_by")+"\" is not set on any record; records are NOT sorted by it")
	}
	total, err := s.st.Count(ref, filters)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "collection": ref.String(), "count": len(recs),
		"total": total, "records": recs, "warnings": warnings,
	})
}

func (s *Server) storePut(w http.ResponseWriter, r *http.Request, ref store.Ref, d access.Decision) {
	doc, err := decodeBody(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "body must be a JSON object")
		return
	}
	// A scoped create stamps its own tenancy from the token, overwriting
	// whatever the body said. This is the half of the policy that removes
	// bugs instead of catching them: a document cannot be written into
	// somebody else's tenant, because the tenant is not something the client
	// gets to state.
	if d.Scoped() {
		doc[d.Field] = d.Value
	}
	rec, err := s.st.PutIf(ref, r.URL.Query().Get("id"), doc, d.Filter())
	if errors.Is(err, store.ErrNotFound) {
		// A caller-supplied id that belongs to another tenant. It answers as
		// a miss rather than a conflict, because "that id is taken" is itself
		// something this caller may not know.
		writeErr(w, http.StatusNotFound, "not_found", "record not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "record": rec})
}

func (s *Server) storeGet(w http.ResponseWriter, r *http.Request, ref store.Ref, d access.Decision) {
	rec, err := s.st.GetIf(ref, r.PathValue("id"), d.Filter())
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "record": rec})
}

func (s *Server) storePatch(w http.ResponseWriter, r *http.Request, ref store.Ref, d access.Decision) {
	fields, err := decodeBody(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "body must be a JSON object")
		return
	}
	// Preconditions mirror the CLI's --if / --if-absent. They live in the
	// query rather than the body so the body stays exactly the patch.
	opts := store.PatchOptions{IfAbsent: r.URL.Query()["if-absent"]}
	for _, cond := range r.URL.Query()["if"] {
		field, want, ok := strings.Cut(cond, "=")
		if !ok || field == "" {
			writeErr(w, http.StatusBadRequest, "validation_error", "if must be field=value, got "+cond)
			return
		}
		if opts.If == nil {
			opts.If = map[string]string{}
		}
		opts.If[field] = want
	}
	// A scoped update is a precondition, not a check performed beside the
	// write: PatchWith compare-and-sets against the document it merged from,
	// so a document that changes owner mid-flight fails the write rather than
	// passing a stale test.
	if d.Scoped() {
		if _, changes := fields[d.Field]; changes {
			writeErr(w, http.StatusForbidden, "forbidden",
				"a scoped caller cannot change "+d.Field+", the field that decides who owns this document")
			return
		}
		if opts.If == nil {
			opts.If = map[string]string{}
		}
		opts.If[d.Field] = d.Value
	}
	rec, err := s.st.PatchWith(ref, r.PathValue("id"), fields, opts)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNoCollection) {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, store.ErrPrecondition) && d.Scoped() {
		// The caller may not see this document, so it must answer exactly as
		// it would for one that does not exist. A 409 here would confirm the
		// id is real to somebody with no right to know that.
		writeErr(w, http.StatusNotFound, "not_found", "record not found")
		return
	}
	if errors.Is(err, store.ErrPrecondition) || errors.Is(err, store.ErrConcurrent) {
		writeErr(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "record": rec})
}

func (s *Server) storeDelete(w http.ResponseWriter, r *http.Request, ref store.Ref, d access.Decision) {
	err := s.st.DeleteIf(ref, r.PathValue("id"), d.Filter())
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": r.PathValue("id")})
}

func (s *Server) scriptList(w http.ResponseWriter, r *http.Request) {
	scripts, err := s.reg.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(scripts), "scripts": scripts})
}

// scriptRun executes a script for whoever the policy allows.
//
// Until this existed every script was admin-only, which meant a caller that
// wanted one had to hold the operator credential -- so anything built on top
// either ran as the operator or did not run. The policy is per script because
// a script is a capability: its code was written and reviewed once, and
// opening one says nothing about the rest.
func (s *Server) scriptRun(w http.ResponseWriter, r *http.Request) {
	c := s.caller(r)
	sc, err := s.reg.Get(r.PathValue("name"))
	if err != nil {
		// A script nobody may run must not be distinguishable from a script
		// that does not exist. Deciding against the default policy first
		// means an anonymous caller cannot use 404s to enumerate what an
		// operator has installed.
		if d := access.Decide(store.Access{}, "run", c); !d.Allow {
			s.deny(w, d)
			return
		}
		if errors.Is(err, script.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if d := access.Decide(runPolicy(sc), "run", c); !d.Allow {
		s.deny(w, d)
		return
	}

	var input any = map[string]any{}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(&input); err != nil {
			writeErr(w, http.StatusBadRequest, "validation_error", "body must be JSON")
			return
		}
	}
	res, err := s.runner.RunAs(r.PathValue("name"), input, script.Caller{
		Kind: c.Kind, Sub: c.Sub, Org: c.Org,
	})
	if errors.Is(err, script.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if errors.Is(err, script.ErrDisabled) {
		writeErr(w, http.StatusForbidden, "script_disabled", err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	// A script that failed is a completed request that reports a failure, not
	// a transport-level error: the caller still wants the logs and the run id.
	status := http.StatusOK
	if !res.OK {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(w, status, map[string]any{"ok": res.OK, "value": res.Value, "run": res.Run})
}

// runPolicy renders a script's declared audience as a store policy, so the
// decision goes through the same Decide every other authorization in bkn
// does. One matrix, one place to audit, one test.
func runPolicy(sc script.Script) store.Access {
	if sc.RunAccess == "" {
		return store.Access{}
	}
	return store.Access{Rules: map[string]string{"run": sc.RunAccess}}
}

func (s *Server) scriptRuns(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := s.reg.Runs(r.PathValue("name"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(runs), "runs": runs})
}

// kvList is public when ?public=1; anything broader needs the admin token.
func (s *Server) kvList(w http.ResponseWriter, r *http.Request) {
	publicOnly := r.URL.Query().Get("public") == "1"
	if !publicOnly && !s.authed(r) {
		writeErr(w, http.StatusForbidden, "not_authenticated", "listing non-public entries requires a bearer token")
		return
	}
	entries, err := s.kv.List(r.URL.Query().Get("prefix"), publicOnly)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(entries), "entries": entries})
}

func (s *Server) kvGet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")

	// Access is decided on metadata alone. Decrypting first would let a
	// decrypt-time error reveal that a private key exists.
	meta, err := s.kv.Meta(key)
	if errors.Is(err, kv.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if !meta.Public && !s.authed(r) {
		// Same response as a missing key: whether a private setting exists is
		// itself information.
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	}

	e, err := s.kv.Get(key)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": e})
}

func (s *Server) kvSet(w http.ResponseWriter, r *http.Request) {
	body, err := decodeBody(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "body must be a JSON object")
		return
	}
	str := func(k string) string {
		if v, ok := body[k].(string); ok {
			return v
		}
		return ""
	}
	typ := str("type")
	if typ == "" {
		typ = kv.TypeString
	}
	public, _ := body["public"].(bool)
	e, err := s.kv.Set(r.PathValue("key"), str("value"), typ, str("description"), public)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": e})
}

func (s *Server) kvDelete(w http.ResponseWriter, r *http.Request) {
	err := s.kv.Delete(r.PathValue("key"))
	if errors.Is(err, kv.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": r.PathValue("key")})
}

// ListenAndServe blocks until the server stops.
func (s *Server) ListenAndServe() error {
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	s.srv = &http.Server{
		Addr:              addr,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if err := s.writeToken(); err != nil {
		ln.Close()
		return err
	}
	defer func() {
		// Remove only our own token; never a successor's.
		if b, err := os.ReadFile(TokenPath(s.cfg.Port)); err == nil && string(b) == s.token {
			_ = os.Remove(TokenPath(s.cfg.Port))
		}
	}()
	// cli-daemon-spec §1: one confirmation line on stderr, flushed before the
	// accept loop, so a scripted "launch then poll" has something to wait on.
	fmt.Fprintf(os.Stderr, "[serve] listening on http://%s\n", addr)
	if s.admin == "" && IsLoopback(s.cfg.Host) {
		// Say it at startup, because the failure mode is silent: everything
		// works, and the data is public.
		fmt.Fprintf(os.Stderr, "[serve] no BKN_ADMIN_TOKEN: admin routes are open to "+
			"direct local callers. Requests arriving through a proxy are refused; "+
			"set BKN_ADMIN_TOKEN before putting this behind one.\n")
	}
	if s.token != "" {
		fmt.Fprintf(os.Stderr, "[serve] shutdown token at %s\n", TokenPath(s.cfg.Port))
	}
	// The scheduler lives for as long as the listener does. Cron jobs fire
	// only while a daemon is running; `bkn cron tick` covers the case where
	// something else owns the timing.
	if s.scheduler != nil {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		go s.scheduler.Start(ctx)
		fmt.Fprintf(os.Stderr, "[serve] cron scheduler ticking every %s\n", cron.TickInterval)
	}

	err = s.srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
