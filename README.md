# smtp-bridge

An SMTP submission server that accepts mail from applications and forwards it through an email provider's HTTPS API.

Many applications can only send mail over SMTP. In networks where outbound SMTP is blocked but outbound HTTPS is allowed, such an application cannot reach its provider's SMTP relay. smtp-bridge runs inside that network, speaks SMTP to the application, and sends each message to the provider over HTTPS. Only HTTPS leaves the network, and it honours `HTTPS_PROXY`.

- Stateless: one SMTP transaction becomes one synchronous API call, and the SMTP reply reflects the API result. There is no queue and no disk. Retrying is the application's job.
- The bridge stores no credentials. The application's SMTP password is the provider credential and is passed through.
- Provider-neutral core with a backend seam. [Lettermint](https://lettermint.co) is the first and, for now, only backend.
- A single static binary, also available as a small non-root container image.

Use it when an application can only send by SMTP, outbound SMTP is not available, and the provider has an HTTPS API. It is not a mail server: it does not receive mail, relay without authentication, sign with DKIM or queue.

## Quick start

Run the container with a certificate and key (the submission listener needs TLS):

```sh
docker run --rm --read-only \
  -e SMTP_BRIDGE_LISTEN_SUBMISSION=:2587 \
  -e SMTP_BRIDGE_TLS_CERT_FILE=/certs/tls.crt \
  -e SMTP_BRIDGE_TLS_KEY_FILE=/certs/tls.key \
  -v "$PWD/certs:/certs:ro" \
  -p 2587:2587 -p 9090:9090 \
  wetransform/smtp-bridge:latest
```

The image runs as the non-root user `nonroot` and exposes 587, 465 and 9090. A non-root process can bind ports below 1024 only where the container runtime allows it, so the examples listen on high ports (`:2587`, `:2465`) and map them. Set `SMTP_BRIDGE_LISTEN_TLS=:2465` for an implicit TLS listener as well.

For a quick try without certificates, use the plain listener (local testing only, it allows AUTH without TLS and logs a warning):

```sh
docker run --rm --read-only \
  -e SMTP_BRIDGE_LISTEN_SUBMISSION= \
  -e SMTP_BRIDGE_LISTEN_PLAIN=:2525 \
  -p 2525:2525 -p 9090:9090 \
  wetransform/smtp-bridge:latest
```

## Application settings

Point the application at the bridge instead of the provider's relay and change nothing else:

| Setting | Value |
| --- | --- |
| Host | the bridge's host name |
| Port | the submission port (STARTTLS, default 587) or the implicit TLS port (for example 465) |
| Encryption | STARTTLS (or SSL/TLS on the implicit TLS port) |
| Username | `lettermint` (case-insensitive) |
| Password | the Lettermint project token, which starts with `lm_` |

Team tokens (`lm_team_...`) are not valid for sending and are refused at AUTH. AUTH PLAIN and LOGIN are offered, after TLS only (except on the plain listener).

## Configuration

Environment variables only. Core settings use the prefix `SMTP_BRIDGE_`, backend settings `SMTP_BRIDGE_<BACKEND>_`. Invalid configuration fails at startup with a message that names the variable. A listener variable that is set to an empty value turns that listener off; at least one SMTP listener must be on.

| Variable | Default | Purpose |
| --- | --- | --- |
| `SMTP_BRIDGE_BACKEND` | `lettermint` | Provider backend |
| `SMTP_BRIDGE_LISTEN_SUBMISSION` | `:587` | STARTTLS listener; empty = off |
| `SMTP_BRIDGE_LISTEN_TLS` | off | Implicit TLS listener, for example `:465` |
| `SMTP_BRIDGE_LISTEN_PLAIN` | off | Plain listener, local tests only |
| `SMTP_BRIDGE_TLS_CERT_FILE`, `SMTP_BRIDGE_TLS_KEY_FILE` | none | Server certificate and key; required unless only the plain listener is on |
| `SMTP_BRIDGE_HOSTNAME` | system hostname | Name in greeting and EHLO |
| `SMTP_BRIDGE_MAX_MESSAGE_BYTES` | backend default (Lettermint: 41943040, 40 MiB) | Advertised SIZE limit |
| `SMTP_BRIDGE_MAX_RECIPIENTS` | backend default (Lettermint: 50) | RCPT TO limit |
| `SMTP_BRIDGE_MAX_SESSIONS` | `100` | Concurrent SMTP sessions |
| `SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES` | `8` | Message slots: transactions in DATA or in the provider call at the same time; bounds memory |
| `SMTP_BRIDGE_ALLOWED_CIDRS` | all | Comma-separated CIDRs or IPs allowed to connect; an IPv4-mapped entry (`::ffff:a.b.c.d`, prefix /96 or longer) counts as its IPv4 form, an entry with a zone (`%eth0`) stops the start, and an IPv6 prefix such as `::/0` does not cover IPv4 clients (add `0.0.0.0/0` for those). A value of only commas (no entry) stops the start; unset, empty or blank allows all |
| `SMTP_BRIDGE_SHUTDOWN_GRACE` | `60s` | Wait for in-flight sends on shutdown |
| `SMTP_BRIDGE_CA_BUNDLE` | system roots | Extra CA file for outbound HTTPS (TLS-intercepting proxy) |
| `SMTP_BRIDGE_METRICS_LISTEN` | `:9090` | `/metrics`, `/healthz`, `/readyz`; empty = off |
| `SMTP_BRIDGE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `HTTPS_PROXY`, `NO_PROXY` | from environment | Honoured by the outbound HTTP client |
| `SMTP_BRIDGE_LETTERMINT_API_URL` | `https://api.lettermint.co/v1` | API base URL; override for tests. An `http://` URL to a host other than loopback logs a warning at startup: the token would travel in clear text |
| `SMTP_BRIDGE_LETTERMINT_API_TIMEOUT` | `30s` | Per-request timeout |
| `SMTP_BRIDGE_LETTERMINT_PRESERVE_MESSAGE_ID` | `true` | Forward the application's Message-ID |
| `SMTP_BRIDGE_LETTERMINT_DEFAULT_ROUTE` | empty | Route used when the message names none |
| `SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY` | `true` | Derive an idempotency key when the application sends none |

### Certificates and reload

The certificate and key are read from files, with TLS 1.2 as the minimum. They are re-read on `SIGHUP` and whenever the files' modification time changes (checked when a handshake needs the certificate), so rotated files are picked up in a container without a shell. A failed reload keeps the old certificate and logs an error.

## Behaviour

### Reply codes

| Situation | Reply |
| --- | --- |
| Accepted | `250 2.0.0 Message accepted for delivery id=<message id>` |
| Command needing AUTH before AUTH | `530 5.7.0 Authentication required` |
| Provider rejected the token | `535 5.7.8` |
| Not permitted | `550 5.7.1` |
| Malformed or invalid message (also a missing or ambiguous From, no visible recipient, empty body, a `Content-Type` or `Content-Disposition` that does not parse) | `550 5.6.0` |
| Message over the size limit, or provider answered 413 | `552 5.3.4` |
| Duplicate still being processed | `451 4.7.0` |
| Duplicate refused | `550 5.7.0` |
| Provider rate limit | `451 4.7.1` |
| Provider unavailable (5xx or other unexpected status) | `451 4.3.0` |
| Provider unreachable (network, proxy, timeout) | `451 4.4.1` |
| Message data could not be read from the client | `451 4.3.0` |
| A line of the message longer than 1 MiB | `550 5.6.0 Line too long` |
| No free message slot within 5 seconds | `451 4.3.1 Server busy, retry later` |
| Too many connections | `421 4.7.0 Too many connections` |
| Client address not allowed | `554 5.7.1 Access denied` |
| Shutting down | `421 4.3.2 Service shutting down` |
| Internal error while handling DATA | `421 4.0.0` and the connection is closed |
| Authentication error that is not a credential refusal | `454 4.7.0` |

When the provider accepted the message (2xx) but its response carried no readable message ID, the reply is `250 2.0.0 Message accepted for delivery` without `id=`, and a warning is logged: the message has been accepted all the same.

4xx means retry later, 5xx means fix and resend. The reply text for provider errors comes from the backend, is reduced to one line of printable ASCII and at most 200 characters, and never contains a credential. If the provider's error message echoes the token, the reply shows `[token]` instead.

A wrong token passes AUTH, which only checks the shape of the credential (it makes no network call), and is refused with `535 5.7.8` at the end of DATA. "Test connection" functions that only log in therefore report success for a wrong token.

### Which recipients see which addresses

The envelope decides who receives the message; the headers decide what recipients see. The bridge sends `To` and `Cc` header addresses that are also envelope recipients as visible recipients (compared case-insensitively; an address in both stays in `to` only). Every other envelope recipient, including those the application put in Bcc, becomes a hidden `bcc` recipient; `bcc` is sorted by address, and of recipients differing only in case the byte-smallest spelling is kept, so a retry with the recipients in another order sends the same request. A `Bcc` or `Resent-Bcc` header is never forwarded.

Lettermint needs at least one `to`:

- If To is empty and Cc is not, the first Cc address moves to `to`.
- If To and Cc are both empty and there is exactly one recipient, it moves to `to`.
- If To and Cc are both empty and there are several recipients, the message is refused with `550 5.6.0 Message needs a visible To or Cc recipient`. A hidden recipient is never made visible to others.

This also affects list-style mail: a message whose `To` names a list address that is not in the envelope, with the subscribers only in RCPT TO, ends up with an empty To and is refused when it has several recipients. Likewise, an application that sends one transaction per recipient with the full list in the headers shows each recipient only their own address.

Each `To`, `Cc` or `Reply-To` header line is parsed on its own and the addresses of all lines are combined. A line that does not parse, or an empty group such as `undisclosed-recipients:;`, counts as absent; the other lines still count.

### Limits and memory

- Recipients: 50 by default. The 51st gets `452 4.5.3 Maximum limit of N recipients reached` (text from the SMTP library).
- A recipient address with a control character (for example `\x01` or DEL, bare or inside a quoted local part) or bytes that are not valid UTF-8 gets `501 5.1.3 Bad recipient address`: formatting or JSON-encoding it for the API could turn it into another mailbox.
- Size: 40 MiB of raw DATA by default; larger gets `552 5.3.4`. The API accepts 50 MB of JSON with attachments in base64, so files of about 29 MB get through.
- MIME structure: at most 20 levels of nesting, 1000 parts below the top level (multipart containers included) and 10000 header fields in the whole message (the top-level header and every part's header; continuation lines do not count) and 1 MiB of header bytes in the whole message (every header line, continuation lines and line endings included; everything taken from headers, such as addresses, tags and forwarded headers, is bounded by it), and 1000 RFC 2047 encoded words (`=?`) in the header values of the whole message, counted before decoding since each can cost tens of KiB to convert; more gets `550 5.6.0 Malformed message`. At most 10 distinct `message warning` lines per message, then one `further warnings suppressed`.
- Sessions: 100 concurrent by default.
- Timeouts: 5 minutes per command and for DATA.
- Line length: 1 MiB per line, for commands and for the message data (the SMTP library's default is 2000 bytes, which refuses real mail such as unwrapped HTML). A longer line in DATA gets `550 5.6.0 Line too long`, since the same message would fail again; the library then closes the connection at the next command.
- Message slots: receiving DATA and sending to the provider needs one of 8 slots by default. The slot is taken at the start of the DATA hook; a transaction that gets none within 5 seconds is answered `451 4.3.1`. The SMTP library has already sent its `354` and discards the body before it sends the refusal, so the client uploads the message before it sees the 451.
- Memory: a message is held in memory at least three to four times (raw bytes, decoded parts, base64 attachments, JSON body), and buffer growth and garbage collection add to that. Worst case is at least `slots × max message size × 4`, so the defaults give at least 8 × 40 MiB × 4 ≈ 1.3 GiB; by estimate the real peak is nearer 6 to 8 times the message size. Lower `SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES` or `SMTP_BRIDGE_MAX_MESSAGE_BYTES` to bound it further, size the container's memory limit with headroom, and set `GOMEMLIMIT` to about 90% of that limit (for example `GOMEMLIMIT=2700MiB` with a 3 GiB limit), so the Go runtime collects garbage before the container is killed. Command lines are buffered up to the 1 MiB line limit per session, before authentication too, so the default 100 sessions can add about 100 MiB.

### Idempotency

When the application sends no `Idempotency-Key` header, the bridge uses `sb-` plus the hex SHA-256 of the envelope sender, the sorted recipients and the raw DATA bytes. An application that retries the identical message after a timeout then gets the original result instead of a duplicate. An invalid application key (not 1 to 255 printable ASCII characters without spaces) is ignored and the fallback applies. Set `SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY=false` to use only keys the application supplies.

Two limits:

- An application that deliberately sends byte-identical messages (no `Date` or `Message-ID`) gets a 250 with the earlier message ID, and nothing new is sent, while the provider keeps the key (24 hours, per project). Such applications need the fallback off or their own key.
- An application that rebuilds the message on retry gets a new key, so its retry after a timeout can send twice. "A retry sends exactly one message" holds only for applications that resend identical bytes.

When the provider answered 5xx and the outcome is unknown, the application gets a 451 and retries the identical message. The retry reuses the same idempotency key, and the provider answers 409 for it (any 409 reason other than `concurrent_idempotent_requests`). The bridge turns that into `550 5.7.0 Duplicate refused` until the key expires, although the first message may not have been sent. This follows Lettermint's relay (`451` while a duplicate is processing, `550` otherwise). The transaction log line for the refused retry has `provider_status` 409 and a `provider_reason` other than `concurrent_idempotent_requests`.

### Control headers

Lettermint's control headers are mapped to API fields and not forwarded: `X-Lettermint-Route`, `X-LM-Tag` (or `X-Tag`), `X-LM-Tags`, `X-LM-Metadata-<key>` (or `X-Metadata-<key>`), `X-LM-Scheduled-At`, `X-LM-Override-Track-Opens`, `-Track-Clicks`, `-TLS`, `X-Lettermint-Sandbox-Result` and `Idempotency-Key`. Any other `X-LM-*` or `X-Lettermint-*` header is dropped. Other headers (`X-*`, `List-*`, `In-Reply-To`, `References`, `Sender`, `Auto-Submitted`, `Precedence`, ...) are forwarded unchanged, except that control characters in a decoded value (CR, LF, tab and the like, for example from an RFC 2047 encoded word) become spaces; the same applies to the subject, attachment filenames and content IDs. Attachments keep their bytes and content type (with parameters). A nested multipart part marked `Content-Disposition: attachment` (a forwarded message's parts, for example) is sent as one attachment with its bytes as received and its boundary, not unpacked. Display names (in `from`, `to`, `cc` and `reply_to`) are sent as UTF-8, not as RFC 2047 encoded words: an ASCII name is quoted the way Go's `net/mail` does (`"Jane Doe" <a@example.org>`), any other name is sent as it is when it needs no quoting (`Jörg <a@example.org>`) and as a quoted string otherwise (`"Müller, Jörg" <a@example.org>`). Control characters in a name (CR, LF, tab and the like, for example from a decoded encoded word) become spaces, so a name can never break the header line; a name of nothing else is dropped.

Text bodies, the subject and other header text are sent as UTF-8: declared charsets and RFC 2047 encoded words are decoded. Text that is not valid UTF-8 although it declares no charset, `us-ascii` or `utf-8` (a raw 8-bit header, or a body from a legacy application) is repaired instead of losing all its non-ASCII characters. Text that is mostly UTF-8 (fewer invalid sequences than valid multi-byte UTF-8 characters, and at least one such character; a cut character counts as one invalid sequence, and a cut character at the very end does not count; for example a subject cut inside a character or one stray Latin-1 byte in a UTF-8 template) is kept, and only the invalid sequences become replacement characters (U+FFFD). Any other such text is decoded as Windows-1252, the way mail clients guess legacy 8-bit text. Either way the message is accepted and a `message warning` line without content is logged. In `From`, `To`, `Cc` and `Reply-To` this applies to display names only: an address is never guessed, so a header line that is not valid UTF-8 and whose address itself holds a non-ASCII character counts as unparseable (`From` is refused with `550 5.6.0`; a `To`, `Cc` or `Reply-To` line counts as absent). Valid UTF-8 without a declared charset is sent as it is.

## Logging, metrics and health

Logs are JSON on standard error, one `transaction` line per mail transaction with: backend, credential fingerprint (first 8 hex characters of the token's SHA-256), client IP, sender domain, recipient count, size, result, SMTP code, enhanced status code (`enhanced_code`), reason, provider status, provider error code, provider reason, failing field names (at most 20, sorted, each capped like the other provider values), retry-after, message ID and duration. The result is one of:

- `sent`
- `tempfail`
- `permfail`
- `aborted`: the transfer ended without a reply to forward (`smtp_code` is 0), that is RSET or a disconnect during a chunked (BDAT) transfer, or the library's refusal of an oversize later chunk (the client got 552).

The `reason` field says why a transaction failed (it is empty for `sent` and `aborted`):

- a backend error class: `auth_rejected`, `not_permitted`, `invalid_message`, `too_large`, `duplicate_in_progress`, `duplicate_refused`, `rate_limited`, `unavailable`, `unreachable`;
- or a reason the bridge decided itself: `busy` (no free message slot), `read_failed` (the message data could not be read), `line_too_long`, `too_large` (over the size limit), `malformed` (the message does not parse, or has no usable From), `shutdown`, `panic`.

When the provider is unreachable, a `provider unreachable` line at warn level carries the transport error as `cause` (DNS, proxy, TLS or timeout, naming the URL or proxy address), which is usually what an operator needs behind an egress proxy. A credential in it is replaced by `[token]`. When the provider answers with an error status but its body cannot be read (cut off or timed out), the reply follows that status (an empty provider message gives a fixed text, for example `Not permitted`), except 409, which needs the body and gets `451 4.4.1`; the transaction line carries the status, and a `provider response unreadable` warning line carries the `cause`.

Tokens, passwords, attempted usernames, bodies, subjects, full recipient addresses, provider response bodies and reply texts built from them are never logged and never appear in metrics, at any log level. A failed AUTH is logged without the attempted username. The provider's error code, 409 reason and message ID are cut to 200 characters, with a credential in them replaced by `[token]`.

Metrics are served on `SMTP_BRIDGE_METRICS_LISTEN` (`:9090`) at `/metrics`, together with the Go runtime and process collectors:

- `smtp_bridge_sessions_active` (gauge)
- `smtp_bridge_messages_total{result}`
- `smtp_bridge_backend_requests_total{backend, status}`
- `smtp_bridge_backend_request_duration_seconds` (histogram)
- `smtp_bridge_message_size_bytes` (histogram)

There is no per-credential label: the credential is only shape-checked, so any client could create unbounded label values.

`/healthz` answers 200 while the process is alive. `/readyz` answers 200 when all configured listeners are up and the bridge is not shutting down. The provider is not probed: behind a proxy its name need not resolve locally, and a provider outage should give applications a 451, not a refused connection.

## Shutdown

On SIGTERM or SIGINT the bridge stops accepting connections. MAIL, RCPT and DATA after that get `421 4.3.2`. Transactions that already hold a message slot finish and get their real reply. Idle connections do not delay the exit. When the grace period (`SMTP_BRIDGE_SHUTDOWN_GRACE`) ends, the remaining connections are closed, a warning is logged and the process exits with status 0. A second signal during the grace period has no effect.

The default grace period of 60 seconds is longer than the default termination grace period of common orchestrators (30 seconds in Kubernetes), after which they kill the process. Set the orchestrator's grace period (in Kubernetes `terminationGracePeriodSeconds`) above `SMTP_BRIDGE_SHUTDOWN_GRACE`, or lower the latter, so that sends in flight can finish.

If an SMTP listener stops at runtime (not because of a shutdown), the bridge logs an error, shuts down the rest the same way and exits with status 1, so that the orchestrator restarts it. The same holds for the metrics listener.

## Known differences from Lettermint's relay

- Bare LF is accepted and normalised to CRLF; the relay rejects it with 451.
- The 51st recipient gets `452 4.5.3`; the relay answers 550.
- AUTH before STARTTLS gets the SMTP library's own `523 5.7.10 TLS is required`; the relay answers 504.
- AUTH checks only the shape of the credential, so a wrong token is refused with 535 at the end of DATA (see Behaviour).
- A message with several recipients and no visible To or Cc is refused; what the relay does with it is not documented.
- `X-Tag`, `X-Metadata-*` and `Idempotency-Key` are not forwarded to the recipient; the relay's docs suggest it leaves them in.
- The fallback idempotency key; the relay only uses a key the application sends.
- A subject that is empty is sent as `(no subject)`, because the API requires one (see the smoke test below).
- A body shorter than 3 characters is dropped, and a message with no body left is refused with `550 5.6.0`.

## Differences found against the Lettermint docs

None found so far between Lettermint's API documentation, its Go SDK (v3.4.0) and the behaviour the bridge relies on. Several points are not documented and are still open until the smoke test below has been run against the real API:

- whether an empty subject is accepted (the bridge sends `(no subject)` until then);
- how non-ASCII display names are handled (the bridge sends raw UTF-8);
- which header names the API accepts in `headers` (for example `X-Mailer`, `References`, `List-Unsubscribe`, `Auto-Submitted`);
- the `content_id` rules in practice, the shape of a 413 body, and whether the 50 MB limit is decimal or binary.

Record the results here.

## Limits that come from the SMTP library

The bridge is built on [go-smtp](https://github.com/emersion/go-smtp) without a fork. Where the library fixes a reply or has no hook, its behaviour wins:

- AUTH before STARTTLS and the too-many-recipients reply, as above.
- Over DATA the largest accepted message is the size limit minus one byte: the library refuses a message of exactly the limit with 552 before it reads the end-of-data line, although EHLO advertises the limit and `MAIL FROM ... SIZE=` with it is accepted. BDAT accepts a message of exactly the limit.
- If the first BDAT chunk is already over the size limit, the library rejects it before the session sees any data: the client gets 552 and there is no transaction log line.
- Known defect in go-smtp v0.26.0: a client that sends RSET in the middle of a BDAT (chunked) transfer and then starts another BDAT on the same connection triggers a data race in the library. The client can get a 451 for a message that is forwarded anyway, so its retry can duplicate the message when no idempotency key applies. CHUNKING cannot be switched off in the library, and ordinary clients do not send this sequence.

## Smoke test with swaks

Against a Lettermint sandbox project, with a sandbox token, `swaks` and a running bridge (here on `localhost:2587`):

```sh
swaks --server localhost:2587 --tls \
  --auth PLAIN --auth-user lettermint --auth-password "$LETTERMINT_SANDBOX_TOKEN" \
  --from sender@example.org --to rcpt@example.com \
  --header "Subject: smoke test" \
  --header "X-Lettermint-Sandbox-Result: delivered" \
  --body "Hello from the bridge"
```

Expected: `250 2.0.0 Message accepted for delivery id=...`. Use `--tls-verify` or a trusted certificate as needed. A second run with `--header "Subject:"` checks whether the API accepts an empty subject. This is still an open question: until it is confirmed, the bridge sends `(no subject)` for an empty one.

Before the first production use, also check a non-ASCII display name in `From` and `To` (for example `--header 'From: =?UTF-8?Q?J=C3=B6rg_M=C3=BCller?= <sender@example.org>'` and `--header 'To: =?UTF-8?Q?J=C3=B6rg_M=C3=BCller?= <rcpt@example.com>'`, the encoded form applications send): the received message must show `Jörg Müller` in both. The bridge sends such names as raw UTF-8, and the API's handling of them is not documented.

## Adding a backend

A backend is one Go package under `internal/backend/`:

1. Implement `bridge.Backend` (`internal/bridge`): `Name`, `Authenticate` (shape check only, no network), `Limits` and `Send`. `Send` receives the neutral `Message` and returns a `Result` or a `*bridge.Error` with a class and a reply text that contains no credential.
2. Register it in `internal/backend/registry.go`.
3. Read its settings from `SMTP_BRIDGE_<NAME>_` variables in `internal/config`.

The core handles SMTP, TLS, limits, MIME parsing, logging and metrics, so none of that changes.

## Development

Tools come from [mise](https://mise.jdx.dev):

```sh
mise install
mise run ci:check     # fmt-check, lint, test (race detector, needs a C compiler), build
mise run build:docker # build the image locally with docker buildx bake
```

To run the bridge locally with the plain listener on `:2525` against a stand-in provider API on `:8025`, in two terminals:

```sh
mise run dev:stub
mise run dev
```

Then send with `swaks --server localhost:2525 --auth PLAIN --auth-user lettermint --auth-password lm_testtoken123 --from a@example.org --to b@example.com`. The stub accepts every send and prints one line per request, without the token or the content.

The dependency `go-sasl` has no release tags, so `go.mod` pins it to a pseudo-version.

Releases are built from a git tag; the version is injected at build time (`-X main.version`).

## License

Apache-2.0, copyright wetransform GmbH. See [LICENSE](LICENSE).
