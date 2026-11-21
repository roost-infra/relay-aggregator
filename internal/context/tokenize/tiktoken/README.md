# tokenize/tiktoken

Exact token counting for OpenAI-family models, built on
[`github.com/pkoukk/tiktoken-go`](https://github.com/pkoukk/tiktoken-go). This is
the OpenAI family counter of the tokenizer unification plan (§4.1): it maps a
model to a BPE encoding, calls `Encode(text, nil, nil)` and returns the number
of tokens.

```go
tok := tiktoken.New() // or tiktoken.NewWithEncoding(overrides)
n, err := tok.Count(ctx, "gpt-4o", "hello world")
if errors.Is(err, tiktoken.ErrUnsupportedModel) {
    // registry: fall back to the heuristic/calibrated counter
}
```

## Model → encoding mapping

| Encoding        | Models (case-insensitive prefix match)                                                       |
| --------------- | -------------------------------------------------------------------------------------------- |
| `o200k_base`    | `gpt-6*`, `gpt-5*`, `gpt-4o*`, `gpt-4.1*`, `chatgpt-4o*`, `o1*`, `o3*`, `o4*`                |
| `cl100k_base`   | `gpt-4*` (except the `gpt-4.1*` family above), `gpt-3.5*`, `text-embedding-3*`, `davinci-002` |

A prefix matches only at a token boundary: `gpt-4o`, `gpt-4o-mini`,
`gpt-4.1-mini`, `o3-mini` and `gpt-5.1-codex` match, while `o100` and `gpt-4x`
do not. Newer families are checked first so `gpt-4.1*` and `gpt-4o*` do not fall
into the `gpt-4*` → `cl100k_base` rule.

Anything else returns `ErrUnsupportedModel` (`errors.Is`-able), which is the
registry's signal to try the next counter (heuristic + calibration). An empty
text is `0` tokens and never errors, even for an unsupported model.

Overrides win over the built-in table:

```go
tok := tiktoken.NewWithEncoding(map[string]string{
    "my-finetune-42": "o200k_base", // exact, case-insensitive
    "acme-*":         "o200k_base", // prefix pattern; longest prefix wins
})
enc, ok := tok.EncodingFor("my-finetune-42")
```

`New()` and the package-level `tiktoken.EncodingFor(model)` expose the built-in
mapping (`(encoding, bool)`), and the method `(*Tokenizer).EncodingFor` applies
the override map first. The map is copied at construction.

## Semantics

- **Ordinary tokens only.** `Encode(text, nil, nil)` counts `<|im_start|>` and
  other markers as plain text; special tokens are never added to user content.
- **Empty text** → `0`.
- **Panics are errors.** The dependency's `Encode` is wrapped in `recover`, so
  malformed input cannot crash the gateway; a panic becomes a normal error and
  the registry can fall back.
- **No caching here.** Encodings are loaded and memoised once per tokenizer
  (concurrent callers share one object). Prompt→count caching belongs to the
  registry's `CountCache`.
- **Confidence/source.** `Source()` returns `"tiktoken"`, `Confidence()` returns
  `high`. These are package-local types shaped like the plan's enums because
  this package must not import its parent (`tokenize` would import this package
  in turn, creating a cycle). The registry converts them with a simple cast.
- **Cancellation.** A canceled/expired context returns its error before
  encoding; encoding itself is not interruptible.
- **Concurrency.** `Count`, `CountModel` (alias), `EncodingFor` and the helpers
  are safe for concurrent use; `go test -race` covers concurrent first-load and
  encode.

## Encoding files and offline use

`tiktoken-go` v0.1.8 does **not** embed the BPE ranks. `tk.GetEncoding(name)`
downloads the `.tiktoken` file from
`https://openaipublic.blob.core.windows.net/encodings/` on first use and caches
it on disk (SHA-1-named file under `$TIKTOKEN_CACHE_DIR`, else
`$DATA_GYM_CACHE_DIR`, else `os.TempDir()/data-gym-cache`). Consequences:

- The first count per encoding in an environment needs network access; without
  it `Count` returns a load error and the registry falls back (it does not
  fail the request).
- To run fully offline, pre-seed that cache directory during deploy (or point
  `TIKTOKEN_CACHE_DIR` at a baked directory) and warm both encodings once.
- Load failures are retried on the next `Count`; a failed load is not memoised.

The plan's "pure Go, offline encoding files" description is optimistic for this
dependency version; the download happens lazily and only once per machine.

## Tests

`tokenizer_test.go` holds golden counts for English, Chinese, mixed text, Go and
JSON code, emoji (including a ZWJ sequence), and repeated long text under both
encodings. The expected values were cross-checked against `openai/tiktoken`
0.14.0 (Python) with `disallowed_special=()`; there is also an unknown-model
test, override tests, load-error/panic-guard test, canceled-context test and a
concurrent `-race` test.

## Licenses

This package's direct dependency is:

- `github.com/pkoukk/tiktoken-go` v0.1.8 — MIT License, Copyright (c) 2023
  ImmortalFog. Transitive dependencies: `github.com/dlclark/regexp2` (MIT) and
  `github.com/google/uuid` (BSD-3-Clause).
- The encoding data files fetched at runtime are published by OpenAI at the
  `openaipublic.blob.core.windows.net` location above; `tiktoken` itself is MIT
  licensed.

No tokenizer files are vendored into this repository.
