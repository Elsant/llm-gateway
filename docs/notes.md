# Notes

## Day 2: Messages API types (now `internal/provider/anthropic/api/types.go`)

Source of truth: the HTTP API reference (https://docs.anthropic.com/en/api/messages), not the SDK.

### Not supported yet
- `content` as a plain string (`"content": "Hello"`). Only the array of blocks is supported.
- `system` as an array of text blocks. Only the string form is supported.
- Content blocks other than `text` (image, tool_use, tool_result, thinking, ...).
- `usage.cache_creation_input_tokens` / `cache_read_input_tokens`.
- Request params: top_p, top_k, tools, tool_choice, thinking, ...

### omitempty: where it helps, where it hurts
omitempty drops a field when it holds the type's zero value. That's only safe
when the zero value means the same as "not sent".

| Field | Tag | Why |
|---|---|---|
| model, max_tokens, messages | no omitempty | Required. If one is empty, the API should reject it with an error instead of the field silently disappearing. |
| system | omitempty | `""` means "no system prompt", same as not sending it. |
| temperature | `*float64` + omitempty | `0` is a real value (deterministic sampling). A plain `float64` + omitempty would drop 0, and the API would fall back to its default of 1.0. A pointer makes nil mean "not set" and `&0.0` send `0`. |
| stop_sequences | omitempty | Both nil and an empty slice mean "none". |
| stream | omitempty | `false` is the API default. |
| metadata | `*Metadata` + omitempty | omitempty never drops a non-pointer struct. Use a pointer (or the `omitzero` tag, Go 1.24+). |

General rule: when the zero value means something different from "absent", use
a pointer (or `omitzero` with an `IsZero()` method).

### Nullable fields in the response
- `stop_sequence` is `null` unless `stop_reason == "stop_sequence"` → `*string`.
  `null` decodes to `nil`. A plain `string` would turn `null` into `""`, and you
  could no longer tell "no stop sequence" from "matched an empty string".
- `stop_reason` is always set in non-streaming responses (it is `null` only in the
  streaming `message_start` event), so it stays a `string` for now. When we add
  streaming, revisit this.
- Decoding: `null` into a non-pointer field is a no-op (the field keeps its zero
  value), not an error.

## Day 3: buildRequest (`cmd/gateway/request.go`)

### Defaults
- `defaultModel = "claude-opus-5-5"`: the current default model per the Claude API
  docs (checked 2026-11). Use the bare ID; never append a date suffix.
- `defaultMaxTokens = 16000`: recommended for non-streaming requests. Too low and
  the answer is cut off mid-thought (`stop_reason: "max_tokens"`); much higher
  risks HTTP timeouts. Streaming requests can go up to the model's 128K cap.

### Sampling params are rejected on claude-opus-5-5
`temperature`, `top_p` and `top_k` are removed on Claude Opus 5.5: sending any of
them returns **400**. The Day 2 `main.go` sent `temperature: 0` with this model,
so that request would have failed. `buildRequest` leaves `Temperature` nil, and
`*float64` + omitempty drops the key from the JSON.
The field stays in `MessageRequest` for older models, but don't set it for
`claude-opus-5-5`. (From API version `2026-10-21` these params return 400 on
every model.)

### Errors
- First real error in the project: `errEmptyPrompt` for an empty or
  whitespace-only prompt (`strings.TrimSpace`). It's a package-level
  `errors.New` value, so callers can check it with `errors.Is`.
- Marshal errors are wrapped with `fmt.Errorf("build request: %w", err)`, so the
  cause stays reachable through `errors.Is`/`errors.As`.

### Shadowing
`if _, err := f(); err != nil` declares a new `err` that hides the outer one.
When `err` already exists, reuse it: `_, err = f()`. Check with:

    go install golang.org/x/tools/go/analysis/passes/shadow/cmd/shadow@latest
    go vet -vettool=$(go env GOPATH)/bin/shadow -strict ./...

## Week 2 (days 8-12): what landed

- `gateway.Provider` interface, declared by the consumer (`internal/gateway`),
  two implementations: `provider/anthropic` and `provider/echo`.
- Typed errors: `*gateway.APIError` + `ErrUnauthorized` / `ErrRateLimited`
  matched through a custom `Is` method.
- Layout: `cmd/gateway`, `internal/config`, `internal/gateway`,
  `internal/provider/...`. No `utils`, no import cycles.
- Tests: table-driven, `httptest` fake server, `t.Helper` / `t.Cleanup`,
  fuzz tests for response and error parsing. golangci-lint + GitHub Actions.

## Day 13: idiomatic review

What the review found and how it was fixed (commit `e38c676`):

| Finding | Why it is not idiomatic | Fix |
|---|---|---|
| `main` called `os.Exit` in four places | `os.Exit` skips deferred calls, and `main` can't be tested | `run(ctx, args, getenv, stdout, stderr) int`; `main` only wires `os.*` and exits |
| Ctrl+C killed the process mid-request | `context.Background()` is never cancelled | `signal.NotifyContext(ctx, os.Interrupt)` |
| Error prefixes `send request:`, `decode response:`, `anthropic api:` mixed | The caller can't tell which provider failed | Wrap once at the package boundary: `anthropic: ...` |
| Header names in lower case | `Header.Set` canonicalizes anyway; source should show the real key | `X-Api-Key`, `Anthropic-Version`, `Content-Type` |
| One test table with a `wantOK` switch | Two kinds of cases in one table, half the fields unused per row | `TestComplete_Success` + `TestComplete_Errors` |

Rule of thumb that came out of it: **everything that touches the process
(`os.Args`, `os.Getenv`, `os.Stdout`, `os.Exit`, signals) lives in `main`;
everything else takes those as parameters.** Same idea as `config.Load(args, getenv)`.

## Day 14: errors and interfaces through a Rubyist's eyes

### Interfaces

| Ruby | Go |
|---|---|
| Duck typing at runtime: `respond_to?(:call)` or just call it and rescue `NoMethodError` | Duck typing at compile time: a type satisfies an interface if it has the methods. No `implements` keyword |
| Modules (`include Comparable`) bring behaviour *into* a class | Interfaces bring nothing; they only describe what a caller needs. Code reuse is embedding, not interfaces |
| The library defines the "interface" (base class, module) and you inherit from it | The **consumer** declares the interface it needs. `gateway.Provider` lives next to the code that calls `Complete`, not in `provider/anthropic` |
| Big classes with many methods are normal (`ActiveRecord::Base`) | Small interfaces win: `io.Reader` has one method. "The bigger the interface, the weaker the abstraction" |

Things that surprised me:
- **Accept interfaces, return structs.** `anthropic.New` returns `*Client`,
  not `gateway.Provider`. Callers get the interface implicitly when they need
  it, and keep access to everything else.
- **`var _ gateway.Provider = (*Client)(nil)`** is the only way to say
  "this type implements that interface" — a compile-time assertion, not a
  declaration. In Ruby the closest thing is a spec.
- **Nil interface vs interface holding a nil pointer.** A `Provider` holding
  `(*Client)(nil)` is *not* `== nil`. Ruby has one `nil`; Go has typed nils.
- Faking a dependency needs no mocking library: `echo.Provider` is a
  ten-line struct. In RSpec I'd reach for `instance_double`.

### Errors

| Ruby | Go |
|---|---|
| `raise` unwinds the stack until some `rescue` catches it | An error is a return value. Every call site decides: handle, wrap, or return |
| Exception class hierarchy: `rescue Net::HTTPError` | Sentinels (`ErrRateLimited`) compared with `errors.Is`; types (`*APIError`) extracted with `errors.As` |
| `raise MyError, "msg"` with a `cause` set implicitly | `fmt.Errorf("anthropic: %w", err)` — wrapping is explicit, `%w` keeps the chain |
| `retry`, `ensure` | No retry keyword; `defer` instead of `ensure` |
| Exceptions for control flow are common (`ActiveRecord::RecordNotFound` -> 404) | `panic` is for bugs only; "not found" is an ordinary error value |

Things that surprised me:
- **`errors.Is` vs `errors.As`.** `Is` asks "is this *that* error?" (a value,
  walks the chain comparing). `As` asks "is there an error of *this type* in
  the chain? give it to me" (fills a pointer). `*APIError` implements a custom
  `Is`, so a 429 `APIError` *is* `ErrRateLimited` without being the same value.
- **Wrap once per boundary.** Adding context at every level gives
  `anthropic: send request: Post "...": dial tcp: ...` — readable, but only if
  each layer adds something new.
- **The happy path is on the left.** `if err != nil { return ... }` early,
  no `else`. After a week it reads faster than nested `begin/rescue`.
- Error strings are lower case, no trailing punctuation or newlines
  (staticcheck ST1005). The multi-line "hint" had to move out of the error
  into `main`.

### Self-check for the end of week 2
- [ ] Explain `errors.Is` vs `errors.As` without notes.
- [ ] Explain why the interface lives with the consumer.
- [ ] From scratch, no hints: an interface, two implementations, a
      table-driven test.
- [x] CI green.

## Day 15: goroutines and WaitGroup (`examples/fetchall`)

Week 3 starts. No gateway changes today (theory + experiments); the
experiment is `examples/fetchall`: fetch N URLs concurrently, print the time
of each request.

### Concurrency is not parallelism
- **Concurrency** is about *structure*: the program is split into
  independently running pieces (goroutines) that can make progress
  interleaved.
- **Parallelism** is about *execution*: pieces actually run at the same
  instant on different cores.
- A concurrent program on one core is still concurrent, just not parallel.
  `fetchall` is mostly waiting on the network, so it gains from concurrency
  even with `GOMAXPROCS=1`.
- Ruby comparison: MRI threads are concurrent but, because of the GVL, not
  parallel for Ruby code. They still help for I/O — the same reason
  `fetchall` is fast. Goroutines are concurrent *and* parallel, and cost
  ~2 KB of stack instead of an OS thread.

### What `fetchall` shows
- 20 requests × 100 ms finish in ~100 ms wall time, not 2 s (checked in
  `TestFetchAll_Concurrent`).
- **Results without a mutex**: allocate `results := make([]result, n)` up
  front; goroutine `i` writes only `results[i]`. Different slice elements
  are different memory locations, so there is no data race; `wg.Wait()`
  makes all writes visible to the caller. `go test -race` agrees.
- **Order is preserved for free** by indexing, no sorting afterwards.
- **One failure doesn't stop the others**: each goroutine records its own
  error. (Stopping everything on the first error is `errgroup` + context —
  later this week.)

### WaitGroup rules
- `wg.Add` must happen *before* `go`, not inside the goroutine, or `Wait`
  may return before the goroutine has registered.
- Go 1.25+: `wg.Go(func() { ... })` does `Add(1)`, `go` and `defer Done()` in
  one call — the first two rules can't be broken by accident.
- Go 1.22+: loop variables are per iteration, so capturing `i` and `url` in
  the closure is safe. Before 1.22 every goroutine could see the last value.
- A WaitGroup must not be copied after first use (pass `*sync.WaitGroup`);
  `go vet` (copylocks) catches it.

## Day 16: channels and select

### Project: `gateway.StreamWords`
`StreamWords(ctx, p, req) (<-chan string, error)` calls `Complete` and hands
the text out word by word: a fake stream, so the CLI (`-stream`) and future
callers can be written against a channel now, and real SSE streaming slots
in later this week.

Design points:
- **Return `<-chan string`, not `chan string`.** The receive-only type means
  the caller can't send into it or close it; only the producer closes.
- **The producer closes** (`defer close(out)`), so `for chunk := range ch`
  ends by itself.
- **Every send is inside `select` with `<-ctx.Done()`.** Otherwise a reader
  that stops reading leaves the goroutine blocked on `out <- chunk` forever:
  a goroutine leak. `TestStreamWords_CancelStopsSender` checks the channel
  closes after cancel.
- **`select` is random when several cases are ready**, so after cancel the
  send could still win again and again. Checking `ctx.Err()` at the top of
  each iteration caps it at one word in flight.
- Errors that happen before streaming starts are returned directly; the
  channel only carries data. (Mid-stream errors will need a different shape —
  e.g. a `Chunk{Text, Err}` struct — when streaming is real.)

### Channel edge cases (`examples/channels`, each row is a test)

| operation | nil channel | open channel | closed channel |
|---|---|---|---|
| send `ch <- v` | blocks forever | blocks until receiver / buffer space | **panic** |
| receive `<-ch` | blocks forever | blocks until a value | buffered values first, then zero value + `ok=false` immediately |
| `close(ch)` | **panic** | OK, wakes *all* receivers | **panic** |
| `len` / `cap` | 0 / 0 | queued / buffer size | remaining / buffer size |

Takeaways:
- Close is a **broadcast**: one `close` releases every receiver. Send
  wakes exactly one.
- A nil channel in a `select` case disables that case — handy for turning
  inputs off once they're drained.
- Only the sender should close, and only once. With several senders, close
  after a `WaitGroup` says they're all done.
- Ruby comparison: closest is `Queue` + `Queue#close` (Ruby 2.3+), but `pop`
  on a closed empty Ruby `Queue` returns `nil`, not a separate `ok` flag, and
  there is no `select` over several queues.

## Day 17: sync, data races, memory model

### Project: `usage.Counter`
Per-client totals of requests, input and output tokens
(`internal/usage`). `gateway.Response` now carries `Usage` (Anthropic: from
`usage.input_tokens/output_tokens`; echo: word count), so there is
something to count. Wiring it into requests waits for the HTTP server and
per-client API keys in week 4.

- `sync.Mutex` + `map[string]Stats`, every method locks for its whole body
  (`Lock(); defer Unlock()`).
- **Zero value is usable**: the map is created lazily inside `Record`, so
  `var c usage.Counter` works without a constructor — same as
  `sync.Mutex`, `bytes.Buffer`.
- **Map values are not addressable**: `c.clients[k].Requests++` does not
  compile. Read the struct, change it, write it back — all under the lock.
- **`Snapshot` returns `maps.Clone`**, never the internal map: once the map
  leaves the lock, nothing protects it.
- A struct with a `Mutex` must not be copied after use (the copy gets its
  own, unrelated lock). `go vet` copylocks catches it; pass `*Counter`.
- `BenchmarkCounter_RecordParallel`: ~135 ns/op on 10 cores. Fine for now;
  if the lock ever becomes hot, shard by client or use `sync/atomic`
  counters per client.

### Race detector experiment
Removed the `Lock/Unlock` from `Record` and ran
`go test -race -run Concurrent ./internal/usage`:

- 7 × `WARNING: DATA RACE`, each with the two conflicting stacks (who wrote,
  who read, which goroutines);
- then the runtime itself: `fatal error: concurrent map read and map write`.

### Why racy code often "works"
- The race detector reports races that **actually happened during this
  run** (it instruments memory accesses and tracks happens-before between
  goroutines). It does not prove the code is race-free; untested paths
  stay unchecked. No false positives, but false negatives are possible.
- Without `-race`, a racy `count++` (load, add, store) mostly gives the
  right answer when goroutines rarely overlap: low load, one core, short
  critical section. It fails under real concurrency — in production.
- A data race is **undefined behaviour** in the Go memory model, not just
  "a lost increment": the compiler and CPU may reorder or cache accesses.
  Maps are worse — the runtime detects concurrent writes and crashes on
  purpose.
- Happens-before is what makes a write visible to another goroutine:
  `Unlock` → next `Lock`, a channel send → its receive, `close` → a receive
  that sees it, `wg.Done` → `wg.Wait` returning. No such edge = no
  guarantee.

### Mutex vs atomic vs channel
- One integer counter: `atomic.Int64` — no lock, can't forget to unlock.
- Several fields updated together, or a map: `Mutex` — atomics can't make
  "requests and tokens change together" atomic.
- Handing data from one goroutine to another: channel. "Share memory by
  communicating" is about ownership transfer, not about counters.
- Ruby comparison: MRI's GVL hides many races in pure Ruby code (but not
  all — `@count += 1` across threads is still racy). Go has no such net:
  `-race` in CI is the net, which is why tests run with `-race`.

## Day 18: context and errgroup

### Project: `-timeout`
`gateway -timeout 30s "..."` bounds the whole exchange, streaming included.
`run` wraps its ctx with `context.WithTimeout` (Ctrl+C still cancels
earlier: the timeout ctx is a child of the signal ctx), and `describeError`
reports `context.DeadlineExceeded` as "timed out". The `http.Client`
timeout (10 min) stays as a safety net for callers that pass no deadline.

### context rules that came out of it
- **ctx is the first parameter, never a struct field.** Its lifetime is one
  call (one request), a struct usually lives longer.
- **Cancellation flows down, never up.** `WithTimeout`/`WithCancel` return a
  child; cancelling the child doesn't touch the parent, cancelling the
  parent cancels every child. That's why the CLI timeout and Ctrl+C compose.
- **Always call `cancel`** (`defer cancel()`), even when the timeout fires
  by itself: until then the timer and the child's registration in the parent
  stay alive. `go vet` (lostcancel) flags a dropped cancel.
- **`ctx.Err()` says *why*:** `context.Canceled` (someone called cancel /
  Ctrl+C) vs `context.DeadlineExceeded` (timeout). `net/http` wraps it, so
  `errors.Is(err, context.DeadlineExceeded)` works on a failed `Do`.
- Go 1.21+: `context.WithTimeoutCause` / `context.Cause(ctx)` carry a custom
  reason, but errors returned by libraries still wrap the plain `ctx.Err()`.
- `context.WithoutCancel` (1.21) for work that must outlive the request
  (e.g. writing the request log after the client hung up) — week 4.
- Ruby comparison: there is no built-in equivalent. `Timeout.timeout` raises
  into an arbitrary point of another thread (and is famously unsafe);
  `context` is cooperative: code checks `ctx.Done()` at points where
  stopping is safe.

### Experiment: `examples/crawler`
A crawler with bounded parallelism on `errgroup.WithContext` + `SetLimit`.

- **Level by level.** For each depth one coordinator loop calls `g.Go` per
  new URL; `SetLimit(n)` makes `g.Go` block while n fetches run, which is the
  back-pressure. The "seen" set is touched only by the coordinator, so no
  lock. Results go to `pages[i]` (the `fetchall` trick).
- **The deadlock trap:** with `SetLimit(n)`, calling `g.Go` *from inside* a
  running fetch (the natural recursive crawler) blocks that goroutine while it
  holds a slot. When all n slots do it, nobody finishes and nobody gets a
  slot: deadlock. Fixes: a single coordinator (done here), or `g.TryGo` and
  queue what didn't fit.
- **Which errors cancel the group.** Returning an error from a `g.Go`
  function cancels `gctx` for everyone, which is right for "all or nothing"
  jobs and wrong for a crawler, where one 404 must not stop the rest. Here a
  page error is data (`Page.Err`), only cancellation is returned.
- **Stop scheduling on cancel:** the loop checks `gctx.Err()` before each
  `g.Go`, otherwise it would keep starting fetches that fail instantly.
- `TestCrawl_LimitCapsParallelism` checks the peak number of fetches in
  flight equals the limit exactly (an `atomic.Int32` + CAS loop for the peak).

### Reading: `golang.org/x/sync/errgroup`
~150 lines. A `WaitGroup`, a `sync.Once` that keeps the *first* error, a
`cancel` from `WithContext`, and for `SetLimit` a buffered channel used as a
semaphore (`sem <- token{}` to acquire, `<-sem` to release). `TryGo` is the
same send in a `select` with `default`.

## Day 19: real streaming (SSE) over channels

### Project: `gateway.Stream` + `anthropic.Client.Stream`
`-stream` now prints tokens as the model generates them.

- **`Chunk{Text, Err}`** replaces `chan string`. Day 16 already noted that
  errors *during* a stream need a place to go: a dropped connection or an
  `overloaded_error` event arrives after the 200 status. A chunk with `Err`
  is the last one. Errors *before* the first byte (401, 429, bad request) are
  still returned directly from `Stream`, so the caller handles them exactly
  like `Complete` errors.
- **`gateway.Streamer` is optional.** `gateway.Stream(ctx, p, req)` type-asserts
  `p.(Streamer)` and falls back to `Complete` + word splitting (echo, and any
  future provider without streaming). Small interfaces + an optional upgrade
  check, the same shape as `io.WriterTo` / `io.ReaderFrom` in `io.Copy`.
- **`gateway.Send(ctx, out, c) bool`**: the one place that sends a chunk.
  `ctx` is checked first, then `select { out <- c; <-ctx.Done() }`. Every
  producer uses it, so none can block forever on a reader that left.
- **SSE parser** (`readEvents`): `bufio.Scanner` with a 1 MB line cap,
  `data:` lines joined with `\n`, a blank line ends an event, `event:` and
  comment lines ignored (the JSON `type` repeats the event name). `ScanLines`
  drops the `\r` of CRLF by itself.
- **Only `text_delta` is printed.** `ping`, `message_start`,
  `content_block_*`, `message_delta`, unknown future events and unparsable
  payloads are skipped rather than failing the stream.
- **Mid-stream `error` events keep their meaning:** the status is inferred
  from `error.type` (`rate_limit_error` → 429, `overloaded_error` → 529), so
  `errors.Is(err, gateway.ErrRateLimited)` works for streams too.
- **No `message_stop` before EOF = error** (`errUnexpectedEnd`). Otherwise a
  cut connection would look like a short, complete answer.
- Cancel: the request carries `ctx`, so cancelling it makes the pending body
  read fail; the producer sees `ctx.Err() != nil`, sends nothing more and
  closes the channel. The CLI checks `ctx.Err()` after the loop.

### Goroutine leaks: `goleak`
- `internal/gateway` runs `goleak.VerifyTestMain(m)`: the package fails if
  any test leaves a goroutine behind.
- `TestStream_CancelStopsProducer` calls `goleak.VerifyNone(t)` in a cleanup
  registered *first* (cleanups run LIFO), so it runs after the test server
  and the client's idle keep-alive connections are closed. Without
  `CloseIdleConnections` goleak reports `net/http.(*persistConn).readLoop`:
  not a leak, just the connection pool.
- What leaks look like in practice: a goroutine blocked on a send nobody
  receives, on a receive from a channel nobody closes, or on a read from a
  body nobody closes. All three are covered here by ctx + `Send` + closing
  the body in the producer.

## Day 20: hedged requests

### Project: `internal/hedge`
`hedge.Provider{Providers, Delay}` is itself a `gateway.Provider`: the same
request goes to several providers, staggered, and the first success wins.
CLI: `-provider anthropic,echo -hedge-delay 2s` (echo stands in for a second
real provider until there is one).

Algorithm, all in one `select` loop in the calling goroutine:
1. Start provider 0. Arm a timer for `Delay`.
2. Timer fires → start the next provider, re-arm.
3. An attempt fails → start the next provider **right away** (waiting for
   the timer after a known failure only adds latency), re-arm.
4. An attempt succeeds → return it; `defer cancel()` cancels the losers.
5. All failed → `errors.Join` of every error, so `errors.Is(err,
   gateway.ErrRateLimited)` still works on the combined error.
6. Parent ctx done → return `ctx.Err()`.

Design points:
- **Results channel buffered to `len(Providers)`.** Losers finish after
  `Complete` has returned and nobody reads `results` any more; with an
  unbuffered channel each of them would block on the send forever. This is
  the classic "first response wins" leak. `goleak.VerifyTestMain` guards it.
- **A nil channel disables a `select` case** (day 16 table, now in real
  code): once every provider is started, `tick = nil` and the timer case
  can never fire.
- **`timer.Reset` without draining** is safe since Go 1.23 (timers no longer
  deliver a stale tick after `Stop`/`Reset`). Before 1.23 the idiom was
  `if !t.Stop() { <-t.C }`.
- **`Delay = 0` races everyone at once**: lowest latency, N× cost. The
  default 2s means backups start only for the slow tail.
- **Only the calling goroutine touches `started`, `errs` and the timer**;
  attempt goroutines communicate solely through the channel. No mutex.
- Not hedged yet: streaming. `gateway.Stream` on a hedge falls back to
  `Complete` + word splitting. Hedging a stream means picking the winner on
  the first chunk, then forwarding the rest — later, if it's needed.

### Why hedging works (Dean & Barroso, "The Tail at Scale")
Latency of a remote call has a long tail: most requests are fast, a few are
very slow (GC pause, cold cache, overloaded node). Sending a backup after
the p95 latency costs ~5% extra requests and cuts the tail dramatically,
because two independent slow responses in a row are rare.

## Day 21: rate limiting, worker pool, week 3 wrap-up

### Project: `internal/ratelimit`
A token bucket written from scratch, then per-client limiting on top.

- **`Bucket`**: capacity `burst`, refilled at `rate` tokens/s. **No refill
  goroutine:** each call adds `rate × elapsed` since the last call
  (capped at burst). Nothing to start, stop or leak.
- **`Allow()`** never blocks: the caller turns `false` into a 429.
- **`Wait(ctx)`** reserves the token up front (`tokens` may go negative),
  then sleeps `-tokens / rate`. Waiters are served in arrival order instead
  of all waking up to race for each refilled token. On cancel the
  reservation is given back. If ctx's deadline comes before the token
  would, `Wait` refuses at once (`ErrWouldExceedDeadline`) instead of
  sleeping just to fail.
- **`Limiter`**: `map[client]*Bucket` behind a mutex held only for the
  lookup; each bucket has its own lock, so one throttled client doesn't
  slow down the others. Buckets are never evicted: fine for API keys,
  not for IPs.
- **`Provider`** wraps any `gateway.Provider`: reads the client from ctx and
  rejects with an error matching `gateway.ErrRateLimited` (so the CLI and,
  later, the HTTP layer map it to "429, retry later"). It rejects rather
  than waits: a server should answer fast, not hold connections.
- **Client ID through `context.WithValue`** with an unexported key type
  (`type clientKey struct{}`): no other package can collide with the key.
  Request-scoped values only (client ID, request ID, trace), never optional
  parameters. Wired into real requests in week 4, with API keys.
- Tests use an injected clock (`now func() time.Time`) for exact refill
  arithmetic; `-race` + 200 concurrent `Allow` on a frozen clock must give
  exactly `burst` successes.

### Reading: `golang.org/x/time/rate` vs mine
Same core (lazy refill, reservations, deadline check). What it adds:
`Reserve()` returning a `Reservation` you can `Cancel()`, `AllowN/WaitN`,
changing the limit at runtime (`SetLimit`, `SetBurst`), `Inf` limit, and
careful handling of reservations returned out of order. For production
code, use it; writing one was for understanding.

### Exercise: `examples/workerpool`
Fixed workers, a bounded queue, graceful shutdown with the
`http.Server.Shutdown` contract:
- `Submit` blocks while the queue is full; respects its ctx.
- `Shutdown(ctx)`: stop accepting, let queued and running jobs finish; if
  ctx expires, cancel the jobs' context and **still wait** for workers to
  return, so no goroutine outlives `Shutdown` (goleak checks it).
- **The send-on-closed-channel trap:** "if !closed { jobs <- job }" races
  with `close(jobs)` and can panic. Fix: `Submit` holds an `RWMutex` read
  lock around check + send, `Shutdown` takes the write lock to set
  `closed` and close the channel. Read lock = many submitters at once.
  `TestPool_ConcurrentSubmitAndShutdown` hammers exactly this.
- The pool keeps a `context.Context` in a struct: normally a smell, here it
  is the pool's own lifetime, and `cancel` is how a forced shutdown reaches
  running jobs.

### Deadlock experiment
Global deadlock (main waits on a channel, the only other goroutine waits on
a mutex main holds):

    fatal error: all goroutines are asleep - deadlock!
    goroutine 1 [chan receive]: main.main() ... main.go:16
    goroutine 5 [sync.Mutex.Lock]: ...

Partial deadlock (one goroutine blocked on a send nobody receives, main
keeps going): **no error at all**, the program prints
`goroutines: 2` and exits 0. The runtime only detects the case where
*every* goroutine is blocked; in a server something is always running (the
listener, timers), so real deadlocks look like leaks: rising goroutine
count, stuck requests. Tools: goleak in tests, `pprof` goroutine profiles
(week 6), `SIGQUIT` / `GOTRACEBACK=all` for a dump of every stack.

## Week 3 (days 15-21): what landed

- `-timeout` and Ctrl+C both cancel through one `context` chain.
- Real SSE streaming from Anthropic over `<-chan gateway.Chunk`, with
  mid-stream errors; providers without streaming fall back automatically.
- Hedged requests (`internal/hedge`): staggered backups, first success
  wins, losers canceled, buffered results so nothing leaks.
- Per-client token-bucket rate limiting (`internal/ratelimit`), ready for
  week 4's API keys. Usage counter (`internal/usage`) from day 17.
- Experiments: `fetchall` (WaitGroup), `channels` (edge-case table),
  `crawler` (errgroup + SetLimit), `workerpool` (graceful shutdown).
- Every test runs with `-race`; goleak guards `gateway`, `hedge`,
  `ratelimit`, `workerpool` and the Anthropic stream cancel path.

Checkpoint (from the 8-week plan), to tick off honestly by hand:
- [ ] Write a worker pool with graceful shutdown in 15 minutes without
  hints (reference solution: `examples/workerpool`).
- [ ] Explain writing to a closed channel and reading from a nil channel
  (table in day 16).
- [ ] Find a goroutine leak in someone else's code (day 19 and 20 list the
  three usual shapes).

## Day 22: HTTP server on the standard library

### Project: `cmd/server` + `internal/httpapi`
`POST /v1/messages` in front of any `gateway.Provider`, plain JSON or SSE.

    curl -s localhost:8080/v1/messages -H 'Content-Type: application/json' \
      -d '{"max_tokens": 64, "messages": [{"role": "user", "content": "hi"}], "stream": true}'

- **Router: stdlib.** Since Go 1.22 `ServeMux` matches methods and
  wildcards (`"POST /v1/messages"`, `"GET /items/{id}"`). Its own 404/405
  are plain text, so catch-all routes (`"/v1/messages"` without a method,
  `"/"`) answer in the JSON error shape. A pattern with a method is more
  specific than the same path without one, so POST still reaches the
  handler. No chi needed; its middleware has the same
  `func(http.Handler) http.Handler` shape, so switching later is cheap.
  (Reading chi's source is still on the week's list.)
- **Middleware is a function**, `chain(h, a, b) == a(b(h))`: request ID
  (client's `X-Request-ID` if it matches `[A-Za-z0-9._-]{1,64}`, it ends up
  in logs), one slog line per request, panic recovery into a JSON 500
  (re-panics `http.ErrAbortHandler`, the documented abort signal).
- **Wrapping `ResponseWriter` breaks optional interfaces.** The logging
  wrapper hides `http.Flusher`, and a `w.(http.Flusher)` assertion fails
  silently: the stream is buffered until the end. Fix: the wrapper has
  `Unwrap()`, and the handler flushes through `http.NewResponseController(w)`,
  which follows `Unwrap` chains. Test checks `rec.Flushed`.
- **Strict JSON in:** `MaxBytesReader` (1 MiB, 413), `DisallowUnknownFields`
  (`max_token` typo is a 400, not a silently ignored field), a second
  `Decode` must hit `io.EOF` (no trailing garbage), and decoder errors are
  rewritten for clients (`field "max_tokens" must be a number, got string`).
  "Unknown field" has no typed error in `encoding/json`: string prefix
  match, with a comment.
- **`Content-Type: application/json` is required**, not only checked when
  present (`mime.ParseMediaType`, exact match, else 415). A browser sends a
  cross-site POST without a CORS preflight only for form types,
  `text/plain` or no type (a `Blob` body); requiring JSON closes that CSRF
  path. Found by an automated security review of the day's commit.
- **Listens on `127.0.0.1:8080` by default:** with no API keys yet, an open
  port means anyone spends the gateway's provider key.
- **One error shape out:** `{"error": {"type", "message", "fields"}}`.
  Validation reports every field at once (`messages[1].role: ...`).
- **Provider errors -> status:** 429 stays 429 (ours or upstream), upstream
  400 is the client's (passed on), upstream 401 means *the gateway's* key
  is wrong, so 502, timeout 504, rest 502. Upstream messages go to the
  log, not to the client.
- **SSE:** errors before the first byte are a normal JSON response with a
  real status; after the 200 they become an `event: error` and the stream
  ends. `event: done` marks a complete stream, so a client can tell "done"
  from "connection dropped".
- **goleak found a real bug:** after an error chunk the handler returned
  without draining the channel, and the producer stayed blocked in `Send`.
  In production `net/http` cancels `r.Context()` after the handler returns,
  so it would have cleaned up "eventually". Now the handler derives its own
  ctx and `defer cancel()`s it: the producer stops the moment we stop
  reading, not whenever the server gets to it.
- `internal/provider/registry`: the `-provider` name switch moved out of
  the CLI so both binaries share it.

### `http.Server` timeouts
| Field | Value | Why |
|---|---|---|
| `ReadHeaderTimeout` | 5s | slowloris: headers trickled byte by byte hold a goroutine forever |
| `ReadTimeout` | 30s | whole body; prompts are small |
| `IdleTimeout` | 2m | idle keep-alive connections |
| `WriteTimeout` | none | it is a deadline for the *whole* response; an SSE stream lasts minutes. Replaced by a per-request `context.WithTimeout` (`-request-timeout`, 2m). `http.TimeoutHandler` is no good either: it buffers the response |

### Graceful shutdown
`signal.NotifyContext(SIGINT, SIGTERM)` -> `srv.Shutdown(ctx with 30s)`:
closes the listener, waits for in-flight requests. **It does not cancel
them**, so a long stream would hold it for the full timeout; then
`srv.Close()` drops the connections, which cancels their contexts and the
provider calls with them. `Serve` returns `http.ErrServerClosed` right away
when `Shutdown` starts; `run` waits for `Shutdown` itself, not for that.
Tested end to end: `run` on `127.0.0.1:0`, a real POST, cancel, `run`
returns nil and the port is closed.

## Day 23: Postgres with pgx, sqlc and goose

### Project: `internal/store`
Schema for week 4's milestone: `clients`, `api_keys` (SHA-256 hash only,
plus a display prefix), `requests` (one row per call: status, tokens, cost,
duration). Nothing uses it from HTTP yet; that's day 24.

- **pgx, not database/sql.** `pgxpool` is the pool; pgx speaks the
  Postgres protocol directly (binary format, real types, `pgconn.PgError`
  with the SQLSTATE). `database/sql` appears only where a library wants it:
  goose gets `stdlib.OpenDBFromPool(pool)`.
- **sqlc instead of an ORM.** SQL in `queries.sql`, schema read from the
  goose migrations, typed Go generated into `store/db`
  (`go generate ./internal/store`). Compared to ActiveRecord: no query
  building at runtime, no N+1 behind your back; a wrong column name fails
  at generation time, not in production. The price: every query is
  written by hand, and dynamic filters are awkward. CI runs `sqlc diff` so
  generated code can't drift from the SQL.
- **sqlc knobs that mattered:** `rename` (`api_key_id` -> `APIKeyID`, Go
  initialisms), `overrides` NOT NULL `timestamptz` -> `time.Time`.
  Nullable columns stay `pgtype.Text`/`pgtype.Int8`/`pgtype.Timestamptz`.
- **The wrapper hides pgx from callers:** `store.Client`, `store.RequestLog`
  etc. `pgx.ErrNoRows` -> `store.ErrNotFound`, SQLSTATE `23505` (unique
  violation) -> `store.ErrExists`. Day 24's auth code checks
  `errors.Is(err, store.ErrNotFound)` and never imports pgx.
- **Migrations: goose,** embedded with `//go:embed migrations/*.sql`, so
  the binary carries its schema. `Migrate` is idempotent (goose's version
  table).
- **Transactions:** `pgx.BeginFunc(ctx, pool, fn)` commits when fn returns
  nil and rolls back otherwise, panics included. sqlc's `q.WithTx(tx)`
  runs the generated queries inside it. Test: the second
  `CreateClientWithKey` fails on the key (duplicate hash) after the client
  insert succeeded, and the client must not exist afterwards.
- **`context` everywhere:** every query takes the request's ctx, so a
  client that hangs up cancels its SQL too. `pool.Ping` at `Open` because
  `pgxpool.New` connects lazily and a bad URL would surface on the first
  request instead of at startup.

### NULL, Go vs Ruby
In Rails `nil` is just there. In Go a `string` can't be NULL, so a nullable
column needs a type that can say "absent":

| Column | Go type | Read | Write |
|---|---|---|---|
| `error_type text NULL` | `pgtype.Text{String, Valid}` | `.String` is `""` when NULL | `Valid: s != ""` |
| `api_key_id bigint NULL` | `pgtype.Int8{Int64, Valid}` | 0 when NULL | `Valid: id != 0` |
| `revoked_at timestamptz NULL` | `pgtype.Timestamptz` | | set by `now()` in SQL |

Mapping "" or 0 to NULL works here because neither is a valid value. Where
zero *is* valid, use a pointer (`*int`) instead, same rule as `omitempty`
on day 2. And `SUM()` over zero rows is NULL, not 0: `COALESCE(sum(x), 0)`
in `ClientUsage` (tested with an empty time window).

### Money
`cost_micro_usd bigint`: integer millionths of a dollar. Floats can't
represent 0.1 exactly and errors pile up in sums; integers don't. $15 per
million tokens is exactly 15 micro-USD per token.

### Integration tests: `internal/store/storetest`
`storetest.New(t)` returns a `*store.Store` on a fresh schema with the
migrations applied, dropped at cleanup (`search_path` set in the pool's
`RuntimeParams`), so tests run with `t.Parallel()`. Postgres comes from
`TEST_DATABASE_URL` if set, else a `postgres:17-alpine` container
(testcontainers-go, started once per test binary, removed by its Ryuk
reaper). No Docker and no URL: skip locally, **fail in CI** (`CI` is set),
because a skipped suite looks green.

    TEST_DATABASE_URL='postgres://localhost:5432/llm_gateway_test?sslmode=disable' go test ./internal/store

## Day 24: API keys, request log with cost, rate limiting wired in

### What a request goes through now
    withTimeout -> requestID -> log -> recover -> mux
      POST /v1/messages -> authenticate -> handleMessages
        -> ratelimit.Provider (per client) -> hedge / provider
      deferred: record -> requests row

### API keys (`internal/auth`, `gatewayctl`)
- Key = `lgw_` + 32 random bytes base64url. The prefix makes a leaked key
  recognizable (secret scanners), and `FromRequest` rejects anything else
  without a database round trip.
- **SHA-256, not bcrypt.** Slow hashes protect low-entropy passwords from
  guessing; 256 random bits can't be guessed anyway. A fast, deterministic
  hash also allows `WHERE hash = $1` on a unique index: one probe per
  request. bcrypt would need the key ID in the token and a ~50 ms compare
  per request.
- **No constant-time compare:** lookup is by hash; timing depends on the
  hash, which an attacker can't steer toward a stored one.
- Display prefix (`lgw_` + 8 chars) stored for listings; the full key is
  printed once by `gatewayctl create-client/create-key`.
- `Authorization: Bearer` or `x-api-key` (what Anthropic's own clients send).
- **No anonymous mode:** `httpapi.Server.Handler()` panics without `Keys`.
  An unauthenticated gateway spends its owner's provider credit for anyone
  who can reach it (the security review of day 22 flagged exactly this,
  including DNS rebinding against a loopback-only server).
- A database error during the lookup is a 500, not a 401: an outage is not
  the client's bad key.

### Rate limiting, finally connected
`authenticate` puts the client ID into the context with
`ratelimit.WithClient`, the `ratelimit.Provider` from day 21 sits in front of
the provider chain (`-rate 1 -burst 10` per client, `-rate 0` off). It wraps
the hedge, not each provider: one client request is one token, however
many providers it fans out to. Requests rejected before the provider (bad
JSON, unknown model) cost no token.

### Request log and cost (`internal/pricing`, `httpapi/record.go`)
- One row per authenticated request, failures included, with the status
  the client got and an error type. Written in a `defer` from a recorder
  wrapped around the handler's `ResponseWriter`, so every exit path is
  covered.
- **Cost** = `pricing.Table` (micro-USD per million tokens, Anthropic's
  first-party rates from the Claude API reference, cached 2026-11-03),
  rounded *up* to a whole micro-dollar. Claude Haiku 5.5's long-prompt rate
  (over 100K input tokens, whole request at the higher rate) is modeled.
  The price table doubles as the **model allowlist**: no price, no service
  (400 with the supported list), so a client can't pick a model the
  gateway can't bill.
- Hedged requests are billed for the model that **answered** (`resp.Model`),
  not the one requested. If the answered ID has no price (a dated snapshot,
  say), the requested model's price applies, since that one passed the
  allowlist; if neither has one, an error is logged. A served request is
  never recorded as free without a trace.
- **Streaming usage:** `gateway.Chunk` got an `End *Response` on its last
  chunk. Anthropic's stream carries `input_tokens` in `message_start` and
  the running `output_tokens` total in `message_delta`; the fallback copies
  them from `Complete`. The SSE `done` event now includes model, stop
  reason and usage.
- A client that hangs up mid-stream: the row is still written (status 200,
  type `client_closed`), because tokens were generated and paid for. Usage
  only arrives with the End chunk, which never comes once we stop reading,
  and we *must* stop (draining would keep the provider generating for
  nobody). So the row gets an **estimate**: ~4 bytes per token of the
  prompt for input, of the text actually sent for output. First version
  recorded zero here, which meant "hang up before `done` and it's free";
  the automated security review caught it.
- **`context.WithoutCancel`** (Go 1.21): the insert runs after the client
  may be gone, so `r.Context()` can be canceled; `WithoutCancel` keeps its
  values (request ID) and drops the cancellation, and a 5 s timeout puts a
  bound back. Test fake fails on a canceled ctx to prove it.
- **Flush before the insert:** net/http buffers a small body until the
  handler returns, so a deferred insert would delay the client too.
  `ResponseController.Flush()` sends the response first.
- A failed insert is logged and swallowed: losing a log row beats failing
  a request that was served (and billed upstream).

### Layers, without the fanaticism
handler (`httpapi`: HTTP, auth, status mapping) -> provider chain
(`ratelimit`, `hedge`, providers) -> repository (`store`). No separate
"service" package yet: the only business logic is pricing, and it is a
pure function in its own package. `httpapi` declares the two interfaces it
needs (`KeyStore`, `RequestLogger`), one method each; `*store.Store`
satisfies both, tests use a map and a slice.

### Operating it
    gatewayctl migrate
    gatewayctl create-client acme            # prints lgw_... once
    server -provider anthropic                # DATABASE_URL, ANTHROPIC_API_KEY from env
    gatewayctl usage -since 168h acme

`/healthz` pings the database (503 when it's down), still without a key.

### Integration tests
`storetest.NewURL(t)` returns a URL with `search_path` set to a fresh,
migrated schema (pgx passes unknown URL parameters as session settings), so
`cmd/server` and `cmd/gatewayctl` are tested end to end: real server on
`127.0.0.1:0`, real Postgres, a key created through the store, a request
with it, a 401 without it, the row in `requests` afterwards.

## Day 25: monthly budgets per client

The plan's "token budgets", done as money: a monthly cap in micro-USD.
Tokens of different models cost different amounts, so a cap in tokens is
either too loose for Fable or too tight for Haiku; dollars are what a
budget owner actually cares about.

### Schema: migration 00002
- `clients.monthly_budget_micro_usd bigint NULL CHECK (>= 0)`. NULL = no
  cap, 0 = suspended. Adding a nullable column without a default is a
  metadata-only change in Postgres: no table rewrite, no long lock.
- The check sums this month's `cost_micro_usd` on every request of a client
  with a budget. The `(client_id, created_at DESC)` index was recreated
  with `INCLUDE (cost_micro_usd)`: the sum becomes an index-only scan that
  never reads the table. Same key, so the listing query still uses it.
  On a busy production table this would be `CREATE INDEX CONCURRENTLY`
  under a new name, then drop the old one; goose would need
  `-- +goose NO TRANSACTION` for that, since CONCURRENTLY can't run inside
  a transaction.
- Still a sum per request, growing with the month. When that hurts: a
  per-client monthly counter updated with the insert, or a rollup by a
  background worker (week 7). Measure first (week 6).

### NULL in Go: `sql.Null[int64]`
`database/sql` has a generic `Null[T]` since Go 1.22. The store converts
`pgtype.Int8` to it, so callers don't import pgx, and unlike `*int64` it is
a comparable value: `KeyOwner` still works with `==` in tests. The budget is
loaded by the same query as the API key, so clients without one pay no
extra query.

### Enforcement (`httpapi/budget.go`)
- After the allowlist, before the provider: `ClientSpend(client, start of
  month UTC) >= budget` -> **402 `budget_exceeded`**, with the budget, the
  spend and the reset time in the message. Not 429: retrying in a few
  seconds won't help.
- **Soft cap**, on purpose. Cost is known only after the response, so
  requests already in flight finish and may overshoot by what a client's
  concurrent requests cost (the rate limit bounds that). A hard cap would
  reserve the worst case (`max_tokens` at the output price) up front and
  settle afterwards: a ledger with holds, too much for a monthly budget.
- **Fails closed:** a store error is a 500, and a server wired without a
  `SpendReader` refuses clients that have a budget instead of serving them
  unchecked. A forgotten dependency must not lift a spending cap.
- Calendar month in **UTC**: one definition for the server, the SQL and
  `gatewayctl`, whatever the server's time zone. Test: 23:30 on November 30
  in New York is already December.

### Money as text: `pricing.ParseUSD`
`gatewayctl set-budget acme 25.50` parses decimal text into micro-USD
(`strings.Cut` at the dot, pad the fraction to 6 digits), never through
`float64`: `0.1` has no exact binary form. A fuzz test checks the round trip
`ParseUSD(FormatUSD(x)) == x` and that nothing parses negative.
`FormatUSD` moved to `pricing` from `gatewayctl`, now that the server's 402
message prints money too.

## Day 26: a service layer, finally (`internal/billing`)

Day 24 said "no service package yet: the only business logic is pricing".
Day 25 changed that: the handler now checked an allowlist, read a spend,
compared it with a budget, picked a price with a fallback and wrote a log
row without cancellation. None of that is HTTP. So:

    httpapi  HTTP: decode, auth, status codes, SSE, statusRecorder
    billing  rules: allowlist, monthly budget, cost, request log
    store    SQL (sqlc)

- **`billing.Service`** with two calls around the provider:
  `Admit(ctx, caller, model) error` before, `Record(ctx, Request)` after.
  `Cost`, `EstimateTokens`, `MonthStart` moved with them.
- **Errors as types, not statuses.** `*UnknownModelError` (with the sorted
  supported list) and `*BudgetExceededError` (budget, spend, reset time);
  anything else means "couldn't check". The handler's `writeAdmitError`
  maps them with `errors.As` to 400 / 402 / 500. Billing never imports
  `net/http`, so a gRPC API (week 7) maps the same errors to its own codes.
- **Interfaces at the consumer, again.** `billing.Store` is two methods
  (`ClientSpend`, `LogRequest`); `httpapi` lost its `RequestLogger` and
  `SpendReader`. `*store.Store` satisfies everything, checked at compile
  time with `var _ Store = (*store.Store)(nil)` in the tests.
- **Zero value is useful:** `&billing.Service{}` allows every model for
  free and logs nothing, which is what most handler tests want. But a client
  with a budget and no `Store` is still refused: fail closed.
- `Server.Billing` is required like `Keys` (`Handler()` panics without it).
- **Tests moved to where the logic is.** Budget arithmetic, the UTC month,
  price fallback, `WithoutCancel`, swallowed insert errors: unit tests in
  `billing` with a fake store, no HTTP. `httpapi` keeps only the mapping
  tests (402 body, 500 on a failed check, rows for each status) and the
  stream tests, where usage really comes from the handler.

**What I did not do:** a `service` package wrapping the provider call too
(`Messages.Complete` doing admit + call + record). The streaming handler
needs the chunks, the bytes sent and the client hang-up, all HTTP-level
facts, so such a wrapper would leak HTTP back in or need callbacks. Two
plain calls around the provider are simpler. "Without fanaticism," as the
plan says.

## Day 27: clients read their own log (`GET /v1/usage`, `GET /v1/requests`)

### Keyset pagination instead of `?page=N`
- `OFFSET 10000 LIMIT 20` reads and throws away 10 000 rows, and a row
  logged while someone pages shifts everything by one: duplicates or gaps.
  Keyset ("rows older than the last one I saw") costs the same on every
  page and is stable under inserts. The price: no "jump to page 57", which
  a request log doesn't need.
- The key must be unique, so it is `(created_at, id)`: timestamps can tie
  (`now()` is the transaction start). SQL:
  `created_at <= $t AND (created_at < $t OR id < $id)`. The first half is
  what the `(client_id, created_at DESC)` index range-scans; the row
  comparison `(created_at, id) < ($t, $id)` reads nicer but would need an
  index on exactly `(client_id, created_at, id)` to be used as a bound.
- **sqlc and NULL parameters:** `sqlc.narg(before_created_at)::timestamptz
  IS NULL OR ...` gives a `pgtype.Timestamptz` parameter; NULL = first page.
  One query instead of two near-identical ones.
- The store test inserts seven rows directly (raw pgx, to control
  `created_at`) with three sharing one timestamp, pages through by two and
  checks every row comes exactly once, in order.

### The cursor
- **Opaque** to clients: base64url of `"<unix µs>.<id>"`. Opaque so the
  format can change (add a sort key, sign it) without breaking anyone.
  Microseconds are Postgres's timestamp precision, so the round trip is
  exact; nanoseconds would never compare equal after a trip through the DB.
- **Not signed:** a forged cursor only selects other rows of the caller's
  own log, since the query always has `client_id = caller`.
- **limit+1:** fetch one row more than asked; if it comes back there is a
  next page. No `COUNT(*)`, no empty last page.
- `data` is `[]`, never `null`, when empty: `make(..., 0, n)`, and a test.

### Usage and budget
`/v1/usage?since=` (RFC 3339, default start of month UTC) sums the log;
the `budget` block (limit, spent, remaining, reset) appears only for
clients with one. `billing.Service.Budget` was split out of `Admit` so
both use the same arithmetic; `Remaining()` never goes negative, because
the soft cap can be overshot.

### Wiring
`Server.History` (two methods, `*store.Store` implements them) is optional:
without it the routes aren't registered, and they 404 like any unknown
path. Both routes sit behind `authenticate`, and the client ID always
comes from the key, never from the query: there is no `?client=` to try.

### Known gap
These GETs are not rate limited: the limiter sits in the provider chain,
which reads never touch. Page size is capped at 100 and every query is an
index scan of one client's rows, so the cost of abuse is bounded, but an
HTTP-level per-client limiter belongs in week 5's hardening.

## Day 28: week 4 wrap-up

### ADRs (`docs/adr`)
Six short records, each context / decision / consequences, written now
while the reasons are fresh: stdlib router (0001), sqlc + goose instead of
an ORM (0002), SHA-256 for API keys (0003), money as int64 micro-USD
(0004), soft budgets (0005), keyset pagination (0006). The plan wants ADRs
in the final README; they are also interview material: "why not GORM?",
"why not bcrypt?" are questions with a written answer now.

### Two more safety nets
- **`FuzzMessages`:** arbitrary bodies through the whole handler chain
  (auth, strict decode, validation, echo provider). Invariant: a 200 or a
  4xx with an error type, never a 500 or a panic. Half a million inputs in
  20 s locally, nothing found; 15 s of it now runs in CI, plus `FuzzParseUSD`.
- **`TestMigrations_Reversible`:** every Down, check no table is left, every
  Up again, version equals the last migration. Production only migrates
  forward, but a broken Down is found here instead of during a rollback.
  `store.Migrations()` exposes the embedded files for it.

## Week 4 (days 22-28): what landed

- `cmd/server`: `POST /v1/messages` (JSON and SSE) on the standard library
  mux, JSON errors everywhere, request IDs, panic recovery, server
  timeouts without breaking streams, graceful shutdown.
- Postgres via pgx + sqlc + goose: clients, API keys (SHA-256), request log
  with tokens and cost; integration tests on testcontainers in CI.
- API keys required; per-client rate limit in front of the provider chain.
- Cost per request from a price table that doubles as the model allowlist;
  abandoned streams billed by estimate.
- Monthly per-client budgets (soft cap, 402), `gatewayctl set-budget`.
- A service layer (`internal/billing`) between handlers and store.
- `GET /v1/usage`, `GET /v1/requests` with keyset pagination.
- ADRs, handler fuzzing, reversible migrations.

What Rails gave for free and had to be built: routing to JSON errors,
strong parameters (strict decoding + `validate()`), `ActiveRecord` (sqlc +
a thin store), `rails db:migrate` (goose + `gatewayctl`), `has_secure_token`
(auth package). What wasn't missed: a framework between `net/http` and the
code. The whole request path fits on one screen (day 24's diagram).

Checkpoint of month 1 (from the plan), for me to tick off by hand:
- [x] Project: a working API with a database, tests and CI
- [ ] Resume: Go in the stack, transferable skills (high-load, APIs,
  integrations) in the project descriptions
- [ ] LinkedIn: first post, "A Rails architect learns Go: what surprised me
  in a month" (raw material: these notes)
- [ ] First applications to mid+/senior Go roles
- [ ] Reading from week 4 still open: chi's source (middleware chaining,
  `Mux` vs `http.ServeMux`), *Let's Go Further* chapters 1-14.

## Day 29 (week 5 starts): configuration, context logging, probes

### Configuration from the environment, validated at startup
- Every server flag got a variable (`GATEWAY_ADDR`, `GATEWAY_RATE`, ...,
  `DATABASE_URL`, `LOG_LEVEL`, `LOG_FORMAT`): containers are configured with
  the environment, people at a terminal with flags. The variable becomes the
  flag's default, so the flag wins and `-h` shows both.
- No envconfig library: a small `env` type with a generic
  `parse[T](e, name, def, parseFn)`, one line per setting. Go generics
  earn their keep here: `time.ParseDuration`, `strconv.Atoi`, a float and a
  `slog.Level` parser through the same function.
- **Every error at once.** A malformed variable doesn't stop parsing; it is
  collected, the semantic checks run too, and `errors.Join` reports all of
  them:

      invalid configuration:
      GATEWAY_RATE="fast": strconv.ParseFloat: parsing "fast": invalid syntax
      -database-url or DATABASE_URL is required (...)
      -log-format must be json or text, got "xml"

  Fixing a deployment one error per restart is how an outage gets longer.
- `ANTHROPIC_API_KEY` stays environment-only: flags show up in `ps` and in
  shell history.
- `fs.TextVar` takes any `encoding.TextUnmarshaler`, and `slog.Level` is one:
  `-log-level debug` (or `warn+2`) needs no custom flag type.

### `internal/logctx`: request IDs in every log line
- Problem: the request ID lived in the HTTP middleware; code below it
  (billing, provider errors) either got it passed explicitly or logged
  without it.
- `logctx.With(ctx, "request_id", id)` stores attributes in the context; a
  `slog.Handler` wrapper adds them to every record logged with that ctx
  (`logger.ErrorContext(ctx, ...)`). The request middleware adds
  `request_id`, `authenticate` adds `client_id`. The explicit
  `"request_id"` arguments are gone.
- Rails comparison: `ActiveSupport::TaggedLogging` + `request_id`, but
  carried by `context.Context` instead of thread-local state, which in Go
  doesn't exist (goroutines have no identity on purpose).
- Details that matter: `With` clones the parent's slice before appending
  (two sibling contexts appending to one backing array would overwrite each
  other; there is a test); `Handle` clones the record before adding
  attributes; wrapping twice is a no-op, so nothing is logged twice.
- `testing/slogtest` runs slog's own conformance suite against the wrapper
  (groups, empty attributes, `WithAttrs`). Free test coverage for a handler.
- Caveat: only `...Context` logging methods see the attributes. `Info(msg)`
  without a ctx can't.

### Liveness vs readiness
- `/healthz` = liveness: the process serves HTTP, nothing more. It used to
  ping the database; that is wrong for a liveness probe, since a database
  outage would fail it on every replica and the orchestrator would restart
  them all: no fix, dropped streams.
- `/readyz` = readiness: database ping, and 503 while draining.
- **Draining** on SIGTERM: `api.Drain()` makes `/readyz` fail, then
  `-drain-delay` (0 by default, ~5 s behind a load balancer) gives the
  balancer time to notice before `Shutdown` closes the listener. Without it,
  requests already routed to this replica hit a closed port. In-flight
  requests are served throughout; then `Shutdown` waits for them, as before.

## Day 30: Prometheus metrics, pprof on an admin port

### `internal/metrics`
- **RED:** `gateway_http_requests_total{route,method,code}` (rate and
  errors) and `gateway_http_request_duration_seconds{route,method}`.
  Buckets go up to 120 s: the default ones stop at 10 s, and most LLM
  requests would land in `+Inf`, making percentiles useless.
- **LLM-specific:** `gateway_stream_first_token_seconds{model}`. For a
  stream, total duration says how long the model talked; time to first
  token is what the user waiting for text feels. Plus
  `gateway_streams_active`, which is what to watch during a shutdown.
- **Business:** `gateway_tokens_total{model,direction}` and
  `gateway_cost_micro_usd_total{model}`, from `billing.Record`, the one
  place that knows the final usage and cost. Grafana can now show spend
  per model per hour without touching Postgres.
- Own `prometheus.Registry` instead of the global default: tests create
  as many as they want, and nothing a dependency registers globally leaks
  into `/metrics`. Go runtime and process collectors added explicitly.
- A nil `*Metrics` is a valid no-op (methods on nil pointer receivers),
  so handlers and billing call it without `if m != nil` everywhere.

### Cardinality, the classic Prometheus outage
Every distinct label set is a time series held in memory.
- `route` is the **mux pattern**, never `r.URL.Path`: each route is
  wrapped at registration (`handle(pattern, h)` in `Handler()`), so the
  label is the string it was registered under. All unknown paths count
  under `"/"`; a test sends two different garbage paths and checks for one
  series. (Go 1.23's `r.Pattern` would also work, but only inside the mux:
  our outer middleware sees a copy of the request made by `WithContext`.)
- `model` only from the price table. The first version labeled billing
  metrics with the request's model, and requests refused by the allowlist
  carry whatever the client typed: `"model": random()` in a loop would have
  created series at will. `billing.metricsModel` falls back to the
  requested model for unpriced snapshot IDs, and skips anything not priced.
- `method` is client-controlled too: net/http accepts any token as a
  method, so `FOO /` would add a series. Anything outside the standard
  nine becomes `OTHER`.
- No `client_id` label: unbounded. Per-client numbers live in Postgres.

### Instrumenting without breaking things
- The wrapper's writer implements `Unwrap()`, or `ResponseController.Flush`
  would stop working and break SSE (test: `TestInstrument_KeepsFlush`).
- Panics: no `recover()` in the metrics wrapper. A `panicked := true`
  flag, cleared after `ServeHTTP` returns, tells the deferred function a
  panic is passing through; it counts a 500 and lets the panic continue to
  the recovery middleware with its original stack.

### Admin listener: `/metrics` and `/debug/pprof`
- Separate `http.Server` on `-admin-addr` (default `127.0.0.1:9090`): the
  public port never serves profiles, and the admin port can be kept
  internal by a firewall or NetworkPolicy.
- pprof is not harmless: a CPU profile or a trace burns CPU on request,
  heap profiles may contain prompt text. Binding the admin port off
  loopback without `GATEWAY_ADMIN_TOKEN` is a **startup error**. The token
  is compared with `subtle.ConstantTimeCompare`: unlike API keys (looked up
  by hash), here the secret itself is compared.
- pprof handlers registered by hand on the admin mux; the package's
  `init` also registers them on `http.DefaultServeMux`, which this program
  never serves. `WriteTimeout` is 2 minutes, because `pprof.Profile`
  refuses `?seconds=` longer than the write timeout.
- Shutdown order: the API server first, the admin server last, so metrics
  stay scrapeable while requests drain.

### Not done yet (rest of week 5)
OpenTelemetry tracing, Docker image and docker-compose with Prometheus and
Grafana, Redis cache, retries with backoff, circuit breaker and provider
fallback.
