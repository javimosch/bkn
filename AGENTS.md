# Working on bkn

## What this is

A single static binary providing seven backend primitives — `store` (namespaced
document collections), `kv` (typed, optionally encrypted settings), `auth`
(users, organizations, memberships, tokens), `files` (namespaced blobs, local
or S3), `events` (append-only log), `cron` (scheduled scripts), and `script`
(sandboxed JavaScript over all of them) — on embedded SQLite. The CLI is the
primary interface; HTTP mirrors it.

## North star

The vision lives in [VISION.md](VISION.md); the part you need while writing code
is the rule for what gets into the core:

> **Admit a primitive that removes a class of application code from every
> embedder. Refuse a query feature that only moves application code into bkn.**

Atomic field updates remove read-modify-write races from every concurrent
writer — admit. Joins move query composition into bkn and remove nothing —
refuse, denormalize, and pay the write amplification knowingly.

An application bkn cannot serve is a gap to close, not a boundary to defend.
When this and rule 2 disagree, this wins.

## The rules that shape the code

1. **Small on purpose.** The failure mode this guards against is measured: an
   85k-line Node backend whose feature count grew because the core had no
   escape hatch. Target for the full core
   (store, kv, auth, files, events, cron, script) was ~8k lines; it landed
   near that, and the number is a point of attention rather than a gate. A new feature
   is presumed to belong in userland until proven otherwise — and since
   `script` exists, "userland" is now a real answer rather than a deferral.
   Before adding a Go feature, write it as a script first; if that works, it
   ships as an example, not as core.
2. **Six verbs, no more.** The store surface was derived from an audit of real
   consumers, not from what a database can do. The `list` predicate was later
   widened - six comparison operators, one sort field, a total - because a
   content API genuinely needs ordering and ranges and doing them in a script
   means loading the collection into the VM. That is the whole allowance: no
   `$or`, no regex, no nesting, no joins, no multi-field sort, no aggregation.
   Anything past it belongs in a script — unless it clears the admission rule
   in **North star** above, which is the only way this line moves.
3. **Single writer.** `bkn` owns its SQLite file. Nothing else opens it. The
   previous system's consumers bypassed the API and opened Mongo directly,
   which froze the data model permanently.
4. **Invariants live in one place.** Field normalization is declared on the
   collection and applied by the store on writes *and* on filter values. Never
   push an invariant out to callers.
5. **Fail loudly, never downgrade.** An encrypted write with no key configured
   is an error, not a plaintext write.
6. **Identity is not billing, and not anything else that happens to hang off a
   user.** `auth` grew a subscription field in the previous system and that is
   precisely what made it unchangeable. Anything that is not needed to answer
   "who is this and what may they do" belongs in a store collection.
7. **The sandbox boundary must stay readable in one sitting.** Everything a
   script can reach is in `internal/script/host.go`. Keep it that way; a
   capability added anywhere else is a capability nobody will audit.
8. **Authorization is decided in one place and applied inside the write.**
   `access.Decide` is the only thing that says yes, and a handler cannot serve
   a store request without being handed its Decision — so "forgot to check" is
   not a shape the code can take. A scope is a filter passed to `GetIf`,
   `PutIf`, `DeleteIf` or a patch precondition, never a comparison performed
   next to the call: a check that is not part of the write is not a check, it
   is a hope.

## Deliberate omissions

Each of these was asked for by a real codebase and refused on purpose. Refusing
is how the admission rule earns its keep — a rule that only ever admits is not a
rule. If you are about to add one of these, the burden is to show it removes
application code from every embedder rather than moving a query into bkn.

**No transactions.** There is no `Begin`, and none is planned. Every write that
must be atomic is one statement: cron's `claim()` compare-and-sets a job's next
run, `patch` compare-and-sets the document its merge was computed from,
retention evicts in one `DELETE`, a rollup counts in one `GROUP BY`. The deeper
reason is that a transaction is caller-held state, and this surface has nowhere
to hold it: the CLI is one-shot and HTTP is stateless, so `bkn store begin` has
no meaning between two invocations. Where mutual exclusion genuinely spans
several statements, that is what `locks` is — an expiring lease that works
across processes. If a need ever survives both of those, the primitive-shaped
answer is a `batch` of writes applied all-or-nothing, not a session.

**No joins.** The answer is denormalization: embed the display name in the
document and pay the write amplification knowingly. Admitting joins is where
bkn becomes SQL.

**No regex or `LIKE`.** A substring guard is usually a flag field that was never
written down; `$append` plus a boolean replaced the one real instance found.

**No multi-field sort.** `--order-by` takes one field because ordering is
already *total*: `orderClause` appends `id`, so pages are stable and a tiebreak
never has to be asked for. That covered three of the four multi-field orderings
found in the wild. The fourth was `ORDER BY tier, name` — presentation, not
correctness — and is a caller's concern.

**No age-based retention.** `--retain-last` is count-based because that is what
was actually measured, and `events prune --older-than` already covers the
log-shaped case. A second policy shape with no evidence behind it is how a core
grows.

## Spec conformance is not optional

Every command follows <https://cli-specs.intrane.fr>: cli-output-spec,
cli-guide-spec, cli-daemon-spec. Concretely, when adding a command:

- data to stdout via `out.Data`, context to stderr via `out.Log`, never mixed;
- errors via `out.Fail` with a semantic code (80–119), a stable snake_case
  `type`, and `suggestions` holding the exact command that fixes it;
- never retry internally — report `recoverable` and let the caller decide;
- add the command to `helpJSON()` in `cmd_meta.go` **and** to the embedded
  guide in `internal/guide/guide.json`; both have tests that check coverage.

## Layout

```
main.go              dispatch
flags.go             permuting flag parser (stdlib flag stops at positionals)
cmd_store.go         store subcommands
cmd_kv.go            kv subcommands
cmd_script.go        script subcommands
cmd_auth.go          auth subcommands
cmd_files.go         files subcommands
cmd_events.go        events subcommands
cmd_cron.go          cron subcommands
cmd_hooks.go         hooks subcommands
cmd_lock.go          lock subcommands
cmd_lifecycle.go     update, install, uninstall, feedback, telemetry
wiring.go            shared construction of a fully-equipped script runner
cmd_server.go        serve + daemon subcommands
cmd_meta.go          guide, help-json, help
internal/out/        output contract: envelopes, exit codes, typed errors
internal/db/         SQLite open + schema; the one place a path is resolved
internal/store/      collection primitive (six verbs) + ULID ids
internal/access/     who may do what to a collection; pure, and the whole
                     authorization matrix is one table in its test
internal/kv/         settings primitive + AES-256-GCM keyring
internal/guide/      embedded guide.json (go:embed) + markdown renderer
internal/server/     HTTP routes, /_health, /_shutdown, /guide, /llms.txt
internal/daemon/     start/stop/status over health probing
```

## Gotchas found the hard way

- **The stdlib `flag` package stops parsing at the first positional argument.**
  `store put myapp/users --data '{}'` silently dropped `--data`. Every
  subcommand must use `parseFlags(fs, args)` from `flags.go`, never
  `fs.Parse`. There is a test for this.
- **ULIDs only sort across milliseconds** unless the random component is
  incremented within one. `store list` breaks `updated_at` ties by id, so
  without monotonic ids two records written in the same millisecond could swap
  places between pages.
- **Check access on metadata, not on the decrypted value.** `kv.Meta` exists
  because decrypting before the access check let a decrypt error reveal that a
  private key existed.
- **`modernc.org/sqlite`, not `mattn/go-sqlite3`.** The latter needs cgo, which
  costs the static single binary. `go.mod` pins a toolchain newer than the
  system Go; `GOTOOLCHAIN=auto` (the default) fetches it.
- **Do not route a forced state change through a validating update.** The
  scheduler disabled a job with an unparseable schedule by calling
  `Registry.Update`, which re-parses the schedule and refuses — so the disable
  silently failed and the job was retried on every tick forever. There is a
  dedicated `disable` for exactly this, and a test that catches the
  regression.
- **`events stats --by` interpolates a column name into SQL**, because a
  GROUP BY column cannot be a bound parameter. It is selected from a fixed map
  and there is a test that feeds it injection strings. Never widen that map to
  arbitrary input.
- **New columns need an explicit `ALTER`.** `CREATE TABLE IF NOT EXISTS` does
  nothing to a database that already has the table, so a column added later
  goes in `addedColumns` in `internal/db`, which tolerates "duplicate column
  name" and fails on anything else.
- **`/v1/hooks/{name}` is the only public write route, and that is deliberate.**
  Anything added to `hooksRoutes` is reachable by the internet with no
  credential. The bound script is the authorization boundary.
- **Signature comparison must be constant time.** `bkn.crypto.equal` wraps
  `subtle.ConstantTimeCompare`; a script using `===` leaks the correct prefix.
- **A JavaScript string is UTF-8.** Handing goja arbitrary bytes replaces every
  invalid sequence with U+FFFD, silently. `http.fetch` needs
  `responseEncoding: "base64"` for anything non-text, and hook deliveries carry
  `body_base64` alongside `body` for the same reason.
- **Second-resolution timestamps make short-interval tests flaky.** A prune
  test slept 1.1s for a 1s cutoff; whenever the events landed late in their
  second the margin rounded to zero. The sleep must exceed the age by a full
  second.
- **The id is a column, not a document field.** `splitID` strips it before
  writing and `decode` merges it back on read, so a filter on `id` has to
  target the column; going through `json_extract` returns NULL and silently
  matches nothing. That bug made every attempt to batch-resolve references
  return raw ids.
- **A liveness probe must actually probe something.** `/_health` used to
  answer 200 because the listener was up, which says only that Go is running.
  It now pings the datastore with a 500ms deadline and returns 503 when that
  fails — a probe that can hang is worse than one that lies, so the check stays
  trivial. Anything deeper belongs on a separate `/_ready`, not here.
- **Resolve paths through `update.Home()`.** The shutdown token hardcoded
  `~/.bkn` while everything else honoured `BKN_HOME`, so a deployment that
  relocated its home scattered one file outside it.
- **You cannot truncate-write a running binary** — Linux returns ETXTBSY.
  Both `update` and `install` stage beside the target and `rename`, which
  swaps the directory entry without disturbing the running inode.
- **A hash check is not enough before a swap.** A truncated publish is
  self-consistent: the advertised hash was computed over the truncated bytes.
  The downloaded binary is executed with `version` before it replaces
  anything.
- **Telemetry is opt-in here and should stay that way.** bkn holds encrypted
  kv values, bcrypt hashes and the token signing secret. Adding a field to the
  payload is a spec-level decision, not a convenience: the allow-list in
  `internal/telemetry` is the whole contract and a test enumerates it.
- **Never derive a storage path from a user-supplied name.** Blobs are stored
  under their content hash, which makes traversal structurally impossible
  instead of a validation problem. The name check in `ValidateName` is a
  second line, not the first.
- **Serving uploads inline from the API origin is stored XSS.** `inlineTypes`
  in `internal/server/files_routes.go` is an allow-list, and SVG is excluded
  from it deliberately despite being an image. Adding a type to that map is a
  security decision.
- **Lazy-resolve credentials.** `auth.New` used to generate and store the token
  signing secret eagerly, so `bkn script test` provisioned a credential it
  never used and printed a warning about it. Anything that creates a secret
  belongs behind first use.
- **A silent no-op edit left `help-json` incomplete for a whole release.** A
  scripted edit anchored on a line whose spacing `gofmt` had since changed
  matched nothing, and the spot-check test only asserted five command names,
  so an entire namespace was missing from the catalog while every test passed.
  `TestGuideAndHelpJSONAgree` now enforces a bijection between the embedded
  guide and the catalog in both directions. Always verify a scripted edit
  actually applied.
- **The JWT verifier pins HS256 rather than reading `alg` from the token.**
  That is deliberate and tested — `alg: none` is the classic way to turn a
  signed token into an unsigned one.
- **A goja `Runtime` is not safe for concurrent use.** Every run builds a fresh
  one, which also stops one script leaving state behind for the next.
- **goja appends a Go symbol chain to host errors.** `cleanError` strips the
  internal frames and keeps the JS ones; without it a script author debugging
  their own code reads `(*Runner).newHost.(*Runner).fetchFunc.func19`.
- **A hostname allowlist alone does not stop SSRF.** An allow-listed name can
  resolve to `169.254.169.254`. The dial-time IP check in `guardedTransport`
  is what actually closes it, including against a DNS answer that changes
  between the check and the connection.
- **The encrypted payload format is a contract**, shared with the Node backend
  and with external processes. Changing a field name or the encoding orphans
  every stored secret. Bidirectional compatibility is verified in the tests.

## Build and test

The S3 signer is verified against a live server, not just a stub. Run it when
touching `internal/files/s3.go`:

```sh
docker run -d --rm -p 9123:9000 -e MINIO_ROOT_USER=minioadmin \
  -e MINIO_ROOT_PASSWORD=minioadmin quay.io/minio/minio server /data
BKN_S3_TEST_ENDPOINT=http://127.0.0.1:9123 go test ./internal/files/
```

```sh
go test ./...
CGO_ENABLED=0 go build -ldflags "-s -w -X main.Version=$(git describe --tags --always)" -o bin/bkn .
```

### Build cost and caching

bkn is pure Go (CGO-free SQLite via `modernc.org/sqlite`), so the build needs no
C toolchain, but compiling that dependency dominates a cold build.

| Build | Time | Binary |
|---|---|---|
| Cold (empty `GOCACHE`) | ~18s wall here (go1.26, multi-core, module cache already populated); ~37s reported in issue #19 on another machine | ~28 MB (static) |
| Warm (cache populated, no changes) | ~0.2s | same |

The 37s figure is from the issue; the 18s, 0.2s and 28 MB figures were measured
with a temporary `GOCACHE`. Timings vary with core count and exclude downloading
modules. Binary size was measured without `-s -w`; stripping reduces it.

For ephemeral sandboxes and CI that rebuild from scratch, avoid paying the cold
build each time:

- Reuse the Go build cache (`go env GOCACHE`, usually `~/.cache/go-build`) and
  module cache (`go env GOMODCACHE`) between runs, e.g. a CI cache keyed on `go.sum`.
- In Docker, copy `go.mod`/`go.sum` and run `go mod download` in an earlier layer,
  and build once per image rather than per container.
- Or build once and ship the resulting `bin/bkn` binary instead of building in
  every sandbox.
