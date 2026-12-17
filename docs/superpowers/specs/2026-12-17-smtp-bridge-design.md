# SMTP bridge: design

Date: 2026-12-17

This design started from an internal implementation brief for an
SMTP-to-Lettermint bridge. It is self-contained and supersedes the brief; the
differences are listed in
[Changes against the brief](#changes-against-the-brief).

Items marked **(call)** were decided by the author of this document, not by
the product owner, and can be overruled in review.

## Intent

Many applications can send mail only over SMTP. In networks where outbound
SMTP is restricted but outbound HTTPS is available, such an application
cannot reach an email provider's SMTP relay directly, while the provider's
HTTPS API is reachable. The first provider is Lettermint, a transactional
email provider.

The SMTP bridge is a small internal SMTP submission server. Apps send mail to
it over SMTP; it forwards each message through the provider's HTTPS API. Only
HTTPS leaves the network.

The bridge is designed as a generic bridge: a provider-neutral core plus a
provider backend. Lettermint is the first and, for now, only backend. Other
providers can be added later as further backends.

## Goals

- An existing app sends through the bridge by changing only SMTP host and port
  from `smtp.lettermint.co` to the bridge. Behaviour matches Lettermint's own
  relay as closely as practical.
- Each app keeps its own provider credential. The bridge stores none; it
  passes through what the app sends as SMTP password.
- Stateless: one SMTP transaction becomes one synchronous API call, and the
  SMTP reply reflects the API result.
- A second provider can be added as one Go package without touching the SMTP,
  MIME, logging or metrics code.
- Clear SMTP replies so apps can tell "retry later" (4xx) from "fix and
  resend" (5xx).

## Non-goals (v1)

- Queueing or persistence. Retries are the app's job. If some apps cannot
  retry, Postfix goes in front later.
- More than one provider in one running instance. One deployment uses one
  backend, selected by configuration. A second provider means a second
  instance.
- A config-driven "generic HTTP" backend. New providers are added in code.
- A second backend. Only the seam is built now.
- Inbound mail, relaying without AUTH, DKIM signing, a web UI, rewriting From
  addresses.
- Deployment manifests (where the bridge runs is still open).
- Git hooks (hk). **(call)**
- Sending one transaction as several API calls. A message is one API call or
  it is refused.

## Anti-goals

- A token, message body or subject appearing in any log line or metric, at
  any log level.
- The bridge accepting a message (250) that the provider did not accept.
- A recipient's address becoming visible to other recipients when the app
  did not put it in To or Cc.
- An abstraction so general that the Lettermint behaviour drifts from
  Lettermint's own relay.

## Constraints

- Go. Dependencies: `github.com/emersion/go-smtp`,
  `github.com/emersion/go-message`, the Prometheus Go client, and the standard
  library (`log/slog` for logging). The Lettermint backend additionally uses
  Lettermint's Go SDK, `github.com/lettermint/lettermint-go/v3` (MIT, no
  dependencies of its own; decided by the product owner). What these require
  directly is also
  allowed: `github.com/emersion/go-sasl` (go-smtp's AUTH interface) and
  `golang.org/x/text` (charset decoding via `go-message/charset`). Use the
  latest releases. Ask before adding anything else to the shipped binary.
  Test-only and build-tool dependencies are the builder's choice.
- The SMTP behaviour is built on go-smtp as it is, without a fork. Where the
  library fixes a reply or offers no hook, the library's behaviour wins and
  the README notes it. Known cases are named under
  [Core: SMTP behaviour](#core-smtp-behaviour); the builder checks them
  against the current release first.
- Outbound traffic may go through an HTTPS proxy (`HTTPS_PROXY`, `NO_PROXY`).
- Tools are provided by mise. Commits follow Conventional Commits.
- The Lettermint details below were checked against the Lettermint docs on
  2026-12-17 (see [Sources](#sources)); where the docs differ from the brief,
  the docs win and the difference is listed under
  [Changes against the brief](#changes-against-the-brief). The check was done
  through a summarising reader, so the builder takes the request and error types from the
  SDK, re-reads the OpenAPI spec for what the fields mean, and notes any
  further difference in the README. Points the docs leave open are listed under Open questions.

## Approaches

Two decisions were made in conversation with the product owner.

**How a running bridge picks its provider**

1. One provider per deployment, selected by configuration. **Chosen.**
   Simplest, and the app-facing behaviour (username `lettermint`, token as
   password) can match Lettermint's relay exactly.
2. Several providers in one instance, chosen per session by SMTP username or
   listener port. One service to run, but needs a routing config and makes
   the auth rules a bridge convention rather than Lettermint's.

**Where the line between core and provider sits**

- A. Core parses, provider maps. **Chosen.** The core owns SMTP, TLS,
  limits, MIME parsing, logging and metrics, and hands the backend a neutral
  message. A new provider is an auth rule, a mapping and an error table. Risk:
  the neutral message is shaped by one provider and may need adjusting when
  the second arrives.
- B. Core passes raw bytes, provider does everything. Most flexible, but
  every provider would repeat MIME parsing and recipient logic, the largest
  and most error-prone part. A covers a raw-MIME provider later because the
  neutral message also carries the raw bytes.
- C. A config-driven generic HTTP backend. Dropped: auth rules, control
  headers and error shapes differ too much to express in templates.

## Architecture

```
app --SMTP 587/465, AUTH--> [smtp-bridge core] --Backend.Send--> [lettermint backend]
                                                                    |
                                   HTTPS POST /v1/send via egress proxy --> api.lettermint.co
```

Flow of one transaction:

1. App connects, upgrades to TLS, sends AUTH. The core calls
   `Backend.Authenticate(user, pass)`. The backend only checks the shape of
   the credential; it makes no network call.
2. The core enforces limits on MAIL FROM, RCPT TO and DATA.
3. At end of DATA the core parses the MIME message into a neutral `Message`.
4. The core calls `Backend.Send(ctx, credential, message)`.
5. The backend builds and sends the API request and returns a result or a
   classified error.
6. The core turns that into the SMTP reply, one log line and metrics.

No queue, no disk, no database.

### The backend seam

Indicative shape; exact names and fields are the builder's:

```go
type Backend interface {
    Name() string
    // Shape check only, no network. Returns ErrBadCredentials on mismatch.
    Authenticate(username, password string) (Credential, error)
    // Provider defaults for max recipients and max message size.
    Limits() Limits
    Send(ctx context.Context, cred Credential, msg *Message) (Result, error)
}

type Credential interface {
    Fingerprint() string // first 8 hex chars of SHA-256 of the secret
}

type Result struct {
    MessageID string // provider's id, used in the 250 reply
}
```

`Message` carries:

- envelope sender and envelope recipients
- `From` (with display name), `To`, `Cc`, `Bcc` (already split, see below),
  `ReplyTo`
- `Subject`, decoded
- `Text` and `HTML` bodies, decoded to UTF-8, either may be absent
- attachments: filename, content type, bytes, content ID if the part has one
- all remaining headers, in order, with repeats preserved
- the raw DATA bytes and a SHA-256 over (envelope sender, sorted envelope
  recipients, raw DATA bytes). "Raw" means the bytes as the library's DATA
  reader delivers them, before the bridge changes anything.

The core does not interpret provider control headers. It passes all headers
that it has not consumed itself; the backend picks out its own, and decides
which of the rest to forward.

Errors returned by `Send` carry a class and a reply text. The core maps the
class to the SMTP reply codes:

| Class | SMTP reply |
| --- | --- |
| auth rejected | `535 5.7.8` |
| not permitted | `550 5.7.1` |
| invalid message | `550 5.6.0` |
| too large | `552 5.3.4` |
| duplicate in progress | `451 4.7.0` |
| duplicate refused | `550 5.7.0` |
| rate limited | `451 4.7.1` |
| provider unavailable | `451 4.3.0` |
| unreachable (network, proxy, timeout) | `451 4.4.1` |

The backend supplies the whole reply text (see the backend's error table) and
guarantees it contains no credential. The core reduces it to one line of
printable ASCII and trims it to 200 characters. The reply text goes to the
app; it is not logged. An unclassified error is treated as provider
unavailable with a generic text. **(call)**

Backends are registered in code and selected by `SMTP_BRIDGE_BACKEND`. An
unknown name fails at startup.

### Core: SMTP behaviour

- Listeners: submission with STARTTLS (default `:587`); optional implicit TLS
  (e.g. `:465`); optional plain listener for local testing only, off by
  default, logs a warning when on. On the plain listener AUTH is allowed
  without TLS. Each listener is off when its variable is set to an empty
  value; at least one must be on.
- TLS: certificate and key from files. Minimum TLS 1.2. The files are
  re-read on SIGHUP and when their modification time changes (checked when a
  handshake needs the certificate), so rotated files are picked up in a
  container without a shell. A failed reload keeps the old certificate and
  logs an error.
- AUTH before TLS is refused. go-smtp answers this itself
  (`523 5.7.10 TLS is required` at the time of writing); that reply is
  accepted.
- EHLO advertises PIPELINING, 8BITMIME, SMTPUTF8, ENHANCEDSTATUSCODES,
  `SIZE <limit>`, STARTTLS, and `AUTH PLAIN LOGIN` (after TLS only).
- AUTH PLAIN and LOGIN, delegated to the backend. If go-sasl ships no LOGIN
  server mechanism, a small one is written in the bridge. Mismatch →
  `535 5.7.8 Authentication credentials invalid`. MAIL FROM before AUTH →
  `530 5.7.0 Authentication required`.
- Size: over the limit → `552 5.3.4`.
- Recipients: one more than the limit → `452 4.5.3 Too many recipients`.
- A recipient address holding a control character or bytes that are not
  valid UTF-8 → `501 5.1.3 Bad recipient address`; formatting it for the API
  could drop the character, JSON encoding would replace an invalid byte with
  U+FFFD, and either names another mailbox.
- Timeouts: 5 minutes per command and for DATA.
- Line length: 1 MiB per line, for commands and DATA (go-smtp's
  `MaxLineLength`, default 2000, raised: real mail has longer lines, and 0
  would lift the bound on commands before AUTH too). A longer DATA line →
  `550 5.6.0 Line too long`, permanent, since the same message would fail
  again; go-smtp then closes the connection at the next command.
- The bridge wraps the listeners (`net.Listener`) and tracks connections
  itself. The session limit, the allowlist and the shutdown below are built
  on that wrapper, because go-smtp offers no hook before its greeting, does
  not close a connection whose session was refused, and its `Shutdown` and
  `Close` do not tell idle connections from in-flight ones. The wrapper sits
  on the TCP listener, below TLS: go-smtp recognises an encrypted connection
  only by its `*tls.Conn` type, so on the implicit TLS listener it must
  receive the `*tls.Conn` itself (`tls.NewListener` over the tracking
  listener), otherwise AUTH is refused there. A refusal at connect (session
  limit, allowlist) is written as a reply on the submission and plain
  listeners; on the implicit TLS listener the connection is closed without a
  reply, since a clear-text reply cannot be read there. **(call)**
- Session limit (default 100): a connection over the limit gets
  `421 4.7.0 Too many connections` from the wrapper at connect and is
  closed.
- Message slots: receiving DATA and sending to the provider needs one of a
  fixed number of slots (default 8). The slot is taken at the start of the
  library's DATA hook. A transaction that gets no slot within 5 seconds is
  answered `451 4.3.1 Server busy, retry later`. go-smtp has sent its `354`
  before the hook runs and discards the body before it sends the refusal,
  so the client uploads the message before it sees the 451; this is
  accepted, since the body is not held in memory. This bounds
  memory independently of the session count: a message is held in memory
  about three to four times (raw bytes, decoded parts, JSON body), so the
  defaults give a worst case of roughly 8 × 40 MiB × 4 ≈ 1.3 GiB. The README
  states this formula.
- Optional client IP allowlist (CIDRs); a connection from another address
  gets `554 5.7.1 Access denied` from the wrapper at connect and is closed.
- Bare LF from apps is accepted and normalised to CRLF, as far as go-smtp's
  DATA reader lets bare LF through.
- Success → `250 2.0.0 Message accepted for delivery id=<message id>`, the
  wording of Lettermint's relay with an enhanced status code added.
  **(call)**
- MIME parse failure (including a present `Content-Type` or
  `Content-Disposition` that does not parse) → `550 5.6.0 Malformed message`.
- Graceful shutdown on SIGTERM/SIGINT: stop accepting connections; MAIL,
  RCPT and DATA commands received after shutdown began get
  `421 4.3.2 Service shutting down` (for DATA after the library has
  discarded the body, as with the slot refusal); transactions that already
  hold a message slot finish and get their real reply. When no transaction
  holds a slot, or when the grace period (default 60s) ends, the bridge
  closes the remaining connections through its own tracking and exits. Idle
  connections do not hold the shutdown. **(call)**

### Core: MIME to neutral message

The envelope decides who receives the message; headers decide what recipients
see. RFC 2047 encoded words and charsets are decoded to UTF-8. After
decoding, control characters (CR, LF, tab and the like) in the Subject, in
every passed-on header value, in attachment filenames and in content IDs
become spaces (a content ID of nothing else counts as none), so
decoded text can never put a line break into an API field.

Text that is not valid UTF-8 although its charset is absent, `us-ascii` or
`utf-8` (text and HTML bodies, and raw 8-bit header values, display names
included) is repaired, decided per text in one pass: with at least one valid
multi-byte UTF-8 sequence and fewer invalid sequences than such sequences
(a lead byte with the continuation bytes of a cut character counts as one
invalid sequence, any other invalid byte as one; a cut character at the very
end does not count) it is UTF-8 with a defect,
kept, and only the invalid sequences become U+FFFD;
otherwise it is decoded as Windows-1252, as mail clients do. One warning
without content is logged per message and outcome. An address is never
guessed: in `From`, `To`, `Cc` and `Reply-To` the repair applies to display
names only, and a header line that was not valid UTF-8 and whose addr-spec
holds a non-ASCII character after the repair counts as unparseable (`From`:
the From error; a `To`, `Cc` or `Reply-To` line: absent). Bytes Windows-1252 leaves undefined
become U+FFFD and never fail the parse. Valid UTF-8 without a declared charset is unchanged. **(call)**

| Source | `Message` field | Rule |
| --- | --- | --- |
| `From` header | From | Keep display name. Missing, unparseable or more than one address → `550 5.6.0`. MAIL FROM is not used for this |
| `To` header ∩ RCPT TO | To | Header addresses that are also envelope recipients |
| `Cc` header ∩ RCPT TO | Cc | Same |
| RCPT TO not in To/Cc | Bcc | Covers Bcc and envelope-only recipients. Sorted by address, and of recipients differing only in case the byte-smallest spelling is kept, so the request does not depend on the RCPT order (the message hash does not either) |
| `Bcc` and `Resent-Bcc` headers | dropped | Never forwarded |
| `Reply-To` header | ReplyTo | All addresses |
| `Subject` header | Subject | Decoded; may be empty |
| first non-attachment `text/plain` part | Text | Transfer encoding and charset decoded |
| first non-attachment `text/html` part | HTML | Same |
| part with `Content-Disposition: attachment` or a filename | attachment | A multipart part below the top level with that disposition is one attachment (bytes as received, content type with its boundary), not walked into |
| any non-body part with a `Content-ID`, in `multipart/related` or elsewhere | attachment with content ID | Angle brackets stripped. Some mail libraries put inline images into `multipart/mixed` |
| other parts (e.g. `text/calendar` without disposition) | attachment | Warning logged |
| `Date`, `MIME-Version`, `Content-*`, `Received`, `Return-Path` | dropped | Providers generate these |
| everything else | headers | Passed to the backend |

Address comparison between headers and envelope is case-insensitive.
**(call)**

Each `To`, `Cc` and `Reply-To` header line is parsed on its own and the
addresses of all lines are combined, so one line can never change how
another is read. A line that does not parse, and an empty group such as
`undisclosed-recipients:;`, count as absent by themselves; the envelope
still decides delivery. **(call)**

Known limit: the To and Cc a recipient sees contain only addresses that are
in this transaction's envelope. An app that sends one transaction per
recipient with the full list in the headers therefore shows each recipient
only their own address. A list-style message, whose To names an address that
is not in the envelope (for example a list address, with the subscribers
only in RCPT TO), ends up with an empty To: all its recipients count as
hidden, and the backend's rule for hidden recipients applies.

Provider-specific fix-ups (empty `to`, minimum body length, default subject)
belong to the backend, not the core.

### Lettermint backend

- Auth: username `lettermint` (case-insensitive); password matches
  `^lm_[0-9A-Za-z]+$`, the SDK's pattern for project tokens. Team tokens
  (`lm_team_...`) do not match and are not valid for sending. The API decides
  whether the token is valid.
- The API call is made with Lettermint's Go SDK (`Emails.Send`): request
  types, encoding and error types come from the SDK; the mapping from
  `Message`, the idempotency key and the error classes below are the
  bridge's. The SDK binds a token to a client, so the backend creates an SDK
  client per send (`WithSendingToken`, `WithBaseURL`, `WithTimeout`,
  `WithHTTPClient` with the bridge's shared HTTP client). The SDK never
  retries and never follows redirects.
- MIME limits in the core: at most 20 levels of nesting, 1000 entities
  below the top level, multipart containers included, and 10000 header
  fields and 1 MiB (1048576 bytes) of header bytes in the whole message
  (every header line, continuation lines and line endings included; all
  that is derived from headers, such as addresses, tags and forwarded
  headers, is bounded by it), both counted on the stream before the header
  reader allocates for them, and 1000 RFC 2047 encoded words (occurrences
  of `=?` in the field values of every header) counted before anything is
  decoded (more is a malformed message, `550 5.6.0`); at most 10 distinct warnings per message, then one
  note that more were dropped, and a content type in a warning is cut to 100
  characters without control characters.
- Default limits: 50 recipients; 41943040 bytes (40 MiB) of raw DATA.
  **(call)** The API accepts a 50 MB JSON body, counted with attachments in
  base64. Attachments are normally already base64 in the SMTP message, so the
  JSON body is about the size of the raw DATA; 40 MiB leaves headroom for
  JSON escaping. This lets files of about 29 MB through. Lettermint's relay
  itself accepts 50 MB. The JSON encoder must not HTML-escape (`<`, `>`, `&`
  would each grow sixfold and eat the headroom).
- Request: `POST <api base url>/send` with header
  `x-lettermint-token: <token>` and `Idempotency-Key`. Timeout 30s by default. The bridge makes one attempt per
  transaction and has no retry of its own. Go's HTTP transport may replay a
  request that failed on a reused connection before any response arrived,
  and does so for a POST only when it carries an `Idempotency-Key` header;
  that replay is safe and stays on. A request without a key is therefore
  sent at most once. The client does not follow redirects, so the token is
  sent only to the configured URL; a 3xx counts as "any other non-2xx
  status".
- Success: any 2xx. Documented is HTTP 202 with
  `{"message_id": "...", "status": "pending"}`; for a scheduled message the
  status is `scheduled` and `scheduled_at` is added; sandbox projects add
  `sandbox` and `sandbox_result`. If the message ID cannot be read from a
  2xx response, the bridge still replies 250, without an id, and logs a
  warning: the provider has accepted the message.
- Live sending has no per-minute rate limit; 429 with `Retry-After` occurs
  for sandbox projects.

Mapping from `Message` to the JSON body:

| `Message` | API field | Rule |
| --- | --- | --- |
| From | `from` | Display names here and in `to`, `cc`, `reply_to` as UTF-8, never RFC 2047 encoded words: an ASCII name quoted as Go's `net/mail` does, any other name as it is, or as a quoted string (`\` and `"` escaped) when it needs quoting. Control characters in a name become spaces first; a name of only control characters counts as none. To be checked in the smoke test before production use |
| To, Cc, Bcc | `to`, `cc`, `bcc` | The API needs at least one `to`. If To is empty and Cc is not, the first Cc address moves to `to` (it is visible either way). If To and Cc are both empty and there is exactly one recipient, it moves to `to` (nobody else sees it). If To and Cc are both empty and there are several recipients → invalid message, `Message needs a visible To or Cc recipient` (decided by the product owner: a hidden recipient is never made visible to others) |
| ReplyTo | `reply_to` | |
| Subject | `subject` | Required by the API, max 998. Empty → `(no subject)` until the smoke test confirms the API accepts an empty string |
| Text, HTML | `text`, `html` | A body shorter than 3 characters is dropped; if none remains → invalid message, `Message body empty or too short` |
| attachments | `attachments[]` | `filename`, `content` (base64), `content_type`, `content_id`. The API requires `content_id` to match `^[a-zA-Z0-9._@-]+$`; other values are sent as they are and an API rejection surfaces as 550 **(call)** |
| `Message-ID` header | `headers["Message-ID"]` plus `headers["X-LM-Preserve-Message-ID"]="true"` | Only if exactly one valid ID and preserving is enabled |
| `X-Lettermint-Route` | `route` | Else the configured default route, if any |
| `X-LM-Tag` / `X-Tag` | `tag` | `X-LM-Tag` wins |
| `X-LM-Tags` (repeatable) | `tags[]` | `name=value, ...`; malformed → invalid message. The SDK also refuses, before any request, tags outside the API's rules (name 1-32 and value 1-64 characters of letters, digits, `_`, `-`; names not starting with `__lettermint`; unique names; at most 20, or 19 when `tag` is set) → invalid message |
| `X-LM-Metadata-<key>` / `X-Metadata-<key>` | `metadata[key]` | Key case preserved; `X-LM-` wins |
| `X-LM-Scheduled-At` | `scheduled_at` | As-is |
| `X-LM-Override-Track-Opens` / `-Track-Clicks` / `-TLS` | `settings.track_opens` / `track_clicks` / `tls` | Booleans from `true/false/1/0`; TLS `enforced` or `opportunistic` |
| `X-Lettermint-Sandbox-Result` | `sandbox_result` | Passed as-is; the API rejects it for live projects |
| `Idempotency-Key` header | HTTP header `Idempotency-Key` | Valid if 1 to 255 printable ASCII characters without spaces. An invalid key is ignored, as the relay does; the fallback key then applies |
| any other `X-LM-*` or `X-Lettermint-*` header | dropped | The relay removes these before delivery |
| every other header the core passes on (`X-*`, `List-*`, `In-Reply-To`, `References`, `Sender`, `Auto-Submitted`, `Precedence`, ...) | `headers` | Forwarded unchanged, so threading and auto-reply handling keep working **(call)**. The docs name no allowlist; header names must be printable ASCII without a colon. Repeated headers: the API takes one string per name, the builder decides how to join or pick |

All control headers that map to a field are not forwarded in `headers`.

Idempotency key when the app sends none: `sb-` + hex of the message SHA-256
from the core. An app retrying the identical message gets the original result
instead of a duplicate send. This fallback is on by default and can be turned
off with `SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY=false`; then only an
app-supplied `Idempotency-Key` header is used (decided by the product owner).

Known limits of the fallback, to be stated in the README:

- An app that deliberately sends byte-identical messages (no `Date` or
  `Message-ID`) gets a 250 with the earlier message ID and nothing new is
  sent while the provider keeps the key (24 hours, per project). Such apps
  need the switch off or their own key.
- An app that rebuilds the message on retry gets a new key, so its retry
  after a timeout can send twice. "Retry sends exactly one message" holds
  only for apps that resend identical bytes.

API status to error class:

| API result | Class | Reply text |
| --- | --- | --- |
| 401 (bad token, or client IP not on the token's allowlist) | auth rejected | `Lettermint rejected the token` |
| 403 (`FEATURE_NOT_AVAILABLE`) | not permitted | `Not permitted: <api message>`, or `Not permitted` without one |
| 409, `error.details.reason` = `concurrent_idempotent_requests` | duplicate in progress | `Duplicate in progress, retry later` |
| 409, any other reason (same key with different content, or an earlier attempt with unknown outcome) | duplicate refused | `Duplicate refused, an earlier attempt may have been sent: <api message>` |
| 413 | too large | `Message too large for Lettermint` |
| 422 (`VALIDATION_ERROR`, `INVALID_SCHEDULE`, `INVALID_IDEMPOTENCY_KEY`) | invalid message | `<api message>`, or `Message refused as invalid by Lettermint` without one |
| 429 | rate limited | `Rate limited, retry later`; `Retry-After` is logged |
| 5xx | provider unavailable | `Lettermint temporarily unavailable` |
| network / proxy / timeout | unreachable | `Upstream unreachable` |
| any other non-2xx status | provider unavailable | `Lettermint temporarily unavailable` **(call)** |
| error status whose body cannot be read (cut off, timed out) | from the status as above, with an empty API message; 409 stays unreachable (its class needs the body) | as above; the log carries the status |

The 409 rows follow Lettermint's relay, which answers `451 4.7.0` while a
duplicate is still processing and `550 5.7.0` otherwise. This applies to
app-supplied and bridge-generated keys alike (decided by the product owner).
Consequence: when the provider answered 5xx with unknown outcome and the app
retries the identical message, the retry is refused with 550 until the key
expires, although the message may not have been sent. The log line marks
this case, and the README says so.

Error bodies come in two shapes: `{"message": "..."}` (validation errors add
`"errors": {"<field>": ["..."]}`) and
`{"error": {"code", "message", "details"}}`. The backend reads the message
from either, and for validation errors appends the first field error (the first message of
the first field name in sorted order); this
text goes into the SMTP reply only. The 413 body is undocumented.

For a non-2xx response the log line carries the HTTP status, the provider
error code, the 409 reason and the names of the failing fields (at most 20,
sorted, each with the token replaced and capped like the other provider
values). The response
body and the provider message are not logged, since they may quote
addresses, subjects or header values.

## Configuration

Environment variables only, no config file. Core settings use the prefix
`SMTP_BRIDGE_`; backend settings use `SMTP_BRIDGE_<BACKEND>_`. Invalid
configuration fails at startup with a clear message.

| Variable | Default | Purpose |
| --- | --- | --- |
| `SMTP_BRIDGE_BACKEND` | `lettermint` | Provider backend **(call: defaulted, since there is only one)** |
| `SMTP_BRIDGE_LISTEN_SUBMISSION` | `:587` | STARTTLS listener; empty = off |
| `SMTP_BRIDGE_LISTEN_TLS` | off | Implicit TLS listener, e.g. `:465` |
| `SMTP_BRIDGE_LISTEN_PLAIN` | off | Plain listener, local tests only |
| `SMTP_BRIDGE_TLS_CERT_FILE`, `SMTP_BRIDGE_TLS_KEY_FILE` | required unless only the plain listener is on | Server certificate |
| `SMTP_BRIDGE_HOSTNAME` | system hostname | Name in greeting and EHLO |
| `SMTP_BRIDGE_MAX_MESSAGE_BYTES` | backend default | Advertised SIZE limit |
| `SMTP_BRIDGE_MAX_RECIPIENTS` | backend default | RCPT TO limit |
| `SMTP_BRIDGE_MAX_SESSIONS` | `100` | Concurrent SMTP sessions |
| `SMTP_BRIDGE_MAX_CONCURRENT_MESSAGES` | `8` | Message slots: transactions in DATA or in the provider call at the same time; bounds memory |
| `SMTP_BRIDGE_ALLOWED_CIDRS` | all | Client IPs allowed to connect; an IPv4-mapped entry (`::ffff:a.b.c.d`, prefix /96 or longer, shorter is a startup error) counts as its IPv4 form. A set value with no entry (only separators) is a startup error; unset or empty allows all |
| `SMTP_BRIDGE_SHUTDOWN_GRACE` | `60s` | Wait for in-flight sends |
| `SMTP_BRIDGE_CA_BUNDLE` | system roots | Extra CA file for outbound HTTPS (TLS-intercepting proxy) |
| `SMTP_BRIDGE_METRICS_LISTEN` | `:9090` | `/metrics`, `/healthz`, `/readyz` |
| `SMTP_BRIDGE_LOG_LEVEL` | `info` | |
| `HTTPS_PROXY`, `NO_PROXY` | from environment | Honoured by the HTTP client |
| `SMTP_BRIDGE_LETTERMINT_API_URL` | `https://api.lettermint.co/v1` | API base URL; override for tests |
| `SMTP_BRIDGE_LETTERMINT_API_TIMEOUT` | `30s` | Per-request timeout |
| `SMTP_BRIDGE_LETTERMINT_PRESERVE_MESSAGE_ID` | `true` | Forward the app's Message-ID |
| `SMTP_BRIDGE_LETTERMINT_DEFAULT_ROUTE` | empty | Route when the message names none |
| `SMTP_BRIDGE_LETTERMINT_AUTO_IDEMPOTENCY` | `true` | Derive an idempotency key when the app sends none |

## Security, logging, metrics

- Never log, store or echo a credential. Logs use the credential
  fingerprint; metrics carry no per-credential label, because the credential
  is only shape-checked and any client could create unbounded label values.
- A failed AUTH is logged without the attempted username or password (a
  token pasted into the username field is a common mistake).
- The credential lives only in the session and is dropped when the session
  ends.
- No AUTH without TLS (except the plain test listener); no mail without AUTH.
- Container: non-root, read-only filesystem, no shell
  (`gcr.io/distroless/static:nonroot`), static binary (`CGO_ENABLED=0`).
- The default ports 587 and 465 are privileged. A non-root container can
  bind them only where the runtime allows it; the README says so and shows
  how to listen on high ports (for example `:2587`, `:2465`) and map them.

Logging: JSON via `log/slog`, one line per transaction with at least: time,
level, backend, credential fingerprint, client IP, envelope sender domain,
recipient count, message size, result (`sent`, `tempfail`, `permfail` or
`aborted`), SMTP code, enhanced status code, reason, provider status,
provider error code, provider message ID, duration.
The reason says why a transaction failed: the backend's error class name
(`unreachable`, `invalid_message`, ...) or a reason the core decides itself
(`busy`, `read_failed`, `line_too_long`, `too_large`, `malformed`,
`shutdown`, `panic`); it is empty for `sent` and `aborted`. When the provider
is unreachable, the transport error (DNS, proxy, TLS, timeout) is logged once
more at warn level as `cause`, with any credential replaced by `[token]`; it
never goes into a reply. When an error status arrived but its body could not
be read, the same is logged as `provider response unreadable`, with the
status.
Never bodies, subjects, full recipient addresses, provider response bodies or
SMTP reply texts built from them. **(call: the brief's example log line was not
readable; this field list is reconstructed.)**

Metrics (Prometheus):

- `smtp_bridge_sessions_active` (gauge)
- `smtp_bridge_messages_total{result}`, with the results `sent`, `tempfail`,
  `permfail` and `aborted`. `aborted` (SMTP code 0 in the log) is a transfer
  that ended without a reply to forward: RSET or a disconnect during a chunked
  (BDAT) transfer, or the library's own refusal of an oversize later chunk
  (the client got 552 then)
- `smtp_bridge_backend_requests_total{backend, status}`
- `smtp_bridge_backend_request_duration_seconds` (histogram)
- `smtp_bridge_message_size_bytes` (histogram)

Health: `/healthz` = process alive. `/readyz` = all configured listeners are
up and the bridge is not shutting down. The provider is not probed: behind a
proxy its name need not resolve locally, and a provider outage should give
apps a 451, not a refused connection. **(call)**
A listener that stops at runtime (not by shutdown) makes the bridge shut down
the rest as on SIGTERM and exit with a non-zero status, so the orchestrator
restarts it; `/healthz` alone would keep answering 200.

## Testing

Unit tests, table-driven, fixtures in `testdata/*.eml`:

- MIME parsing: plain text; HTML only; multipart/alternative; attachments;
  inline image in `multipart/related` and in `multipart/mixed`; nested mixed
  → related → alternative; RFC 2047 subjects and names; ISO-8859-1 and UTF-8
  bodies; quoted-printable and base64; bare-LF input.
- Recipient logic: To/Cc/Bcc split from the envelope; Bcc header dropped;
  envelope-only recipient becomes Bcc; unparseable To/Cc and empty group;
  To header naming only an address outside the envelope (several recipients
  → refused by the Lettermint backend, one recipient → promoted);
  missing, unparseable and multi-address From.
- Lettermint mapping: every control header mapped and not forwarded;
  malformed `X-LM-Tags` rejected; precedence rules; the `to` rules (Cc
  promoted, single hidden recipient promoted, several hidden recipients
  refused); body length rules; app-supplied, invalid and absent
  `Idempotency-Key`, with the fallback on and off; HTML body not
  HTML-escaped in the JSON.
- Idempotency key: same input → same key; any byte change → new key.
- Error mapping: every row of both tables, including a 3xx that is not
  followed.
- Config parsing and validation.

Integration tests, no real provider calls:

- Start the bridge against an `httptest` server that records requests and
  returns scripted statuses.
- Drive it with a real SMTP client: STARTTLS, AUTH, multiple RCPT, DATA, QUIT.
- Assert JSON body, token header, idempotency header and SMTP replies.
- Send through an HTTP CONNECT proxy to prove `HTTPS_PROXY` works.
- The implicit TLS listener: AUTH and a full send work; a connection over
  the session limit or outside the allowlist is closed.
- Limits and refusals over SMTP: message over the size limit (552), one
  recipient too many (452), MAIL before AUTH, AUTH before TLS, session limit,
  no free message slot (451), client outside the allowlist.
- Graceful shutdown: an in-flight send completes with its real reply, a new
  transaction gets 421, idle connections do not delay the exit.
- Certificate reload after the files change.
- With the log level at debug, send messages on success and error paths
  (the stub's error bodies quote a recipient address and a subject) and
  assert that the captured logs and the `/metrics` output contain neither
  the token, body text, the subject nor a full recipient address.
- A fake backend in tests proves the core works without Lettermint code.

Manual smoke test against a Lettermint sandbox token with `swaks`, documented
in the README. Not part of CI.

Acceptance:

- An app sends by changing only host and port from Lettermint's relay.
- A message of 40 MiB raw DATA (a file of about 29 MB) arrives intact; a
  larger one is refused with 552.
- Bcc recipients receive mail and are invisible to others; a message with
  several recipients and none visible is refused.
- A revoked token produces 535 within one transaction.
- When the provider cannot be reached, the app gets 451 and its retry with
  identical bytes sends exactly one message. When the first attempt was
  accepted but the app missed the reply, the retry gets 250 with the same
  message ID and nothing is sent twice. (A retry after a provider 5xx with
  unknown outcome is refused with 550, see the 409 rows.)
- No token, body, subject or full recipient address appears in logs at any
  level.
- `go test -race ./...` passes; `golangci-lint` is clean.

## Repository, tools, CI

- The repository is <https://github.com/wetransform-os/smtp-bridge>, in the
  wetransform open source organisation. It is meant to be open source, so
  nothing internal (hostnames, IPs, tokens, app names, network setup, names
  of private repositories) goes into code, docs, tests or fixtures. This
  document follows the same rule.
- Go module `github.com/wetransform-os/smtp-bridge`; binary `smtp-bridge`,
  image `wetransform/smtp-bridge`. **(call)**
- License: Apache-2.0, copyright wetransform GmbH. A `LICENSE` file with the
  standard text (license confirmed by the product owner); no per-file
  headers **(call)**. Same as `wetransform-os/code-vm`, the other recent Go
  project there. The dependencies are MIT (go-smtp, go-message, Lettermint SDK) and
  Apache-2.0 (Prometheus client), both compatible.
- Default branch is `master` (decided by the product owner). The workflows
  and `default-branch` inputs use `master`.
- `wetransform-os/code-vm` is the closest existing example (Go, mise preset,
  golangci-lint, managed by `wetransform/github-bootstrap`) and is worth
  reading for the mise and CI setup.
- `mise.toml` pins Go and golangci-lint (latest releases). Tasks: `build`,
  `test` (race detector, JUnit report), `lint`, `dev` (plain listener against
  a local stub), plus the CI entry points below.
- CI uses the wetransform mise-based managed workflows, not the
  Dockerfile-based ones.
  `.wetf-repo.yml` presets: `mise`, `workflows-default`. The `tf-*.yml`
  workflow files are managed by the repository management. Copies are
  committed with the scaffold so that CI runs on the first pull request
  (decided by the product owner): the four that `wetransform-os/code-vm` has
  are copied from there, and `tf-check.yml` and `tf-publish.yml` are written
  to call `mise-check.yml` and `mise-publish.yml` in the same way. Repository
  management may overwrite them later. There is no self-hosted Renovate
  workflow, as in `code-vm`. **(call)**
- Contract of the mise workflows (`wetransform/gha-workflows`, `mise.yml` and
  `mise-*.yml`; the builder reads `mise.yml` at the current release for the
  details):
  - `ci:check` runs lint, tests and build.
  - `ci:publish` exists; with `docker-bake.hcl` present the workflow builds
    and pushes the image itself, so the task does not build it.
  - `docker-bake.hcl` has a `default` target inheriting from an empty
    `docker-metadata-action` target; `IMAGE_NAME` is set without a tag (via
    mise env) so the workflow tags and scans the image.
  - `ci:verify-release` runs the checks; `ci:set-version --version <v>` is a
    no-op, the version comes from the git tag and is injected at build time.
  - `.wetf-ci.yml` lists the JUnit report paths.
- Images go to Docker Hub as `wetransform/smtp-bridge`, as for the other
  wetransform repositories.
- Scope of "done" for the first implementation: `mise run ci:check` passes
  locally and the image builds locally. The managed workflows are verified
  on the first pull request, once the branch is pushed. **(call)**
- `.github/renovate.json5` extends the wetransform shared config
  (`default.json5`, as `code-vm` does).
- Multi-stage `Dockerfile`; exposes 587, 465 and 9090.
- README: purpose, how to run, configuration table, how to add a backend,
  `swaks` example, differences found against the Lettermint docs.

Suggested layout, the builder may adjust:

```
main.go                    wiring, signals
internal/config/           env parsing and validation
internal/bridge/           Backend, Message, Result, error classes
internal/smtpd/            go-smtp server, sessions, limits, reply mapping
internal/mime/             raw message -> Message (pure, fixture-tested)
internal/backend/lettermint/  auth rule, mapping, SDK call, error table
internal/observability/    slog setup, metrics, health endpoints
testdata/                  .eml fixtures
```

## Changes against the brief

- Generic core with a backend seam; Lettermint is one backend.
- Name `smtp-bridge` instead of `lm-bridge`; env prefix `SMTP_BRIDGE_`
  instead of `LMB_`; metrics prefix `smtp_bridge_`; fallback idempotency
  prefix `sb-` instead of `lmb-`.
- Lettermint-specific settings moved under `SMTP_BRIDGE_LETTERMINT_`.
- Size and recipient limits default from the backend.
- mise tasks instead of a Makefile; mise-based managed CI workflows.
- "Empty `to`" promotion, minimum body length and default subject are
  Lettermint backend rules, not core rules.
- A message with several recipients and no visible To or Cc is refused; the
  brief moved the first hidden recipient into `to`, which showed that address
  to the others.
- The API call goes through Lettermint's Go SDK instead of a hand-written
  client; the API URL setting is the base URL.
- No bridge-level retry of the API call; no per-credential metric label; the
  provider's response body is not logged; readiness does not probe the
  provider; a fixed number of message slots bounds memory; certificates also
  reload when the files change.
- From the Lettermint docs: the API limit is 50 MB, not 25 MB, so the default
  size limit is 40 MiB instead of 18 MB; 409 is split into a temporary and a
  permanent case; the sandbox header maps to the `sandbox_result` field; team
  tokens are refused at AUTH; an invalid `Idempotency-Key` header is ignored;
  the success reply uses the relay's wording.
- Headers beyond `X-*` and `List-*` are forwarded.
- A transaction has four results, not three: `aborted` was added for transfers
  that end without a reply to forward (see Metrics).

Known differences from Lettermint's relay, kept on purpose:

- Bare LF is accepted and normalised; the relay rejects it with 451.
- The 51st recipient gets `452 4.5.3`; the relay answers 550.
- AUTH before TLS gets go-smtp's own reply (`523 5.7.10`); the relay answers
  504.
- AUTH only checks the shape of the credential, so a wrong token passes AUTH
  and is refused with 535 at the end of DATA. "Test connection" functions
  that only log in report success for a wrong token.
- A message with several recipients and no visible To or Cc is refused; what
  the relay does with it is not documented. This includes list-style
  messages whose To names only an address outside the envelope.
- `X-Tag`, `X-Metadata-*` and `Idempotency-Key` are not forwarded to the
  recipient; the relay's docs suggest it leaves them in. **(call)**
- The fallback idempotency key; the relay only uses a key the app sends.

## Open questions (do not block the build)

- Whether the API accepts an empty subject (the schema has no minimum length).
- Whether the API strips a `Bcc` header itself (the bridge never sends one).
- Whether the 50 MB limit is decimal or binary, and the 413 body shape.
- Which apps cannot retry on 4xx.
- Where the bridge runs and which CA issues its certificate.
- Whether an egress proxy in front of the bridge intercepts TLS.
- Whether 30s is enough to upload a 40 MiB message through a proxy.

## Sources

Lettermint docs, read 2026-12-17 (`docs.lettermint.co` redirects here):

- <https://lettermint.co/docs/llms.txt> (index)
- <https://lettermint.co/docs/api-reference/sending/openapi.json>
- <https://lettermint.co/docs/guides/send-email-with-smtp.md>
- <https://lettermint.co/docs/platform/emails/idempotency.md>
- <https://lettermint.co/docs/platform/emails/limitations.md>
- <https://lettermint.co/docs/platform/projects-and-routes/api-tokens.md>
- <https://lettermint.co/docs/platform/projects-and-routes/sandbox-mode.md>

Lettermint Go SDK, v3.4.0 read 2026-12-17:
<https://github.com/lettermint/lettermint-go> (`client.go`, `emails.go`,
`errors.go`, `transport.go`, `generated_types.go`).

## Left to the builder

- Exact Go types, package names and internal structure.
- Histogram buckets, log field names, reply wording beyond the codes above.
- How the version is injected into the binary.
- Test helpers and fixture set beyond the cases listed.
