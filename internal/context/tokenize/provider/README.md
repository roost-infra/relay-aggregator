# Provider token counters

`internal/context/tokenize/provider` implements the provider family from
`tokenizer-unification-plan.md` §4.3: token counts obtained from a provider's
own counting HTTP endpoint.

It is **optional infrastructure with a fail-closed contract**. Every failure
returns `ErrUntrusted` or `ErrProvider`, never a made-up number, so the tokenize
registry can fall back to its calibrated heuristic instead of billing an
inaccurate value.

```
internal/context/tokenize/provider
├── provider.go       Counter, CountFunc, options, HTTP/validation helpers
├── anthropic.go      POST /v1/messages/count_tokens
├── gemini.go         POST /v1beta/models/{model}:countTokens
└── *_test.go         httptest coverage (success/error/timeout/race)
```

## Endpoints

| Provider | Request | Authentication | Success body | Default `Trust` |
|---|---|---|---|---|
| Anthropic | `POST {base}/v1/messages/count_tokens` | `x-api-key: <key>` and `anthropic-version: 2023-06-01` | `{"input_tokens": N}` | **false** |
| Gemini | `POST {base}/v1beta/models/{model}:countTokens` | `x-goog-api-key: <key>` (default) or `?key=<key>` | `{"totalTokens": N}` | **true** |

`base` may include a trailing `/v1` (Anthropic) or `/v1beta` (Gemini); the
constructor strips it so the version is never doubled. For Gemini, a model
passed as `models/gemini-2.0-flash` is accepted and normalized to
`gemini-2.0-flash` in the path.

## API

```go
type CountFunc func(ctx context.Context, model string, body []byte) (int64, error)

type Counter struct {
    Name       string
    Source     tokenize.Source       // always tokenize.SourceProvider
    Confidence tokenize.Confidence   // Anthropic: Low, Gemini: Medium
    Trust      bool
    Fn         CountFunc
}

func NewAnthropicCounter(opts ...Option) *Counter
func NewGeminiCounter(opts ...Option) *Counter

func (c *Counter) Count(ctx context.Context, model, text string) (int64, error)
func (c *Counter) CountBody(ctx context.Context, model string, body []byte) (int64, error)
func (c *Counter) CountModel(ctx context.Context, model, text string) (int64, error) // tokenize.ModelCounter
```

- `Count` wraps one string into the provider's minimal body (one user message)
  and calls `Fn`. Useful for prompts, titles and diagnostics; **not** the
  billing path for a real request.
- `CountBody` sends the body bytes unchanged and is the exact-count entry point.
  The body is validated as a JSON object first. For Anthropic, pass the exact
  body forwarded upstream (typically `wire.Request.Original`), so `system`,
  `tools`, images and `cache_control` blocks are included.
- `CountModel` satisfies `tokenize.ModelCounter`; it is a thin alias for
  `Count`, for mounting in a registry. The registry should still prefer
  `CountBody` when it has the original request.

Options:

| Option | Meaning |
|---|---|
| `WithBaseURL(string)` | API origin or proxy (option > env > default) |
| `WithAPIKey(string)` | Credential; redacted from every error |
| `WithHTTPClient(*http.Client)` | Injected client (tests, TLS, proxy) |
| `WithTimeout(time.Duration)` | Per-call deadline; default 5s |
| `WithTrust(bool)` | Whether counts may be used for billing |
| `WithAnthropicVersion(string)` | `anthropic-version` override |
| `WithGeminiKeyInQuery(bool)` | Send Gemini key as `?key=` instead of header |

Environment fallbacks, read once at construction:

| Provider | Variables |
|---|---|
| Anthropic | `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY`, `ANTHROPIC_VERSION` |
| Gemini | `GEMINI_BASE_URL`, `GEMINI_API_KEY`, `GOOGLE_API_KEY` |

Defaults: `https://api.anthropic.com`, `https://generativelanguage.googleapis.com`,
`anthropic-version: 2023-06-01`. Secrets are never written to logs, metrics or
returned error strings; transport errors and upstream error snippets are
redacted (`[REDACTED]`) before they become an `ErrProvider`.

## Trust policy and the FYT caveat

**Anthropic counters default to `Trust=false`.** The FYT/roost relay used for
Claude in this deployment answers `count_tokens` with values that do not track
upstream usage. Measured examples:

| Prompt | FYT `count_tokens` | Actual `usage.input_tokens` | Error |
|---|---|---|---|
| `hello world` | 5 | 32 | 6.4× undercount |
| Long prompt | 10,647 | 5,792 | 1.84× overcount |

The error changes sign and magnitude with prompt shape, so a single calibration
factor cannot repair it. Using these numbers for `billing_mode=original` would
sometimes overcharge by ~84% and sometimes undercharge by ~84%. Therefore:

- `Trust=false` returns `ErrUntrusted` **before any HTTP request**. The registry
  must fall back to `Fallback + calibration` (or bill as `compressed`).
- `WithTrust(true)` is only appropriate for an official Anthropic endpoint, after
  comparing a sample of `count_tokens` results with `usage.input_tokens` from
  uncompressed requests (plan §6.2: target error ≤ 10%).
- The counter reports `Source=provider` and the family baseline
  `Confidence=low`. A deployment that has validated an official key may promote
  the family confidence (and enable original billing) through registry
  configuration; the provider package itself never claims more than the family
  baseline.

**Gemini counters default to `Trust=true`** and `Confidence=medium`: Gemini is
an optional mount and its `countTokens` is a first-class provider endpoint, not
a compatibility shim. The engine should construct this counter only when a
Gemini base URL/key is configured. Use `WithTrust(false)` to run it in
shadow/cross-check mode.

## Engine integration

The engine must inject the **original request body**, not the flattened text.
For native Anthropic passthrough, `wire.Request.Original` is exactly what is
forwarded, so it is the right argument:

```go
c := provider.NewAnthropicCounter(
    provider.WithBaseURL(upstreamBaseURL),
    provider.WithAPIKey(apiKey),
    provider.WithTrust(verified), // false unless an official key was validated
)

n, err := c.CountBody(ctx, model, originalBody)
switch {
case errors.Is(err, provider.ErrUntrusted):
    // Expected for FYT. Use the calibrated fallback / compressed billing.
case errors.Is(err, provider.ErrProvider):
    // Timeout, 5xx, 401, malformed or absurd response: fall back.
default:
    // n is a validated provider count.
}
```

Important details:

1. For Anthropic, use the bytes forwarded upstream. If a relay component rewrote
   the body (for example Chat's `stream_options` injection), count the rewritten
   body, not the downstream body.
2. Do **not** call `Count` per message and add overhead: that loses
   `system`/`tools`/image accounting and is exactly the failure mode this
   package exists to avoid. `Count` only wraps a single string in one user
   message.
3. For Gemini, `CountBody` expects a Gemini-native body with a `contents` array.
   An Anthropic/Responses body cannot be converted without rewriting, so a
   Gemini mount must construct that body itself; otherwise use `Count` for plain
   text.
4. The registry should map `Counter.Source`/`Counter.Confidence` into
   `tokenize.CountResult` with `Factor=1`. On `ErrUntrusted`/`ErrProvider` it
   must run its normal fallback; do not clamp a failed count to 0.
5. A deployment may wrap `Counter.Fn` before storing it (for example to emit
   latency metrics), but must not mutate the other fields concurrently. After
   construction the counter is read-only and safe for concurrent use.

## Failure semantics

| Condition | Error | HTTP call? | Caller action |
|---|---|---|---|
| `Trust=false` | `ErrUntrusted` | no | calibrated fallback |
| missing API key | `ErrProvider` | no | fallback + config alert |
| invalid base URL | `ErrProvider` | no | fallback + config alert |
| empty/invalid body or model | `ErrProvider` | no | bug; fallback |
| timeout / context canceled | `ErrProvider` | yes (aborted) | fallback |
| non-2xx (401, 429, 5xx) | `ErrProvider` | yes | fallback |
| malformed/non-numeric JSON | `ErrProvider` | yes | fallback |
| `N <= 0` or `N > 10^7` | `ErrProvider` | yes | fallback + investigate |

`WithTimeout` (default 5s) bounds connection, request and response read.
Responses are capped at 1 MiB and count values are sanity-checked against
`MaxReasonableCount` (10,000,000). `CountBody` validates that the body is a JSON
object before spending a network call. The default HTTP client never follows
redirects, so a 3xx cannot turn a count POST into a GET or forward the API key
to another host; it is reported as `ErrProvider`.

## Tests

```sh
gofmt -l internal/context/tokenize/provider
go vet ./internal/context/tokenize/provider/...
go test ./internal/context/tokenize/provider/... -count=1
go test -race ./internal/context/tokenize/provider/... -count=1
```

Coverage includes: Anthropic success + header/body assertions, 401/429/5xx,
timeout, malformed JSON, zero/negative/absurd counts, missing key, env
configuration, option precedence, trust=false/no-HTTP, exactly-forwarded
`CountBody`, Gemini success (header and query-key modes), model/base
normalization, error statuses, malformed values, network-error key redaction,
and concurrent `Count`/`CountBody` under `-race`.
