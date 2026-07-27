# TODO

Findings from a full-project code review. Work through them top to bottom,
committing each one separately.

## High

- [x] 1. `main.go` `loadConfig`: comment stripping is not quote-aware.
  `strings.SplitN(raw, "#", 2)[0]` runs before quote parsing, so
  `password = "a#b"` is truncated and startup fails with the misleading
  `values must be quoted`. Strip comments only outside quoted strings.
- [x] 2. `main.go` `initDB`: `PRAGMA busy_timeout` is per-connection but set
  once on one pooled connection. Concurrent writes on a later connection get
  the default timeout of 0 and fail with `SQLITE_BUSY`. Set it in the DSN
  and/or limit the pool to one writer.

## Medium

- [x] 3. `main.go` `decodeJSON`: the 2 MiB limit is documented against decoded
  content but enforced on the encoded JSON body, so a valid paste full of
  quotes or newlines is rejected with `400 request body too large`. Allow for
  worst-case JSON escaping and keep the semantic check in `savePaste`.
- [x] 4. `main.go` `login`: the session cookie has no `Secure` flag, so a
  7-day credential can leak over a plaintext request.
- [x] 5. `main.go` `login`: no rate limiting or backoff, so the single global
  password can be brute forced at full speed.
- [x] 6. `Dockerfile`: the image bakes in the committed default config, so a
  plain `docker run` starts a network-reachable server with a password
  published in this repository.
- [x] 7. `main.go` `loadConfig`: only an empty password is rejected. Warn
  loudly when the configured password is the shipped default.

## Low-medium

- [x] 8. `main.go` `routes`: `GET /` is a prefix pattern, so every unmatched
  path renders the index with 200 instead of 404. Use `GET /{$}`.
- [x] 9. `main.go` `routes`: `/static/` serves the whole embedded `web/`
  directory, including the raw `index.html` template source.
- [x] 10. `main.go`: private paste and authenticated index responses have no
  `Cache-Control`, so they may be stored by shared caches or bfcache.

## Low

- [x] 11. `main.go` `renderMarkdown`: rewriting rendered HTML with
  `strings.ReplaceAll` to add `target="_blank"` is fragile. Set the
  attributes on the AST instead.
- [x] 12. `main.go` `queryPaste`: the `time.Parse` error is discarded, so a
  malformed `updated_at` silently becomes the zero time.
- [x] 13. `web/static/app.js`: the logout handler has no `try`/`catch`, so a failed
  request leaves the UI in a logged-in state with no error shown.
