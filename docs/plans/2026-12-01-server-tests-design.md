# Server composer test re-homing design — 2026-12-01 (rev 5, post-review-4)

Status: DESIGN ONLY. Nothing was executed in this lane: no `go build`, `go vet`, `go test`, no guard script (Go commands and guards are out of scope here). All runtime outcomes below are **UNVERIFIED** and the implementing lane must confirm them (§8).

Evidence method: every anchor of the form `path:LINE` was produced by opening and reading the cited lines this session; `grep -n` was used only to *locate* lines, and every located line was then read before being cited. All counts in this revision were recomputed with `ls` and `wc -l` only (no inline Python snippets); TSV row counts are `wc -l` minus header. No claim cites grep output alone.

Scope of this revision: this file plus the two analysis scripts and their regenerated TSV outputs under `docs/plans/2026-12-01-server-tests-analysis/`. No `.go` file and no other document was modified. `internal/serve/server/server/helpers_analysis.txt` was verified **absent** this session (`ls` reports no such file) — it stays deleted.

Review findings (third audit) implemented in this revision:

REV-5 corrections (fourth audit; each cited source re-read before this change):

- A: capacity arithmetic — `rest/api` after API-1 is **20 files** (not 19): 13 test files (8 existing + 4 moved + `testmain_test.go`) + 7 production; the guard ceiling is 21, so the row sits at **exactly 1 free slot**. Servertest final state is **16 files** = 3 port sources + 13 test files (10 movers + `read_fixture_test.go` + `testmain_test.go` + `port_parity_test.go`) carrying **36 `func Test*`** (30 moved + 5 parity + 1 isolation copy; `read_fixture_test.go` has 0; `TestMain` is a lifecycle function, not a `Test*`). File counts and function counts are never conflated below.
- B: port test bodies (§5.4) rebuilt to be compile- and behavior-faithful — the chain-test token now matches the production bearer regex `^rush_[0-9a-f]{8}\.[A-Za-z0-9_-]{43}$` (`apiauth/chain.go:138`, read); the TLS request traverses the **full mounted chain** `auth(FingerprintAuth(protected))` again, not a bare `fingerprinted.ServeHTTP`; the `MuxSplit` test asserts route **dispatch separation** (public cannot reach the protected route, protected cannot reach the public route, protected requires a real injected `apiauth.Principal{Scopes:["read"]}`); the gate test no longer uses a nil `Hub` to absorb arbitrary outcomes — a rejecting `CheckOrigin` is supplied so a valid-subprotocol request reaches `hub.NewGate` and deterministically gets **403** (gorilla checks origin before hijacking), and `Gate` itself is exercised through its own exported member; `pem.EncodeToMemory` removed (§5.4).
- C: §8 revert-check honesty — the `api_openapi_feature_test.go` doc-⊄-table check's expected set is **derived from the same `APIRoutes()` table** (`:55-60`, read); it is counted only for the builder-emits-foreign-operation reversion, NOT as route-table protection. `api_feature_test.go`'s missing-principal anchor corrected to `:44-51`. The permission-handlers test injects `WithPrincipal` and therefore guards the permission HTTP endpoint, **not** the production chain — no chain coverage is claimed for it (§8.2).

Review findings (third audit, rev 4) retained:

- A: port compile/body fixes — `mux.go` now carries **full private helper bodies** (`sourceIP`, `writeProblem`, `retryResponse`, `fmtInt`, the 429 body constant) and complete imports (§5.1); `gate.go` now carries the exact private `hasBearerSubprotocol`/`offeredSubprotocol` bodies (§5.3) so the `strings` import is used; the gate guard is now conditioned on `opts.UIAuth` mirroring `serve.go:327` (`if !s.uiAuth`, read); `Gate` and `GateWithSubprotocolGuard` share one private `newGate` helper so the guard test actually exercises the same construction path (§5.3). `StubVerifier` was redesigned as a bounded, safe fake: no `raw[5:13]` slice (guarded), accurate `authenticate` semantics documented (`raw[5:13]` is **failure attribution only**, `chain.go:283`; there is **no equality check** against `t.ID`; empty `AllowedTokenIDs` allows **any** id, `allowedID` `chain.go:342-347`; the stub has **no time semantics** — `now` is ignored), and the parity test asserts `Principal.TokenID`, **not** `raw[5:13]` (§5.2, §5.4). No "precisely reproduces production" claim is made for the stub anywhere (§5.5). Port parity tests now have **exact test function bodies** (§5.4); `MuxSplit`'s test proves routes are **separated** (two distinct routes, two distinct handlers), and the chain test **demonstrates `FingerprintAuth` is not a no-op** (verified client certificate ⇒ `CertFingerprint` set on the downstream principal, empty otherwise). The `api_events_revoke_test.go` adoption note is now explicitly a **future plan** (that file is in `package server` today; it cannot consume `servertest` until ST-1 completes). Every port file stays ≤ 12 members.
- B: helper graph corrected, generator-level (never hand-patched TSVs) — the decl-extent exclusion is now **per file** (the old code compared byte offsets of decls from *other* files against this file's source, which silently swallowed real uses — this is exactly why the `listener_failure_report_test.go:37` → `shutdownStacks` edge was missing; it is present again, `helper_uses.tsv`); receiver types are recovered with an explicit regex on the receiver parameter list (`func (f *batchFixture) token` → receiver **type** `batchFixture`, receiver **variable** `f` — the old `rm[-1]`/`rm[-2]` token heuristic was wrong for named receivers and its `*` branch was dead code); method edges carry explicit confidence labels — `audited` (19 rows, each endpoint read, listed in `METHOD_EDGE_AUDITED` with decl+use anchors), `raw-candidate` (62 rows, heuristic only, **not** verified — uniqueness never implies truth), plus two per-file exclusions recorded with exact false-use lines (`api_matrix_bindings_test.go:131` `token := tc.token(m)` is a local table variable, NOT `batchFixture.token`; `api_read_handlers_test.go:85,113,120,133` `Bytes` is `httptest.ResponseRecorder.Body.Bytes()`, not `syncBuffer.Bytes`). Known missed edges restored: `grantChildQuestionTools`/`waitAwaiting` (`api_batch_answered_test.go:45,49`) and `shutdownStacks` (above). Residual lexical ambiguity is stated, not hidden (§3 item 5).
- C: package evidence rebuilt — no more token intersection. Evidence is per-identifier occurrence on comment/string-stripped source: composer markers require a **call occurrence** `marker(`; bridge symbols require an **unqualified** identifier occurrence (not preceded by `.`), which kills the `http.Client`→`hub` false hit (`api_openapi_test.go:82`) and the `&http.Client{}`→`hub` false hit in `listener_pins_test.go:90` (that row is now hand-resolved `composer+listener`, **no hub**). Files with no evidence are labeled `UNVERIFIED` — nothing defaults. Every row's evidence is recorded in the row itself; the broad classifier no longer claims exactness (§4).
- D: move set narrowed to honest revert-checks — `api_events_test.go`, `api_events_isolation_test.go` and `api_read_models_security_test.go` moved **back to the composer**: their asserted behavior is not connected to an independent production revert-check (shared-constant cap comparisons at `api_events_test.go:64`, `api_events_isolation_test.go:126,140,149`; and `api_read_models_security_test.go:47-53` where the **test stub store** projects only `ID/Name/Provider`, so the secret non-exposure is stub behavior, not production projection). The TTL revert-check anchor is corrected to `api_runs_test.go:118-119` (the expiry edge; `:113-115` is the pre-TTL sanity assertion). The OpenAPI "mutate one route entry" revert-check is **withdrawn**: both openapi tests derive expectations from the same `APIRoutes()` table (`api_openapi_test.go:18,41-50`, `api_openapi_feature_test.go:18,44-49`, both read), so a table mutation propagates to both sides; the retained, independent revert-checks are builder **determinism** (`api_openapi_test.go:23-29`) and the **unexpected-document-operation** check (`api_openapi_feature_test.go:44-49`, doc ⊄ table fails). Inventory markers corrected: `api_openapi_test.go` injects the principal and does NOT exercise Chain (row evidence note); `main_test.go` includes the isolation test (`TestGlobalConfigPathsAreIsolated`, `main_test.go:17-31`); `listener_pins_test.go` is 3 leaf tests + 1 composer-fixture test, `composer+listener`, no hub (§4). `api_batch_only_test.go`'s `listener`/`apiauth`/`wire` evidence was re-inspected at exact lines (`:79 ListenerPolicy/RouteBatch`, `:151,158 ResolveBatchOnlyCommand`, `:161-163 ListenerPolicy/ListenerSurface/SurfaceREST/DenyAllAuth`) — all genuine unqualified uses, row stands (§4).
- E: move-recipe completeness — ST-1 requalification extended with `APIRoute` (`bridges.go:47`), `APIReadStore` (`bridges.go:50`), `APIMessage` (`api.APIMessage = wire.APIMessage`, `compat.go:37`), `apiEventSubscriberCap` (exact source identifier; bridge `bridges.go:133`), `validAPIRunTransition` (bridge `bridges.go:276-278`), `apiSessionWriteRoutes` (bridge `bridges.go:212-215`), and `ListModels` (`APIReadStore` method, `rest/api/read.go:22-27`); API-1 requalification extended with `APIPermissionBroker` (`permissions.go:98`), `APIPermissionRequest` (`bridges.go:80-82`), `redactPermissionPath` → `api.RedactPermissionPath` (`bridges.go:311-314`, used `api_permissions_test.go:305,308`); the unused `idempotencyStore` entry was **deleted** (only `bridges.go:94-97,321-327` reference it; zero test users — grep, then read). Every moved test loses the composer `TestMain`, so both destinations get explicit `testguard.Main` copies plus a `TestGlobalConfigPathsAreIsolated` copy (§6, anchors `main_test.go:15-31`); caller-side `t.Setenv` isolation is explicitly declared **insufficient** proof of config isolation. The "no-helper closure" claim is corrected: the ST move ships a **duplicate fixture file**, so it is closure-by-duplication, not no-helper closure (§6 ST-1).
- F: directory recount — `internal/serve/server/ws/wswork` has **1 test file** (`livework_seed_test.go`), not 0 as rev-3 stated; totals corrected to 281 = 227 tests + 54 production (§1).

---

## 1. Current state (recounted this session, `ls` / `wc -l`)

| Directory | total `.go` | `_test.go` | production |
|---|---|---|---|
| `internal/serve/server/server` (composer) | 126 | 121 | 5 |
| `internal/serve/server/rest/api` | 15 | 8 | 7 |
| `internal/serve/server/rest/apibatch` | 5 | 1 | 4 |
| `internal/serve/server/ws/wsapi` | 39 | 34 | 5 |
| `internal/serve/server/ws/wsconfig` | 31 | 26 | 5 |
| `internal/serve/server/ws/wswork` | 5 | **1** | 4 |
| `internal/serve/server/hub` | 18 | 12 | 6 |
| `internal/serve/server/listener` | 9 | 3 | 6 |
| `internal/serve/server/apiauth` | 25 | 19 | 6 |
| `internal/serve/server/wire` | 6 | 1 | 5 |
| `internal/serve/server/wire/finalgate` | 2 | 1 | 1 |

Cross-check: totals 281 = **227** tests + **54** production (summed from the rows above; rev-3's "226/55" and "wswork 0 tests" were wrong — corrected after `ls`/`wc -l` this session). The files `api_mux_test.go`, `api_mux_wildcard_test.go`, `api_idempotency_test.go` (+3 more api test files) are already in `rest/api/` (`ls rest/api`, 8 test files listed this session) and are not among the composer's 121.

Allowlist rows touching this area (`.githooks/dir_files_allowlist.txt`, read this session): `internal/serve/server/server 126` (:66), `internal/serve/server/apiauth 25` (:80), `internal/serve/server/ws/wsapi 39` (:86), `internal/serve/server/ws/wsconfig 31` (:88, with the `# 29 -> 31` comment :87). No rows for `rest/api`, `rest/apibatch`, `ws/wswork`, `hub`, `listener`, `wire`, `wire/finalgate`. The composer row's trailing comment is stale; the guard reads the number, not the comment.

Composer test inventory: **121 files, 353 `func Test*` declarations total** (`file_tests.tsv`, 121 data rows + header by `wc -l`; independently recounted by `join_inventory.py` against a fresh `^func (Test|Benchmark|Fuzz)` scan, which asserts the total). **7 files are fixture-only** (zero `func Test*`): `syncbuffer_test.go`, `ws_fixture_test.go`, `ws_serve_scope_fixture_test.go`, `api_matrix_fixture_test.go`, `api_batch_fixture_test.go`, `livework_seed_test.go`, `descendant_work_annotation_port_test.go`. `main_test.go` carries `TestMain` (`:15`, `testguard.Main`) plus one real test (`TestGlobalConfigPathsAreIsolated`, `:17-31`, read).

Guard model (read anchors): `.githooks/check_dir_files.sh:31` `MAX_FILES=21`; a listed directory fails when it GROWS and must be unlisted at ≤21; an unlisted directory over 21 fails. `.githooks/check_dir_entries.sh:37-38` `MAX_FILES=10`/`MAX_DIRS=10`, tests excluded by default. Compliance is argued **per row semantics** (§6): listed rows only decrease; every unlisted directory must be ≤21 at every stage.

## 2. Classification method

Composer tests are in package `server` and reach children through bridge aliases/wrappers, e.g. `APIRoute = api.APIRoute` (`bridges.go:47`), `apiSSERevocation` → `api.APISSERevocation` (`bridges.go:297-301`), `apiSessionWriteRoutes` → `api.APISessionWriteRoutes` (`bridges.go:212-215`), `NewVerifiablePrincipal` → `apiauth.NewVerifiablePrincipal` (`bridges.go:442-443`; decl `apiauth/chain.go:481`), `validAPIRunTransition` → `api.ValidAPIRunTransition` (`bridges.go:276-278`), `apiEventSubscriberCap = api.APIEventSubscriberCap` (`bridges.go:133`), `commandScopes = hub.CommandScopesSnapshot()` (`bridges_ws.go:353`), `APIMessage = wire.APIMessage` (`bridges_ws.go:135`), and local *copies* of leaf code such as `EffectiveListenerPins` (`bridges.go:599-600`). Filenames are not trusted; each file is classified by call-site evidence (§4).

Composer-composition fixtures that bind a test to the composer (all defined in composer test files, read anchors): `startPolicyServer` (`serve_listener_test.go:14`), `newAttachmentsTestApp` (`handlers_test.go:95`), `dialServeWS` (`ws_serve_slots_test.go:50`), `newServeWSFixture` (`ws_serve_slots_test.go:17`), `newServeWSScopeFixture` (`ws_serve_scope_fixture_test.go:18`), `newBatchFixture` (`api_batch_fixture_test.go:60`), `newAPIMatrixFixture` (`api_matrix_fixture_test.go:38`), `newTestClient` (`ws_fixture_test.go:20`), `newPinFixture` (`pin_production_test.go:30`), `quiescentTestServer` (`shutdown_quiescent_conn_test.go:19`), plus the constructors `NewServeAPI`/`NewWithPolicy` and `New` (`serve.go`; e.g. `web_cleartext_server_test.go:90`).

## 3. Mechanical helper graph (regenerated this session)

Directory `docs/plans/2026-12-01-server-tests-analysis/` retains (row counts by `wc -l`, minus the header):

- `helper_graph.py` — lexical Go parse of all 121 composer test files; run as `python -X utf8 -I helper_graph.py` (file only, never stdin). Rev-4 parser changes: decl-extent exclusion is **per file** (rev-3 compared cross-file byte offsets — the bug that swallowed `shutdownStacks`); receiver types via explicit regex `(var)? *Type` on the receiver list; grouped `var/const/type` and multi-name specs unchanged.
- `helpers_declared.tsv` — **845 data rows** (846 `wc -l` lines) = 353 `testfunc` + 492 helpers (165 func, 244 method, 74 type, 6 const, 3 var; builtin-named raw decls filtered). Helper-count split unchanged from rev-3; the receiver-extraction fix changed labels, not decl counts.
- `helper_uses.tsv` — **384 cross-file edges** (385 `wc -l` lines) with confidence `unique` (303), `audited` (19), `raw-candidate` (62); `file_summary.tsv`, `file_tests.tsv` (121 rows), `unique_edges.txt` (**303** lines).

Edge semantics (what changed and why):

1. Per-file extent exclusion: a name is a "use" in file `f` only if it occurs in **f's own source** outside every decl extent of that name **in f**. Cross-file offset comparison is gone (it both hid real uses — `listener_failure_report_test.go:37 shutdownStacks`, `server_shutdown_sweep_test.go:20` — and could fabricate exclusions).
2. Receiver methods are recorded with the recovered receiver **type** and produce edges only under (a) `.name(` call occurrence AND receiver-type mention, with confidence `raw-candidate`; (b) `METHOD_EDGE_AUDITED` (confidence `audited`): (`token`,`batchFixture`) decl `api_batch_fixture_test.go:152`; (`batch`,`batchResponse`) `:209`; (`client`,`apiMatrixFixture`) `api_matrix_fixture_test.go:88`; (`grantChildQuestionTools`,`batchFixture`) `api_batch_question_test.go:58` (uses `api_batch_answered_test.go:45`, `api_batch_client_test.go:106`); (`waitAwaiting`,`batchFixture`) `api_batch_question_test.go:71` (uses `api_batch_answered_test.go:49`, `api_batch_question_test.go:99`) — each endpoint read this session.
3. Per-file exclusions in `METHOD_EDGE_EXCLUDED`, each with the exact false-use line: `api_matrix_bindings_test.go:131` (`token := tc.token(m)` — `tc` is a local table variable; the file never calls `newBatchFixture`); `api_read_handlers_test.go:85,113,120,133` (`Bytes` = `httptest.ResponseRecorder.Body.Bytes()`, not `syncBuffer.Bytes` `syncbuffer_test.go:25`). If a file declares its own same-named method, cross-file same-name method edges are still dropped (rev-3 rule 3 retained; kills the `snapshot`/`Close`/`ExecContext` false edges).
4. `unique` confidence means "exactly one defining file", **never** "verified". Only `audited` rows are verified; `raw-candidate` rows are candidates for audit, and movers' closures below were checked against `unique` + `audited` + `raw-candidate` rows with every mover-touching row read.
5. Residual limitation (stated, not hidden): still no type resolution — a token match is not proof of identifier resolution. Mitigation is procedural: every edge touching a mover was re-validated at both endpoints (§6 closure walks); known wrong/missed edges named by the review are fixed at the generator and recorded above.

`file_tests.tsv` is generated by `helper_graph.py` and re-verified by `join_inventory.py` against an independent `^func (Test|Benchmark|Fuzz)` count (both scripts exit nonzero on any self-check violation; both ran clean this session).

## 4. Inventory table semantics

`inventory.tsv` — **121 rows** (122 `wc -l` lines), columns: `file`, `test_funcs`, `destination` (`ST(rest/servertest)` / `API(rest/api)` / `stay(composer)`), `packages_exercised`, `package_evidence` (the exact matched markers and unqualified bridge-symbol uses, or the hand-resolution note), `helpers_defined`, `helpers_used_from_other_test_files` (cross-file only), `fixture_note`.

Counts (asserted by `join_inventory.py`, which ran clean): **10 ST + 4 API + 107 stay = 121 rows; 353 test funcs = 48 in movers (ST 30 + API 18) + 305 staying.** Zero files are `UNVERIFIED`-package after hand resolution, but the label exists and is used for any file with no evidence; the mechanical classifier no longer claims exactness — every package value carries its evidence in the `package_evidence` column, and hand-resolved rows name their anchors.

Destinations changed vs rev-3 (each justified in `MOVED_BACK` inside `join_inventory.py` and in §8.2): `api_events_test.go`, `api_events_isolation_test.go`, `api_read_models_security_test.go` → **stay**. Movers are now: ST `api_feature`, `api_openapi`, `api_openapi_feature`, `api_read_contract`, `api_read_messages_pagination`, `api_read_errors`, `api_events_revoke`, `api_session_resolution`, `api_session_handlers`, `api_runs`; API `api_permissions`, `api_permissions_gaps`, `api_permissions_handlers`, `api_permissions_contract`.

Behavior-boundary distinctions kept separate (read anchors): `api_openapi_test.go:71-80` injects the principal itself (`WithPrincipal`) and does **not** exercise the auth chain (its inventory row evidence says exactly this); `api_feature_test.go:44-51` pins the handler-boundary result for a missing principal (**500**, problem body); `api_serve_integration_test.go:108-114` pins the listener-mounted result (**401** + `WWW-Authenticate: Bearer`) and stays in the composer. `main_test.go` includes the config-isolation test (`:17-31`). `listener_pins_test.go` = 3 leaf tests (`:13,:27,:109`) + 1 composer-fixture test (`:46`), `composer+listener`, no hub (`:90` is `&http.Client{}`). `api_batch_only_test.go` evidence verified at `:79`, `:151`, `:158`, `:161-163` — `listener`/`apiauth`/`wire` stand.

## 5. The port: `internal/serve/server/rest/servertest`

Rule: servertest imports only child packages (`rest/api`, `apiauth`, `wire`, `hub`, `config`) — never the composer — so `servertest → children` adds no edge back to `server` and the layer graph stays acyclic. No exported mutable variables. Each file ≤ 12 members. Every member is wired to a named consumer (§5.4). **No parity-with-production claim is made beyond what §5.4's tests pin** (§5.5).

### 5.1 `servertest/mux.go` (3 exported members + 5 private helpers; 8 ≤ 12)

```go
package servertest

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

// MuxSplit is the public/protected route split the composer mounts
// (serve.go:614: public, protected := NewAPIHandlerSplit(routes); read).
func MuxSplit(routes []api.APIRoute) (public http.Handler, protected http.Handler) {
	return api.NewAPIHandlerSplit(routes) // rest/api/routes.go:173-183
}

// HealthLimited mirrors serve.go:619-630 (read): /api/v1/health is served by
// the PUBLIC handler behind its own rate limiter, independently of the chain.
func HealthLimited(public http.Handler, limit *apiauth.RateLimiter, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retry := limit.Allow("ip:"+sourceIP(r.RemoteAddr), now()); retry > 0 {
			retryResponse(w, retry)
			return
		}
		public.ServeHTTP(w, r)
	})
}

// RewriteRequestID mirrors the composer rewrite arm serve.go:632-643 (read):
// wrap the writer, stamp response headers, clone the request with the
// generated X-Request-Id, then dispatch to the mux.
func RewriteRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			idResponse := &api.APITrackingWriter{ResponseWriter: w} // composer alias bridges.go:101
			apiauth.SetAPIResponseHeaders(idResponse, r)            // apiauth/response.go:55
			idRequest := r.Clone(r.Context())
			idRequest.Header = r.Header.Clone()
			idRequest.Header.Set("X-Request-Id", idResponse.Header().Get("X-Request-Id"))
			next.ServeHTTP(idResponse, idRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- private helpers: exact copies of unexported apiauth/composer code ----

const authBusyBody = "{\"type\":\"about:blank\",\"title\":\"Too Many Requests\",\"status\":429}\n" // apiauth/chain.go:135

// sourceIP: verbatim copy of apiauth/ratelimit.go:11-15 (unexported there).
func sourceIP(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err == nil {
		return host
	}
	return remote
}

func writeProblem(w http.ResponseWriter, status int, body string) { // apiauth/chain.go:359-363
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func retryResponse(w http.ResponseWriter, d time.Duration) { // apiauth/chain.go:365-371
	if d < time.Second {
		d = time.Second
	}
	w.Header().Set("Retry-After", strconv.Itoa(int((d+time.Second-1)/time.Second)))
	writeProblem(w, 429, authBusyBody)
}
```

Export checks (read this session): `api.NewAPIHandlerSplit` (`routes.go:173`), `api.APITrackingWriter` (composer alias `bridges.go:101`), `apiauth.SetAPIResponseHeaders` (`apiauth/response.go:55`), `apiauth.RateLimiter`/`NewRateLimiter` (`apiauth/ratelimit.go:24,33`). `sourceIP` and `retryResponse` are unexported in apiauth — hence private copies, flagged as drift risk R5.

### 5.2 `servertest/chain.go` (3 exported members + 3 StubVerifier methods; 6 ≤ 12)

```go
package servertest

import (
	"net/http"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
)

// ChainMiddleware is the curried auth chain (serve.go:599-603 builds auth :=
// Chain(ChainConfig{...}); mounted as auth(apiauth.FingerprintAuth(protected))
// at serve.go:621, both read).
func ChainMiddleware(cfg apiauth.ChainConfig) func(http.Handler) http.Handler {
	return apiauth.Chain(cfg) // apiauth/chain.go:140
}

// FingerprintAuth re-exports the fingerprint middleware the composer layers
// inside the chain (serve.go:621). apiauth.FingerprintAuth decorates the
// principal ONLY when r.TLS carries verified chains (apiauth/chain.go:459-472,
// read); it is otherwise a pass-through — the parity test demonstrates both
// branches so it is demonstrably NOT a no-op (§5.4).
func FingerprintAuth(next http.Handler) http.Handler { return apiauth.FingerprintAuth(next) }

// StubVerifier is a bounded, SAFE fake apiauth.TokenVerifier (interface
// apiauth/chain.go:73-77, read). Accurate semantics of the production
// authenticate() (apiauth/chain.go:239-330, read):
//   - the request id used for FAILURE ATTRIBUTION is token[5:13]
//     (chain.go:283); it is NEVER equality-checked against the returned
//     token's ID;
//   - acceptance requires: VerifyAPIToken ok, and allowedID(cfg.AllowedTokenIDs,
//     t.ID) (chain.go:289) — and allowedID accepts ANY id when the list is
//     empty (chain.go:342-347);
//   - ShowAPIToken(t.ID) must succeed for a non-bootstrap principal
//     (chain.go:297-303).
// The stub does NOT model time: `now` is ignored, tokens never expire, and
// StillValid relies on ShowAPIToken's RevokedAt/Expires (chain.go:377-388).
// The len(raw) >= 13 guard makes the stub panic-free for short keys
// (production authenticate would slice token[5:13]; the guard is stub-local).
type StubVerifier struct{ Tokens map[string]config.APIToken }

func (s StubVerifier) VerifyAPIToken(raw string, now time.Time) (config.APIToken, bool, error) {
	if len(raw) < 13 {
		return config.APIToken{}, false, config.ErrInvalidAPIToken
	}
	t, ok := s.Tokens[raw]
	if !ok {
		return config.APIToken{}, false, config.ErrInvalidAPIToken
	}
	return t, true, nil
}
func (StubVerifier) Touch(string) {}
func (s StubVerifier) ShowAPIToken(id string) (config.APIToken, error) {
	for _, t := range s.Tokens {
		if t.ID == id {
			return t, nil
		}
	}
	return config.APIToken{}, config.ErrAPITokenNotFound
}
```

`config.ErrInvalidAPIToken` / `config.ErrAPITokenNotFound` are the sentinel errors `authenticate` branch-checks (`chain.go:284-295`, `:300`, read). The rev-3 claims "the map key is the RAW token and every value's ID MUST be raw[5:13]" and "StubVerifier documents/precisely reproduces production" are **withdrawn**: raw[5:13] is failure attribution only, no equality check exists, and the stub has no time semantics. Parity tests assert `Principal.TokenID == t.ID` (§5.4), which is what production actually authenticates on.

### 5.3 `servertest/gate.go` (2 exported members + 3 private helpers; 5 ≤ 12)

```go
package servertest

import (
	"net/http"
	"strings"

	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
)

// newGate is the single construction path both exported members use, so the
// guard test exercises the same gate the unguarded member returns
// (hub.NewGate; serve.go:315-324 read).
func newGate(opts hub.GateOptions) http.Handler { return hub.NewGate(opts) }

// Gate mounts hub.NewGate with the composer's option surface.
func Gate(opts hub.GateOptions) http.Handler { return newGate(opts) }

// GateWithSubprotocolGuard reproduces serve.go:326-339 (read): ONLY when the
// gate is not UI-auth-wrapped (`if !s.uiAuth`, serve.go:327), a request whose
// Sec-WebSocket-Protocol carries a rush.bearer.* token but does NOT offer
// "rush.v1" is rejected 400. The check is on Sec-WebSocket-Protocol, NOT on
// Authorization. With opts.UIAuth true the guard is bypassed entirely.
func GateWithSubprotocolGuard(opts hub.GateOptions) http.Handler {
	if opts.UIAuth {
		return newGate(opts)
	}
	gate := newGate(opts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasBearerSubprotocol(r) && !offeredSubprotocol(r, "rush.v1") {
			writeProblem(w, http.StatusBadRequest,
				"{\"type\":\"about:blank\",\"title\":\"Bad Request\",\"status\":400}\n")
			return
		}
		gate.ServeHTTP(w, r)
	})
}

// hasBearerSubprotocol / offeredSubprotocol: verbatim copies of
// apiauth/chain.go:435-444 and :446-454 (unexported there; composer copies
// bridges.go:544-560, read this session).
func hasBearerSubprotocol(r *http.Request) bool {
	for _, value := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, item := range strings.Split(value, ",") {
			if strings.HasPrefix(strings.TrimSpace(item), "rush.bearer.") {
				return true
			}
		}
	}
	return false
}

func offeredSubprotocol(r *http.Request, protocol string) bool {
	for _, value := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, item := range strings.Split(value, ",") {
			if strings.TrimSpace(item) == protocol {
				return true
			}
		}
	}
	return false
}
```

### 5.4 Port consumers — exact test bodies (`port_parity_test.go`, package `servertest`; 5 test funcs)

`port_parity_test.go` ships in ST-0 with the three source files, so no port member is ever unwired. These are the EXACT bodies the implementing lane commits (compile/run remains UNVERIFIED here). The `api_events_revoke_test.go` adoption mentioned in rev-3 is a **future plan only**: that file is `package server` today and cannot import servertest until ST-1 completes.

```go
package servertest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

// TestMuxSplitServesPublicAndProtected proves route DISPATCH separation:
// the public mux cannot reach the protected route and vice versa, and the
// protected route requires a real principal (dispatch semantics, per
// NewAPIHandlerSplit `Scope == "none"` partition, routes.go:173-183, and
// protectAPIRoute routes.go:261-291, both read). The two returned handlers
// are NOT compared for interface equality — dispatch is what is asserted.
func TestMuxSplitServesPublicAndProtected(t *testing.T) {
	mk := func(id, scope string) api.APIRoute {
		return api.APIRoute{Method: http.MethodGet, Pattern: "/" + id,
			OperationID: id, Scope: scope, Handler: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }}
	}
	public, protected := MuxSplit([]api.APIRoute{mk("pub", "none"), mk("prot", "read")})
	code := func(h http.Handler, path string, ctx context.Context) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
		return rec.Code
	}
	// The public mux serves the public (scope none) route without a principal.
	if got := code(public, "/api/v1/pub", context.Background()); got != http.StatusOK {
		t.Fatalf("public /api/v1/pub = %d, want 200", got)
	}
	// The public mux must NOT dispatch the protected route (it is not in
	// publicRoutes, so ServeMux answers 404/405 — anything but 200).
	if got := code(public, "/api/v1/prot", context.Background()); got == http.StatusOK {
		t.Fatal("public mux served the protected route")
	}
	// The protected mux must NOT dispatch the public route either.
	if got := code(protected, "/api/v1/pub", context.Background()); got == http.StatusOK {
		t.Fatal("protected mux served the public route")
	}
	// The protected route rejects a request with no principal at the handler
	// boundary (500 problem, routes.go:265-268).
	if got := code(protected, "/api/v1/prot", context.Background()); got != http.StatusInternalServerError {
		t.Fatalf("protected /api/v1/prot without principal = %d, want 500", got)
	}
	// A REAL apiauth.Principal with the required scope reaches the handler.
	ctx := apiauth.WithPrincipal(context.Background(), apiauth.Principal{Scopes: []string{"read"}})
	if got := code(protected, "/api/v1/prot", ctx); got != http.StatusOK {
		t.Fatalf("protected /api/v1/prot with read principal = %d, want 200", got)
	}
}

// TestHealthLimitedRateLimitsIndependently: burst 1 => first 200, second 429
// with Retry-After and the busy body, all without any auth chain.
func TestHealthLimitedRateLimitsIndependently(t *testing.T) {
	now := time.Unix(0, 0)
	limit := apiauth.NewRateLimiter(1, 1, func() time.Time { return now })
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := HealthLimited(public, limit, func() time.Time { return now })
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first = %d, want 200", first.Code)
	}
	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" ||
		!bytes.Contains(second.Body.Bytes(), []byte("Too Many Requests")) {
		t.Fatalf("second = %d retry-after=%q body=%s", second.Code, second.Header().Get("Retry-After"), second.Body.String())
	}
}

// TestRewriteRequestIDIsStampedOnRequestAndResponse: downstream sees a
// non-empty X-Request-Id request header; the response carries tracking headers.
func TestRewriteRequestIDIsStampedOnRequestAndResponse(t *testing.T) {
	var seenReq string
	downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenReq = r.Header.Get("X-Request-Id")
		w.WriteHeader(http.StatusOK)
	})
	h := RewriteRequestID(downstream)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if seenReq == "" || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("request id empty: request=%q response=%q", seenReq, rec.Header().Get("X-Request-Id"))
	}
}

// TestChainAuthenticatesStubTokenAndFingerprintIsNotNoop: full Chain round
// trip with StubVerifier; the principal's TokenID equals the MAP VALUE's ID
// (not raw[5:13]); and FingerprintAuth is shown NOT to be a no-op by driving
// the FULL mounted chain again: a TLS request with a verified peer
// certificate gets CertFingerprint stamped on the downstream principal.
func TestChainAuthenticatesStubTokenAndFingerprintIsNotNoop(t *testing.T) {
	// Production bearer regex: ^rush_[0-9a-f]{8}\.[A-Za-z0-9_-]{43}$
	// (apiauth/chain.go:138, read). raw[5:13] = "deadbeef" is deliberately
	// DIFFERENT from token.ID to prove the ID used for authentication is the
	// map value's ID, not the raw-slice attribution id (chain.go:283).
	raw := "rush_deadbeef." + strings.Repeat("u", 43)
	token := &config.APIToken{ID: "tokID01"}
	verifier := StubVerifier{Tokens: map[string]config.APIToken{raw: *token}}
	cfg := apiauth.ChainConfig{
		AuthConfig: apiauth.AuthConfig{Verifier: verifier, AllowedTokenIDs: []string{"tokID01"}},
		RPS: 10, Burst: 10, MaxBody: 1 << 20,
		TickerFactory: func(time.Duration) apiauth.Ticker { return nil }, // per apiauth.ChainConfig, read
	}
	auth := ChainMiddleware(cfg)
	protected := func(sink *apiauth.Principal) http.HandlerFunc {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := apiauth.PrincipalFrom(r.Context()); ok {
				*sink = p
			}
		})
	}
	// Plain bearer request through the mounted chain (serve.go:621 shape).
	var got apiauth.Principal
	h := auth(FingerprintAuth(protected(&got)))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || got.TokenID != "tokID01" {
		t.Fatalf("status=%d TokenID=%q, want 200 and TokenID=tokID01", rec.Code, got.TokenID)
	}
	if got.CertFingerprint != "" {
		t.Fatalf("plain request must carry no CertFingerprint, got %q", got.CertFingerprint)
	}
	// TLS request traverses the SAME full chain again — auth(FingerprintAuth(
	// protected)) — never a bare fingerprinted handler without the chain.
	cert := selfSignedCert(t)
	tlsReq := httptest.NewRequest(http.MethodGet, "/api/v1/x", nil)
	tlsReq.Header.Set("Authorization", "Bearer "+raw)
	tlsReq.TLS = &tls.ConnectionState{ // requires crypto/tls import
		HandshakeComplete: true,
		PeerCertificates:  []*x509.Certificate{cert},
		VerifiedChains:    [][]*x509.Certificate{{cert}},
	}
	var gotTLS apiauth.Principal
	hTLS := auth(FingerprintAuth(protected(&gotTLS))) // separate capture, separate mount
	rec2 := httptest.NewRecorder()
	hTLS.ServeHTTP(rec2, tlsReq)
	if rec2.Code != http.StatusOK || gotTLS.CertFingerprint == "" {
		t.Fatalf("status=%d CertFingerprint=%q, want 200 and a stamped fingerprint", rec2.Code, gotTLS.CertFingerprint)
	}
}

func selfSignedCert(t *testing.T) *x509.Certificate {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "parity"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// TestGateSubprotocolGuardRejectsBearerWithoutRushV1 pins the guard WITHOUT
// a Hub and WITHOUT relying on nil-Hub accidents: CheckOrigin rejects any
// request carrying an explicit foreign Origin (hub/gate.go:53,73-81, read —
// gorilla's Upgrader checks origin BEFORE hijacking, so the gate answers a
// deterministic 403 on the httptest recorder and a nil Hub/nil Workers is
// never reached). The valid-subprotocol request must therefore pass the
// subprotocol guard and die at the gate's origin check with 403 (NOT 400 —
// a 400 would mean the guard misfired). UIAuth must bypass the guard, and
// the unguarded `Gate` member is tested through its own exported call.
func TestGateSubprotocolGuardRejectsBearerWithoutRushV1(t *testing.T) {
	rejectForeignOrigin := func(r *http.Request) bool { return r.Header.Get("Origin") == "" }
	// Well-formed upgrade request (valid Sec-WebSocket-Key/Version so the
	// gate's handshake pre-checks pass and ONLY the origin decision lands).
	req := func(sub ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/ws", nil)
		r.Header.Set("Sec-WebSocket-Protocol", strings.Join(sub, ", "))
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==") // RFC 6455 example key
		r.Header.Set("Origin", "https://foreign.example")
		return r
	}
	h := GateWithSubprotocolGuard(hub.GateOptions{CheckOrigin: rejectForeignOrigin})
	// Bearer subprotocol without rush.v1: the guard answers 400 before the gate.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req("rush.bearer.abcdefgh"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("guard status = %d, want 400", rec.Code)
	}
	// Valid subprotocol: the guard passes it through; hub.NewGate's origin
	// check rejects the foreign Origin with 403. 400 would be a guard failure.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req("rush.bearer.abcdefgh", "rush.v1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("valid-subprotocol status = %d, want 403 from CheckOrigin (guard passed)", rec.Code)
	}
	// The exported `Gate` member itself (not only the shared guarded path).
	rec = httptest.NewRecorder()
	Gate(hub.GateOptions{CheckOrigin: rejectForeignOrigin}).ServeHTTP(rec, req("rush.v1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Gate status = %d, want 403 from CheckOrigin", rec.Code)
	}
	// UIAuth=true bypasses the subprotocol guard entirely (serve.go:327):
	// the bearer-without-rush.v1 request must reach the gate and get 403
	// from CheckOrigin, NOT 400 from the guard.
	ui := GateWithSubprotocolGuard(hub.GateOptions{UIAuth: true, CheckOrigin: rejectForeignOrigin})
	rec = httptest.NewRecorder()
	ui.ServeHTTP(rec, req("rush.bearer.abcdefgh"))
	if rec.Code == http.StatusBadRequest {
		t.Fatal("UIAuth gate must bypass the subprotocol guard (serve.go:327)")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("UIAuth gate status = %d, want 403 from CheckOrigin", rec.Code)
	}
}
```

(Imports shown are the full list for `port_parity_test.go`: `context`, `crypto/tls` and `strings` are used by the chain/gate tests, `hub` by the gate test; `encoding/pem` was removed with `pem.EncodeToMemory`. The lane reconciles exact `api.APIRoute`/`apiauth.ChainConfig` field names at compile time; every production anchor cited was read this session. Gate origin-check ordering: gorilla's `Upgrader.Upgrade` validates the handshake headers and then checks `CheckOrigin` BEFORE hijacking (`hub/gate.go:73-81` wraps `websocket.Upgrader.CheckOrigin`, read), so the 403 is deterministic on `httptest.NewRecorder` and a nil `Hub`/`Workers` is never dereferenced.)

### 5.5 Unsupported surface — explicit, with where the tests live

The port does **not** claim to reproduce, and provides no member for: the composer's `OnIncoming` dispatch switch (`serve.go:321-323`), UI-auth middleware wiring (`serve.go:340-343`), broker construction/start (`serve.go:604-611`), the event feeder, or the **mounted-chain** behavior differences (401-with-WWW-Authenticate at the listener vs handler-boundary 500 — `api_serve_integration_test.go:108-114` stays in the composer and is the only guard of that boundary). `StubVerifier` is a fake, not a reproduction: it does not model expiry, bootstrap tokens, pins, rate limits, or the `token[5:13]` attribution id. Drift risk of the private copies (`sourceIP`, `retryResponse`, busy body, subprotocol helpers) is recorded as R5: temporary test fixtures, deleted if apiauth exports them.

## 6. Staged sequence — closure walked per stage

### Stage ST-0 — create `rest/servertest` with the port and its parity tests

- Files added: `mux.go`, `chain.go`, `gate.go` (production; 3) and `port_parity_test.go` (5 test funcs, §5.4). Servertest = **4** files (3 port sources + the parity test). Composer 126 unchanged.
- `check_dir_files`: servertest unlisted, 4 ≤ 21 ✓; composer listed row 126 unchanged ✓.
- `check_dir_entries`: `rest` child dirs 2 → 3 ≤ 10 ✓; servertest production files 3 ≤ 10 ✓.
- Compile: leaf package importing `rest/api`, `apiauth`, `hub`, `config` — cannot cycle. UNVERIFIED until the implementing lane builds.

### Stage ST-1 — move the 10 ST files; add the fixture file and the TestMain/isolation copies

Moved files (each with its inventory row): `api_feature_test.go`, `api_openapi_test.go`, `api_openapi_feature_test.go`, `api_read_contract_test.go`, `api_read_messages_pagination_test.go`, `api_read_errors_test.go`, `api_events_revoke_test.go`, `api_session_resolution_test.go`, `api_session_handlers_test.go`, `api_runs_test.go`. They become `package servertest` files in `rest/servertest`.

**Corrected closure claim (review E)**: this move is NOT a no-helper closure — it is **closure by duplication**. New file `rest/servertest/read_fixture_test.go` carries copies of `apiReadFixture` (type `api_read_handlers_test.go:23`, methods `ListSessions` `:29`, `GetSession` `:33`, `ListMessages` `:42`, **`ListModels` `:46` — the `APIReadStore` interface `rest/api/read.go:21-27` requires all four methods, so a copy missing `ListModels` does not compile**) and `apiReadRequest` (`:50`), needed by `api_read_contract_test.go` (`:14,18,89,90,97,99,106,113`) and `api_read_messages_pagination_test.go` (`:19,29,57,62,71,78,86,91,98,111`). The composer's `api_read_handlers_test.go` keeps its originals (it stays: it mixes the pure-stub read route surface with `newAttachmentsTestApp` at `:194`, read). No other duplicate insert is needed: `escapedJSONValue` is defined in `api_read_models_security_test.go` (`:14`) which now **stays**, and its staying consumer `api_read_handlers_test.go:203,205,207` therefore needs no copy — the rev-3 insert paragraph is withdrawn.

**TestMain / config isolation (review E)**: every moved file loses the composer `TestMain` (`main_test.go:15`, `testguard.Main`), so ST-1 adds `rest/servertest/testmain_test.go` (package `servertest`): `func TestMain(m *testing.M) { testguard.Main(m) }` plus a copy of `TestGlobalConfigPathsAreIsolated` (`main_test.go:17-31`, read: resolves `config.GlobalConfig()`/`config.GlobalConfigData()` and asserts both directories resolve under `os.TempDir()`). Import `github.com/PHPCraftdream/rush/internal/kit/dev/testguard` (as in `main_test.go:10`). Caller-side `t.Setenv` isolation (e.g. `api_read_models_security_test.go:58-60`) is explicitly declared **insufficient** proof that a destination package is config-isolated; the package-level `testguard.Main` + isolation test are the proof, at anchors `main_test.go:15-31`.

Deliberate NON-moves (closure decisions, owner = ST-1): `api_events_behavior_test.go` and `api_events_handler_test.go` stay because staying `finalization_wiring_test.go:368-379,392-417` consumes `apiEventsRequest` (`api_events_behavior_test.go:16`), `awaitAPIEventsSignal` (`:38`), `publishOnFirstWrite` (`:71`), `apiEventsFlushRecorder`/`apiEventsTestStore` (`api_events_handler_test.go:27,16`) — read this session. `api_events_test.go` and `api_events_isolation_test.go` stay per §8.2 (no independent revert-check). `api_read_models_security_test.go` stays per §8.2 (stub-side projection).

Closure walk (every mover-touching edge from the regenerated `helper_uses.tsv`; each endpoint read this session):

- Inbound to `api_read_contract`/`pagination`: `apiReadFixture`, `apiReadRequest` — closed by `read_fixture_test.go` (duplication, stated above). Inbound to `api_read_errors`: `captureHandler` (type, `api_feature_test.go:249`), `waitForRecords` (`:311`) — both move (ST) ✓; sole users of `captureHandler` are `api_feature_test.go` and `api_read_errors_test.go`. Own fixture `apiReadErrorStore` is file-local (`api_read_errors_test.go:16`).
- `api_events_revoke`: zero external helper edges (`revokedTokenVerifier`/`revokeTicker` file-local, `api_events_revoke_test.go:12-25`, read). `api_session_resolution`: zero. `api_session_handlers`: `sessionHandlerStore` file-local (`:18-50`, read). `api_runs`: zero. `api_openapi`/`api_openapi_feature`: zero (the rev-2 `client` edge was `&http.Client{}`, `api_openapi_test.go:82`). `api_feature`: defines its own `captureHandler` family; zero inbound.
- Outbound: no staying composer file uses any mover's helper (regenerated `helper_uses.tsv` def-file column checked: mover-named defs appear only as defs for other movers or the documented duplicates).

Requalification table (ST-1; every target verified at its bridge or decl line this session; compile is the backstop):

| Composer symbol | Port to | Proof |
|---|---|---|
| `APIRoute` | `api.APIRoute` | alias `bridges.go:47`; type `rest/api/routes.go:21` |
| `NewAPIHandler` | `api.NewAPIHandler` | `routes.go:169` |
| `NewAPIHandlerSplit` | `api.NewAPIHandlerSplit` | `routes.go:173` |
| `APIRoutes` | `api.APIRoutes` | `routes.go:32` |
| `APIRoutesWithDeps` / `APIReadStore` | `api.APIRoutesWithDeps` / `api.APIReadStore` | `read.go:74` / alias `bridges.go:50`, interface `read.go:22-27` (incl. `ListModels` `:26`) |
| `APIMessage` | `api.APIMessage` | `compat.go:37` (`APIMessage = wire.APIMessage`) |
| `BuildOpenAPIDocument` | `api.BuildOpenAPIDocument` | `routes.go:291` |
| `apiSSERevocation` | `api.APISSERevocation` | `bridges.go:297-301` |
| `NewAPIEventLog` | `api.NewAPIEventLog` | `bridges.go:283` |
| `apiEventMaxSessions` / `apiEventSubscriberCap` | `api.APIEventMaxSessions` / `api.APIEventSubscriberCap` | const block `bridges.go:132-133` (`apiEventSubscriberCap = api.APIEventSubscriberCap` at `:133`) |
| `NewAPIRunRegistry` | `api.NewAPIRunRegistry` | `runhandlers.go:389` |
| `validAPIRunTransition` (composer-level bridge; api target `ValidAPIRunTransition`) | `api.ValidAPIRunTransition` | bridge func `bridges.go:276-278` (`validAPIRunTransition(from, to APIRunState) bool { return api.ValidAPIRunTransition(...) }`); `runhandlers.go:495`; used `api_runs_test.go:59-60` |
| `APIRun` | `api.APIRun` | alias `bridges.go:63` |
| `apiRunMaxRetained` / `apiRunTTL` | `api.APIRunMaxRetained` / `api.APIRunTTL` | `bridges.go:139-140`; used `api_runs_test.go:69,93,105,113` |
| `ErrAPIRunRegistryFull` | `api.ErrAPIRunRegistryFull` | `bridges.go:174`; used `api_runs_test.go:98` |
| `APIRunQueued`/`APIRunState`/other run states | `wire.*` via `api` compat aliases | `rest/api/compat.go:26` |
| `apiSessionWriteRoutes` | `api.APISessionWriteRoutes` | bridge func `bridges.go:210-215` (`func apiSessionWriteRoutes(store APIWriteStore) []APIRoute { return api.APISessionWriteRoutes(store) }`; target `rest/api/read.go:325`); used `api_session_handlers_test.go:54` |
| `ResolvePinnedRoute` | `apiauth.ResolvePinnedRoute` | `bridges.go:454-455` |
| `ResolvePinnedCommand` | `apiauth.ResolvePinnedCommand` | `bridges.go:448-450`; used `api_session_resolution_test.go:51` |
| `RouteClassIsKnown` | `apiauth.RouteClassIsKnown` | `bridges.go:460`; used `:27` |
| `SessionResolutionFor` / `SessionResolutionCommands` | `apiauth.*` | `bridges.go:462-466`; `apiauth/resolution.go:187` |
| `commandScopes` | `hub.CommandScopesSnapshot()` (call) | `bridges_ws.go:353`; `hub/scope.go:277-287`; used `api_session_resolution_test.go:13,19,95,98,110` |
| `lowercaseASCII` | `api.LowercaseASCII` | `bridges.go:238-239`; used `api_openapi_test.go:48` |
| `CmdDeleteSession`/`CmdLoadMessages`/other `Cmd*` | `wire.Cmd*` | `bridges_ws.go:172-175`; used `api_session_resolution_test.go:40-47` |
| `SessionResolutionFor` caller-side constants | unchanged keys | `hub/scope.go:15` table read |
| `NewVerifiablePrincipal` / `Principal` / `Ticker` | `apiauth.*` | `bridges.go:442-443`; `apiauth/chain.go:481`/`:44` |
| `WithPrincipal` | `apiauth.WithPrincipal` | `apiauth/chain.go:64`; used `api_feature_test.go:24,87,133`, `api_openapi_test.go:76` |
| `APIProblem` | `apiauth.APIProblem` | `bridges.go:372` |
| `TokenVerifier` | `apiauth.TokenVerifier` | `bridges.go:366`; `apiauth/chain.go:73-77` |

(`apiEventMaxSessions`/`apiEventSubscriberCap` rows are retained defensively: the §6-ST files themselves no longer use them, but the table is the complete identifier map for the moved set; entries not used by any mover are marked so at implementation review.)

- Files after: composer 126 → **116** = 111 tests + 5 production (121 − 10 test files); servertest 4 → **16** = 3 production + 13 test files (10 moved + `read_fixture_test.go` + `testmain_test.go` + `port_parity_test.go`).
- `check_dir_files`: servertest unlisted, 16 ≤ 21 ✓ (**5 free slots**); composer listed row 126 → 116, decrease-only ✓.
- `check_dir_entries`: composer production 5 ≤ 10 unchanged; servertest production 3 ≤ 10 ✓; `rest` child dirs 3 ≤ 10 ✓.
- Test-func conservation: 353 total; ST-1 moves **30** funcs (7+2+2+3+2+1+1+6+2+4, recomputed from `file_tests.tsv`); API-1 moves **18** (7+7+2+2); composer retains **305**. Servertest gains 5 parity funcs + 1 isolation test func (additive): **36 `func Test*` in 13 test files** (30 moved + 5 parity + 1 isolation; `read_fixture_test.go` contributes 0; `TestMain` is a lifecycle function and is not a `Test*`).
- Compile: identifiers requalified per the table; only staying-file references to movers' helpers are the two duplicated read fixtures. UNVERIFIED until built/tested.

### Stage API-1 — move the 4 permissions files into `rest/api`

Moved: `api_permissions_test.go` (7 test funcs), `api_permissions_gaps_test.go` (7), `api_permissions_handlers_test.go` (2), `api_permissions_contract_test.go` (2) — as `package api_test` files in `rest/api`.

Closure walk (regenerated graph, endpoints read): `api_permissions_gaps_test.go` ← `apiPermissionTestService` (`api_permissions_test.go:14`), `newAPIPermissionTestService` (`:23`), `newAPIPermissionTestTimer` (`:57`), `permissionTestEnv` (`:68`), `newTestPermissionBroker` (`:75`), `awaitPermission` (`:86`); `api_permissions_handlers_test.go` ← `newAPIPermissionTestService`, `newAPIPermissionTestTimer`; `api_permissions_contract_test.go` ← `permissionHandlerRequest` (`api_permissions_handlers_test.go:16`). All four move together; no staying file uses any of these helpers (regenerated TSV checked).

Requalification (API-1; verified this session): `NewAPIPermissionBroker`→`api.NewAPIPermissionBroker` (`permissions.go:98`); `APIPermissionBroker`→`api.APIPermissionBroker` (same file); `APIPermissionRoutes`→`api.APIPermissionRoutes` (`permissions.go:448`); `apiPermissionEvent`→`api.APIPermissionEvent` (`bridges.go:86`); `apiPermissionTimer`→`api.APIPermissionTimer` (`bridges.go:90`); `APIPermissionRequest`→`api.APIPermissionRequest` (`bridges.go:80-82`; type `permissions.go:35`; used `api_permissions_test.go:86,102`); `redactPermissionPath`→`api.RedactPermissionPath` (`bridges.go:311-314`; used `api_permissions_test.go:305,308`); the **`idempotencyStore` entry is deleted** (unused: only `bridges.go:94-97,321-327` reference it; zero test-file users — grep then read); sentinel errors `ErrAPIPermissionUnknown`/`ErrAPIPermissionDecided`/`ErrAPIPermissionDecision`→`api.*` (`bridges.go:175-177`; used `api_permissions_test.go:180,183,189,193`, `api_permissions_gaps_test.go:71,135,138,156,159,162`); limits `permissionDescriptionLimit`→`api.PermissionDescriptionLimit`, `maxPendingPermissionsPerSession`→`api.MaxPendingPermissionsPerSession` (`bridges.go:154-155`; used `api_permissions_gaps_test.go:107,120`); `WithPrincipal`→`apiauth.WithPrincipal` (`api_permissions_handlers_test.go:20`; `apiauth/chain.go:64`), `NewAPIHandler`→`api.NewAPIHandler` (`:47,42`), `APIRoutes`→`api.APIRoutes` (`:74,86`), `BuildOpenAPIDocument`→`api.BuildOpenAPIDocument` (`:86`); `Principal`→`apiauth.Principal` (`apiauth/chain.go:44`).

**TestMain / config isolation**: API-1 adds `rest/api/testmain_test.go` (package `api_test`) with the same `testguard.Main` + `TestGlobalConfigPathsAreIsolated` copies (anchors `main_test.go:15-31`, same reasoning as ST-1).

- Files after: composer 116 → **112** = 107 tests + 5 production; `rest/api` 15 → **20** = **13 test files** (8 existing + 4 moved + `testmain_test.go`) + 7 production. Test funcs: rest/api currently has **24** `func Test*` across its 8 test files (`file_tests.tsv`); after API-1 it has **43** (24 existing + 18 moved + 1 isolation copy).
- `check_dir_files`: composer row 116 → 112 decrease-only ✓; `rest/api` unlisted, 20 ≤ 21 — **exactly 1 slot of headroom** — the final state has NO spare route for any further rest/api test file this cycle.
- `check_dir_entries`: `rest/api` production 7 ≤ 10 unchanged ✓.
- Compile: `api_test` external test package may import `api` and `apiauth`; no cycle. UNVERIFIED until run.

Deliberately rejected moves this cycle — run family stays (7 files: `api_run_handlers_test.go`, `api_run_start_errors_test.go`, `api_run_backend_test.go`, `api_run_backend_cancel_order_test.go`, `api_run_backend_policy_test.go`, `api_run_custom_role_admission_test.go`, `task76_api_run_selection_admission_test.go`) plus `task76_api_run_backend_test.go` and `api_run_integration_test.go`. The rev-3 correction stands: `apiRunWriteRoutes` calls exactly `api.APIRunWriteRoutes` (`bridges.go:206-210`; `rest/api/routes.go:129-141` read) — registry semantics are NOT a reason to stay. Verified reasons to stay: (1) composer fixtures — `api_run_backend_test.go:176,341`, `task76_api_run_backend_test.go:80`, `api_run_integration_test.go:134,155` use `newAttachmentsTestApp` / `startPolicyServer`+`NewWithPolicy` (read); (2) family-internal helper closure (`apiRunHandlerEnv` `api_run_handlers_test.go:120`, `apiRunRequest` `:98`, `newAPIRunBackendGateApp` `api_run_backend_test.go:171`). Arithmetic: after ST-1 servertest has 5 free slots (16/21) — the 9-file family still cannot fit fully; recorded debt.

Final state: composer 112 (allowlist row 112), `rest/api` 20 (unlisted, ≤21, 1 slot), servertest 16 = 3 production + 13 test files / 36 `func Test*` (unlisted, ≤21), all other destinations unchanged. Listed allowlist rows touched: composer only, 126 → 116 → 112 (two decreases, one row). `apiauth 25`, `wsapi 39`, `wsconfig 31` rows untouched.

## 7. Behavior identity (what moves, what the port preserves)

No production file changes: moves + requalification + the duplicated read fixtures + `testmain_test.go` copies + four new servertest files only; every moved `func Test*` name is unchanged. Observable REST/WS behavior is untouched because production is untouched. The port mirrors specific `serve.go` surfaces line-by-line (§5 anchors) and claims equivalence **only** for the surfaces its parity tests pin (§5.4); it explicitly does NOT claim composer-dispatch, mounted-chain-401, UI-auth wiring, broker, feeder, or `StubVerifier`-time-semantics equivalence (§5.5). The composer-copy/`apiauth`-export pairing (`setAPIResponseHeaders` vs `apiauth.SetAPIResponseHeaders`, `bridges.go:478` vs `apiauth/response.go:57`) is same-source per the copy comments but not compile-enforced — drift risk R5.

## 8. Verification matrix (implementing lane; NOT run here — all UNVERIFIED)

1. Per stage: `go build ./...`; `go vet ./internal/serve/server/...`; `go test ./internal/serve/server/...`.
2. **Per moved guard, a specific production revert-check** (each named test must FAIL when the named production behavior is reverted; a diff check does not count). Downgrades and stays from review 3 are marked:
   - `api_feature_test.go` → `rest/api/routes.go` scope guard: revert = skip scope authorization in `NewAPIHandler`; `TestAPIScopeGuardMatrix` fails (expects 500/no-handler-call without principal, `:44-51` — the matrix asserts 403-with-exact-problem-body for insufficient scope and handler-not-called; **Counted.**
   - `api_openapi_test.go` → builder **determinism**: revert = make `BuildOpenAPIDocument` output order/input-dependent; `:23-29` fails. The rev-3 "mutate one route entry" revert is **withdrawn** (expectations derive from the same `APIRoutes()` table, `:18,41-50`); route-table mutation protection is **UNVERIFIED** and no longer counted. `api_openapi_feature_test.go` → doc ⊆ table: the expected set `want` is **derived from the same `APIRoutes()` table** (`:43-44`), so this is NOT an independent route expectation and must not be counted as route-table protection; the counted reversion is **builder emits an operation absent from the routes table** — `:55-56` (`unexpected document operation`) fails — plus determinism (`:23-29`, `OpenAPI bytes differ`). **Counted on those two reversions only.**
   - `api_read_contract` / `_pagination` / `_errors` → `rest/api/read.go` handler bodies: revert = change a read status/pagination/error mapping; the exact-status/body assertions fail (call sites `api_read_contract_test.go:89-113`, `api_read_messages_pagination_test.go:62,71,78`, `api_read_errors_test.go` exact-body assertions). **Counted.**
   - `api_events_revoke_test.go` → `api.APISSERevocation`: the assertion is that the revocation watcher **channel closes** when the token verifier denies the principal (`:31-40`: feed the ticker, then `select` on `closed` with a 3s timeout — read). Revert = make revocation a no-op (watcher never closes); the `t.Fatal("revocation watcher did not close...")` at `:39` fires. **Counted.**
   - `api_session_resolution_test.go` → `apiauth/resolution.go` table + `hub/scope.go` `CommandScopesSnapshot`: revert = drop one resolution entry; `TestSessionResolutionTableExhaustive` / `...CommandSetMatchesScopeCommandSet` (`:12-19,93-110`) fail. **Counted.**
   - `api_session_handlers_test.go` → `rest/api` session write handlers (`apiSessionWriteRoutes` bridge `bridges.go:210-215`): the test drives the **production** `NewAPIHandler` over the production write-route table with a **stub store** (`sessionHandlerStore`, `:18-50`, read), so it guards route mapping and handler statuses only. Revert = change a write-route status/mapping in `rest/api/read.go` (`APISessionWriteRoutes`, `read.go:325`); the exact-status assertions fail. It does NOT exercise the production store behavior. **Counted on route/status mapping only.**
   - `api_runs_test.go` → `rest/api/runhandlers.go` registry: revert = remove the registry-full error; `:98` fails. Revert = remove TTL expiry; `:118-119` (`run retained at TTL boundary`) fails. **Corrected anchor**: `:113-115` is only the pre-TTL sanity assertion (`run expired before TTL`) and `:113` itself is the TTL advance, not an expiry check. `validAPIRunTransition` revert (`api_runs_test.go:59-60`) is counted on the transition-table, not the registry. **Counted.**
   - **`api_events_test.go` / `api_events_isolation_test.go`: STAY in composer (moved back).** Their cap assertions compare against the shared `apiEventMaxSessions`/`apiEventSubscriberCap` constants (`api_events_test.go:64`; `api_events_isolation_test.go:126,140,149`), so raising the production constant passes; the rev-3 revert-check claim ("raise the cap ⇒ :140-149 fails") is **withdrawn**. Reverting cap *enforcement* (not the constant) may still fail them, but that was never an independent expected constant, so per the review they are not counted; they stay.
   - **`api_read_models_security_test.go`: STAYS in composer.** The secret non-exposure is produced by the **test stub store** (`apiReadModelSecurityStore.ListModels` projects only `ID/Name/Provider`, `:47-53`, read) — the production projection is not exercised; rev-3's counting of it as protection is **withdrawn**. The gap (production ListModels projection guard) is recorded as backlog.
   - `api_permissions_test.go` → broker sentinel errors (revert = drop a sentinel ⇒ `:180-193` fails); `api_permissions_gaps_test.go` → broker enforcement of `PermissionDescriptionLimit`/`MaxPendingPermissionsPerSession` (revert = remove limit enforcement, `:107,120` fail; note the *constants* are shared, so constant-value reverts are not counted — enforcement reverts are); `api_permissions_handlers_test.go` → the permission **HTTP endpoint handlers** with broker wiring (`:16-45`, read): the request principal is injected with `apiauth.WithPrincipal` (`:20`), which **bypasses the production auth chain by design** — this test guards the permission endpoint's status codes and exact problem bodies, and **no chain/authentication coverage is claimed or counted for it**. **Counted on handler behavior only.**
   - `api_permissions_contract_test.go`: **only** `TestAPIPermissionAnswerBadRequestsHaveExactProblemBodies` (`:32`) is counted (permissions.go problem bodies). `TestAPIPermissionProductionFilesDoNotChangeSessionApprovalPolicy` (`:10-29`) is a vacuous `os.ReadDir(".")` scan — passes empty before and after; not counted; the session-approval containment it gestures at has **no effective automated guard** — backlog.
   - Any moved guard for which no such production-negative case can be stated must stay in the composer; the walk above states each; the implementing lane must re-verify each by actually reverting ("test fails", not "diff nonempty").
3. Importer matrix: `go build` covers production importers — composer imported by `internal/serve/cmd/cli/root.go:38` and `internal/serve/cmd/admin/serverctl/serve/serve.go:21`; `rest/api` imported by `rest/apibatch` and the composer. `go build` does not cover test-only importers, so the lane must also run `go test ./internal/serve/cmd/cli/ ./internal/serve/cmd/admin/serverctl/serve/` and build `./internal/serve/server/server/r15bfixture/` (importers verified by reading: `web_cleartext_command_test.go:13`, `web_cleartext_execute_test.go:17`, `serve_api_shutdown_order_test.go:12`, `r15bfixture/main.go:23`).
4. Import hygiene: no production package may import `rest/servertest` (grep check); servertest imports only `rest/api`, `apiauth`, `wire`-state types, `hub` (gate.go only), `config` (StubVerifier), `internal/config` (TestMain copies use `kit/dev/testguard` + `internal/config`).
5. Guards per stage: `.githooks/check_dir_files.sh`, `.githooks/check_dir_entries.sh`, `.githooks/check_layers.sh`; `git diff .githooks/dir_files_allowlist.txt` must show exactly the composer row decreasing (126 → 116 → 112) and nothing else.
6. Guard definitions behind stage arithmetic: `check_dir_files.sh:31` `MAX_FILES=21`; `check_dir_entries.sh:37-38` `MAX_FILES=10`/`MAX_DIRS=10`, tests excluded by default.

## 9. Risks and estimate

- R1 (medium): the 10 ST files' requalification may surface identifiers beyond the §6 tables (bodies read at cited call sites, not end-to-end for every file). Compile catches each.
- R2 (**resolved by design, verified by the lane**): moved tests leave the composer `TestMain`; both destinations now ship `testguard.Main` + `TestGlobalConfigPathsAreIsolated` copies (§6). Caller-side `t.Setenv` alone is not accepted as proof of isolation.
- R3 (structural): `rest/api` headroom **1 slot** (20/21) — effectively full; servertest 5 free slots (16/21); the run-family (9 files) cannot fit either destination this cycle — recorded debt.
- R4 (accepted): composer debt 126 → 112; the remaining 107 files are composer-composition tests or helper satellites by design.
- R5 (drift): servertest's private copies (`sourceIP`, `retryResponse`, 429 body, subprotocol helpers) and the duplicated read fixtures must be deleted by the later lanes that export the apiauth helpers or split `api_read_handlers_test.go`; noted in `inventory.tsv` fixture_note for the affected movers.
- Estimate: ST-0 + ST-1 + API-1 ≈ 1 lane-day — **14 moved test files**, plus **3 port source files**, **1 parity test file** (`port_parity_test.go`, 5 funcs), **1 read fixture file** (`read_fixture_test.go`, 0 funcs), and **2 `TestMain` files** (`testmain_test.go` in each destination, each carrying `TestMain` + 1 isolation test) = 21 new-or-moved test files + 3 port sources; 2 allowlist-row edits; guard/test runs by the implementing lane.

## 10. UNVERIFIED list

1. No go command, guard script, or test was run in this lane; every "compiles/passes/fails-on-revert" statement is definitional (closure walked on paper), not observed.
2. `check_layers.sh` content not opened; composer production imports verified at `serve.go:12-19` and `bridges_ws.go:10-13` (read).
3. Full file bodies read only at the cited anchors for several movers (e.g. `api_openapi_test.go`, `api_read_messages_pagination_test.go`, `api_runs_test.go`, `api_session_resolution_test.go`); classification rests on cited call lines + the regenerated, endpoint-checked helper graph.
4. Whether any moved test depends on composer `init()`/package-var order in `bridges*.go` — checked only by compile in the implementing lane.
5. `api.APIModel` / `api.APIPermissionEvent` / `api.APIPermissionTimer` export names verified at bridge/use sites (`bridges.go:82-97`, `read.go:26`), not each at its `type` declaration line.
6. The 62 `raw-candidate` method edges in `helper_uses.tsv` are heuristic candidates only — not audited; they matter only if a future move set touches their endpoints.
7. Production route-table mutation has **no demonstrated revert-check** from the openapi tests (expectations are table-derived); protection of the exact route table contents remains UNVERIFIED and is backlog (§8.2).
8. Production ListModels secret projection has no automated guard (the only test stubs it away); UNVERIFIED/backlog (§8.2).
9. Exact `api.APIRoute` / `apiauth.ChainConfig` field names used in §5.4 test bodies to be reconciled at compile time (struct decls read at `routes.go:21-30`, `chain.go` ChainConfig block, but not every field re-read).
