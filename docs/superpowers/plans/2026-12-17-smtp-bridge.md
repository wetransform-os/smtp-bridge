# SMTP Bridge Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `smtp-bridge`, a stateless SMTP submission server that forwards each message through a provider's HTTPS API, with Lettermint as the first backend.

**Architecture:** A provider-neutral core (go-smtp server behind a connection-tracking listener, MIME parsing into a neutral `Message`, logging, metrics) calls a `Backend` selected by configuration. The Lettermint backend checks the credential shape, maps the `Message` to a send request, calls the API through Lettermint's Go SDK and classifies its errors; the core turns error classes into SMTP replies.

**Tech Stack:** Go (latest stable via mise), `github.com/emersion/go-smtp`, `github.com/emersion/go-message`, `github.com/emersion/go-sasl`, `golang.org/x/text` (indirect, charsets), `github.com/prometheus/client_golang`, `github.com/lettermint/lettermint-go/v3` (Lettermint backend only), `log/slog`; golangci-lint and gotestsum via mise; Docker bake; wetransform mise-based managed workflows.

**Spec:** `docs/superpowers/specs/2026-12-17-smtp-bridge-design.md`. Read it before any task. Where this plan and the spec disagree, the spec wins; tell the reviewer.

## Global Constraints

- Go module `github.com/wetransform-os/smtp-bridge`; binary `smtp-bridge`; image `wetransform/smtp-bridge`; default branch `master`.
- Shipped dependencies only: go-smtp, go-message, go-sasl, x/text, Prometheus client, the Lettermint Go SDK (imported only by `internal/backend/lettermint`), stdlib. Ask before adding any other. Test and build tools are free.
- Latest releases of every tool and dependency at execution time (`mise latest <tool>`, `go get <module>@latest`).
- go-smtp is used without a fork. Where it fixes a reply or has no hook, its behaviour wins and the README notes it. The library notes in this plan were checked against go-smtp v0.26.0; check each against the release you pin before relying on it. The SDK notes were checked against lettermint-go v3.4.0; the same rule applies.
- Never set `Debug` on a go-smtp server: it dumps the SMTP dialogue, including AUTH.
- Configuration by environment variables only, prefix `SMTP_BRIDGE_`, backend settings `SMTP_BRIDGE_LETTERMINT_`.
- Never log or expose in metrics: tokens, passwords, attempted usernames, message bodies, subjects, full recipient addresses, provider response bodies, SMTP reply texts built from provider messages.
- Open source repository: no internal hostnames, IPs, tokens, app names, network details or private repository names in code, docs, tests or fixtures. Use `example.org`, `example.com`, `lm_testtoken...`.
- License Apache-2.0, copyright wetransform GmbH, `LICENSE` file only, no per-file headers.
- Conventional Commits, no `Co-authored-by`. Never commit `REVIEW_NOTES.md` or `.claude/`.
- Every task ends with `mise run ci:check` green (available from Task 1).
- TDD: write the failing test, see it fail, implement, see it pass, commit.

## Review Focus

Failure modes the spec implies but does not list as tests. Each is pinned by a test in the task named.

1. The same address given twice in RCPT TO: it is delivered once, counted once for "exactly one recipient" and for the recipient limit check in the backend mapping (Task 3, Task 4).
2. A message with no MIME headers at all (plain RFC 822 text, no `Content-Type`): the body is the text body, not an attachment and not a parse failure (Task 3).
3. An attachment part without a filename: it is sent with a generated name `attachment-<n>` (1-based, in part order), since the API requires `filename` (Task 4).
4. A provider response with a very large or non-JSON body: the client reads at most 1 MiB, never fails on a 2xx because of the body, and classifies a non-2xx by status alone (Task 5).
5. A client that disconnects in the middle of DATA: the message slot is released, nothing is sent to the provider, and the session count drops (Task 8).

## File Structure

```
main.go                               wiring, signals, exit codes
internal/bridge/bridge.go             Backend, Credential, Message, Address, Attachment, Header, Limits, Result
internal/bridge/errors.go             Class, Error, ErrBadCredentials
internal/bridge/hash.go               Fingerprint, HashMessage
internal/config/config.go             Config, Load
internal/mime/parse.go                Parse: raw message + envelope -> *bridge.Message
internal/mime/recipients.go           header/envelope split
internal/backend/lettermint/backend.go    New, Name, Authenticate, Limits, Send
internal/backend/lettermint/mapping.go    buildRequest: Message -> SDK request, idempotency key
internal/backend/lettermint/send.go       SDK call, status and size round-tripper, error classification
internal/backend/registry.go          New(cfg, httpClient) (bridge.Backend, error), NewHTTPClient
internal/testutil/cert.go             test certificate helper (imported by tests only)
internal/devstub/main.go              local stand-in for the provider API, for `mise run dev:stub`
internal/observability/log.go         NewLogger, Transaction
internal/observability/metrics.go     Metrics
internal/observability/health.go      Health, NewHandler
internal/smtpd/listener.go            tracking listener: session limit, allowlist, close-all
internal/smtpd/login.go               SASL LOGIN server mechanism
internal/smtpd/reply.go               class -> SMTP reply, reply text sanitising
internal/smtpd/session.go             go-smtp Backend and Session
internal/smtpd/server.go              Server: listeners, slots, shutdown
internal/smtpd/certs.go               reloading certificate source
internal/e2e/                         end-to-end tests (package e2e_test)
testdata/*.eml                        fixtures
mise.toml, .golangci.yml, .wetf-repo.yml, .wetf-ci.yml, .github/renovate.json5
Dockerfile, docker-bake.hcl, .dockerignore, .gitignore, LICENSE, README.md
```

---

### Task 1: Project scaffold and core types

**Files:**
- Create: `go.mod`, `main.go`, `mise.toml`, `.golangci.yml`, `.gitignore`, `LICENSE`, `README.md`, `.wetf-repo.yml`, `.wetf-ci.yml`, `.github/renovate.json5`
- Create: `.github/workflows/tf-autosquash.yml`, `tf-check.yml`, `tf-conventional-commits.yml`, `tf-publish.yml`, `tf-release.yml`, `tf-scan-for-secrets.yml`
- Create: `internal/bridge/bridge.go`, `internal/bridge/errors.go`, `internal/bridge/hash.go`
- Test: `internal/bridge/hash_test.go`, `internal/bridge/errors_test.go`

**Interfaces:**
- Produces (package `bridge`):

```go
type Address struct{ Name, Addr string }
func (a Address) String() string // `Name <addr>` or `addr` when Name is empty; Name quoted/encoded per net/mail

type Header struct{ Name, Value string }

type Attachment struct {
    Filename, ContentType, ContentID string // ContentID without angle brackets
    Data                             []byte // decoded content
}

type Message struct {
    EnvelopeFrom string
    EnvelopeTo   []string // as given in RCPT TO, in order
    From         Address
    To, Cc, Bcc  []Address
    ReplyTo      []Address
    Subject      string
    Text, HTML   *string // nil when absent
    Attachments  []Attachment
    Headers      []Header // not consumed by the core; order and repeats kept
    Raw          []byte
    Hash         [32]byte // HashMessage(EnvelopeFrom, EnvelopeTo, Raw)
}

type Limits struct {
    MaxRecipients   int
    MaxMessageBytes int64
}

type Credential interface{ Fingerprint() string }
type Result struct {
    MessageID string // "" when the provider accepted but gave no readable id
    Status    int    // provider HTTP status of the accepted request
}

type Backend interface {
    Name() string
    Authenticate(username, password string) (Credential, error) // ErrBadCredentials on mismatch
    Limits() Limits
    Send(ctx context.Context, cred Credential, msg *Message) (Result, error) // error is *Error
}

type Class int
const (
    ClassAuthRejected Class = iota + 1
    ClassNotPermitted
    ClassInvalidMessage
    ClassTooLarge
    ClassDuplicateInProgress
    ClassDuplicateRefused
    ClassRateLimited
    ClassUnavailable
    ClassUnreachable
)
func (c Class) String() string // "auth_rejected", "not_permitted", ... for logs

type Error struct {
    Class      Class
    Text       string   // whole SMTP reply text, goes to the app only
    Status     int      // provider HTTP status, 0 if none
    Code       string   // provider error code, may be empty
    Reason     string   // provider 409 reason, may be empty
    Fields     []string // names of failing fields
    RetryAfter string
}
func (e *Error) Error() string // class and status only, never Text
func Invalid(text string) *Error // ClassInvalidMessage

var ErrBadCredentials = errors.New("bad credentials")

func Fingerprint(secret string) string                       // first 8 hex chars of SHA-256
func HashMessage(from string, rcpts []string, raw []byte) [32]byte
```

- [ ] **Step 1: Tool and repo files.** `mise.toml` with `[tools]` `go`, `golangci-lint`, `gotestsum` (`go:gotest.tools/gotestsum` if no core entry) at their latest versions, and the tasks below. Do not set `IMAGE_NAME` yet: the shared workflow scans an image whenever it is set, and there is none before Task 11.

| Task | Run |
| --- | --- |
| `build` | `go build -o dist/smtp-bridge .` |
| `test` | `gotestsum --junitfile build/test-results/unit.xml -- -race ./...` |
| `lint` | `golangci-lint run` |
| `fmt-check` | `test -z "$(gofmt -l .)"` |
| `dev` | `go run .` with env `SMTP_BRIDGE_LISTEN_SUBMISSION=""`, `SMTP_BRIDGE_LISTEN_PLAIN=":2525"`, `SMTP_BRIDGE_LETTERMINT_API_URL=http://localhost:8025/v1` |
| `dev:stub` | `go run ./internal/devstub` (added in Task 9) |
| `ci:check` | depends `fmt-check`, `lint`, `test`, `build` |
| `ci:publish` | depends `test`, `build` (image is built by the workflow via bake) |
| `ci:verify-release` | depends `fmt-check`, `lint`, `test`, `build` |
| `ci:set-version` | usage `flag "--version <version>"`; echo that the version comes from the release tag |

  `.wetf-repo.yml` presets `mise`, `workflows-default`. `.wetf-ci.yml` with `test.report-paths: [build/test-results/*.xml]`. `.github/renovate.json5` extends `github>wetransform/renovate-config:default.json5` only, as `wetransform-os/code-vm` does (no self-hosted Renovate workflow in the open source organisation). `.golangci.yml` version 2 with the default linters plus `errorlint`, `gosec`, `misspell`, `revive`. `.gitignore`: `dist/`, `build/`, `REVIEW_NOTES.md`, `.claude/`. `LICENSE`: Apache-2.0 standard text, `Copyright 2026 wetransform GmbH` in the appendix notice. `README.md`: title and one paragraph (finished in Task 11).

- [ ] **Step 1b: Copies of the managed workflows**, so CI runs on the first pull request. Repository management will later overwrite them; keep the `# PLEASE NOTE: Managed workflow - do not change manually` header and change nothing beyond what is listed here. Fetch with `gh api repos/wetransform-os/code-vm/contents/.github/workflows/<file> -H "Accept: application/vnd.github.raw"`.

| File in `.github/workflows/` | Source | Content |
| --- | --- | --- |
| `tf-autosquash.yml` | code-vm | verbatim copy |
| `tf-conventional-commits.yml` | code-vm | verbatim copy |
| `tf-scan-for-secrets.yml` | code-vm | verbatim copy |
| `tf-release.yml` | code-vm | verbatim copy (calls `mise-release.yml`, owner guard `wetransform-os`) |
| `tf-check.yml` | written here, code-vm has none | below |
| `tf-publish.yml` | written here, code-vm has none | below |

  Pin `wetransform/gha-workflows` in `tf-check.yml` and `tf-publish.yml` to the same commit and version comment that the copied `tf-release.yml` uses (at the time of planning `9b8749509fa0a3ddfbaffa46aa7d73db7a446519 # v4.10.0`). Secrets are passed by name, not with `inherit`, because the calling repository is in another organisation than the workflows.

```yaml
---
#
# PLEASE NOTE: Managed workflow - do not change manually
#
name: Check

on:
  pull_request:
    branches:
      - master

jobs:
  check:
    uses: wetransform/gha-workflows/.github/workflows/mise-check.yml@<sha> # <version>
    secrets:
      GH_PAT: ${{ secrets.GH_PAT }}
      DOCKER_HUB_USERNAME: ${{ secrets.DOCKER_HUB_USERNAME }}
      DOCKER_HUB_PASSWORD: ${{ secrets.DOCKER_HUB_PASSWORD }}
```

```yaml
---
#
# PLEASE NOTE: Managed workflow - do not change manually
#
name: Publish

on:
  push:
    branches:
      - master
    tags:
      - 'v*'
  workflow_dispatch:
    inputs:
      version:
        description: 'Version to publish (optional, otherwise uses default branch)'
        required: false
        default: ''

concurrency:
  # only run one publishing at a time to avoid conflicts
  group: publish-${{ github.ref }}

jobs:
  publish:
    # Only on main repository (don't publish on forks)
    if: github.repository_owner == 'wetransform-os'

    uses: wetransform/gha-workflows/.github/workflows/mise-publish.yml@<sha> # <version>
    with:
      default-branch: master
    secrets:
      GH_PAT: ${{ secrets.GH_PAT }}
      DOCKER_HUB_USERNAME: ${{ secrets.DOCKER_HUB_USERNAME }}
      DOCKER_HUB_PASSWORD: ${{ secrets.DOCKER_HUB_PASSWORD }}
      SLACK_NOTIFICATIONS_BOT_TOKEN: ${{ secrets.SLACK_NOTIFICATIONS_BOT_TOKEN }}
```

  Consequences to keep in mind: the check workflow builds the image with bake and scans it once `docker-bake.hcl` exists and `IMAGE_NAME` is set (both in Task 11); before that it only runs `ci:check` and the repository scan. The commit-convention check rejects `fixup!` commits, so the branch is autosquashed before the pull request is opened (Task 11, Step 7). No `tf-renovate.yml`: it needs secrets of the private organisation.

- [ ] **Step 2: Write failing tests** in `internal/bridge`:

```go
func TestFingerprint(t *testing.T) {
    if got := Fingerprint("lm_abc"); len(got) != 8 { t.Fatalf("len %d", len(got)) }
    if Fingerprint("lm_abc") != Fingerprint("lm_abc") || Fingerprint("lm_abc") == Fingerprint("lm_abd") { t.Fatal("not a stable distinct hash") }
}

func TestHashMessage(t *testing.T) {
    base := HashMessage("a@example.org", []string{"x@example.org", "y@example.org"}, []byte("body"))
    // recipient order does not matter
    if base != HashMessage("a@example.org", []string{"y@example.org", "x@example.org"}, []byte("body")) { t.Fatal("order") }
    // any change gives a new hash; field boundaries are unambiguous
    for _, other := range [][32]byte{
        HashMessage("b@example.org", []string{"x@example.org", "y@example.org"}, []byte("body")),
        HashMessage("a@example.org", []string{"x@example.org"}, []byte("body")),
        HashMessage("a@example.org", []string{"x@example.org", "y@example.org"}, []byte("bodY")),
        HashMessage("a@example.orgx@example.org", []string{"y@example.org"}, []byte("body")),
    } { if other == base { t.Fatal("collision") } }
}

func TestErrorStringHasNoText(t *testing.T) {
    e := &Error{Class: ClassInvalidMessage, Text: "secret@example.org bad", Status: 422}
    if strings.Contains(e.Error(), "secret@") { t.Fatal("Error() leaks Text") }
}

func TestAddressString(t *testing.T) // "a@example.org"; `Jane Doe <a@example.org>`; non-ASCII name is RFC 2047 encoded
```

- [ ] **Step 3: Run** `go test ./internal/bridge/` and see it fail to compile.
- [ ] **Step 4: Implement** the three files. `HashMessage` writes length-prefixed fields into SHA-256 (sender, count, sorted recipients, raw). `main.go` prints `smtp-bridge <version>` from `var version = "dev"` and exits 0 for now.
- [ ] **Step 5: Run** `mise trust`, `mise install`, then `mise run ci:check`. Expected: all green, `build/test-results/unit.xml` exists.
- [ ] **Step 6: Commit** `build: scaffold project, tools and core types`.

---

### Task 2: Configuration

**Files:**
- Create: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:

```go
type Config struct {
    Backend           string         // SMTP_BRIDGE_BACKEND, default "lettermint"
    ListenSubmission  string         // default ":587"; "" = off
    ListenTLS         string         // default ""
    ListenPlain       string         // default ""
    TLSCertFile       string
    TLSKeyFile        string
    Hostname          string         // default os.Hostname()
    MaxMessageBytes   int64          // 0 = backend default
    MaxRecipients     int            // 0 = backend default
    MaxSessions       int            // default 100
    MaxConcurrentMessages int        // default 8
    AllowedCIDRs      []netip.Prefix // empty = all
    ShutdownGrace     time.Duration  // default 60s
    CABundle          string
    MetricsListen     string         // default ":9090"
    LogLevel          slog.Level     // default info
    Lettermint        LettermintConfig
}
type LettermintConfig struct {
    APIURL            string        // API base URL, default "https://api.lettermint.co/v1"
    APITimeout        time.Duration // default 30s
    PreserveMessageID bool          // default true
    DefaultRoute      string
    AutoIdempotency   bool          // default true
}
func Load(getenv func(string) string, lookup func(string) (string, bool)) (*Config, error)
```

  Variable names are exactly those in the spec's configuration table. `lookup` distinguishes "unset" (default applies) from "set to empty" (listener off).

- [ ] **Step 1: Write failing table tests** `TestLoadDefaults`, `TestLoadOverrides`, `TestLoadErrors`. Assertions to include:
  - no variables set but cert and key: defaults as above, `ListenSubmission == ":587"`.
  - `SMTP_BRIDGE_LISTEN_SUBMISSION=""` set and `SMTP_BRIDGE_LISTEN_PLAIN=":2525"`: valid without cert and key.
  - errors, each naming the variable: all three listeners off; TLS or submission listener on without cert or key; unparseable duration, integer, bool or CIDR; `MaxSessions`, `MaxConcurrentMessages` < 1; negative limits; `APITimeout` not positive (the SDK refuses it on every send); unknown log level; `APIURL` not an absolute http(s) URL, or with credentials, a query string or a fragment (the SDK refuses those).
  - `SMTP_BRIDGE_ALLOWED_CIDRS="10.0.0.0/8, 192.0.2.1"` gives two prefixes (a bare IP is a /32 or /128).
  - bools accept `true/false/1/0`.
- [ ] **Step 2: Run** `go test ./internal/config/`; fails to compile.
- [ ] **Step 3: Implement** `Load`. Collect all errors with `errors.Join` so one start-up shows every problem.
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: load configuration from environment variables`.

---

### Task 3: MIME parsing into the neutral message

**Files:**
- Create: `internal/mime/parse.go`, `internal/mime/recipients.go`
- Create fixtures: `testdata/*.eml` (one per case below; CRLF line endings unless the case says otherwise)
- Test: `internal/mime/parse_test.go`, `internal/mime/recipients_test.go`

**Interfaces:**
- Consumes: `bridge.Message`, `bridge.Address`, `bridge.Attachment`, `bridge.Header`, `bridge.Invalid`, `bridge.HashMessage`.
- Produces:

```go
// Parse never touches the network. Errors are *bridge.Error with ClassInvalidMessage.
func Parse(envelopeFrom string, envelopeTo []string, raw []byte) (*bridge.Message, error)
// Warnings for parts treated as attachments without a disposition are returned for logging.
func ParseWithWarnings(envelopeFrom string, envelopeTo []string, raw []byte) (*bridge.Message, []string, error)
```

  Rules are the spec's table "Core: MIME to neutral message" and the two paragraphs after it. Decisions the table leaves open:
  - Dropped by the core (not in `Headers`): `From`, `To`, `Cc`, `Bcc`, `Reply-To`, `Subject`, `Date`, `MIME-Version`, every `Content-*`, `Received`, `Return-Path`. Everything else goes to `Headers` with decoded values.
  - Envelope recipients are de-duplicated case-insensitively before the split, keeping first occurrence (Review Focus 1). `EnvelopeTo` keeps the original list.
  - A message with no `Content-Type` is `text/plain; charset=us-ascii` (Review Focus 2).
  - Unknown charset or undecodable transfer encoding → `bridge.Invalid("Malformed message")`. A missing or unparseable `From`, or more than one From address → `bridge.Invalid("Message needs exactly one From address")`.
  - Bare LF in `raw` is normalised to CRLF before parsing; `Raw` and `Hash` use the bytes as given.
  - An empty text or HTML part gives a pointer to `""`, not nil; length rules are the backend's.

- [ ] **Step 1: Write failing tests.** `TestParse` is table-driven over fixtures; each row names the fixture, the envelope and the expected fields. Rows:

| Fixture | Asserts |
| --- | --- |
| `plain.eml` | Text set, HTML nil, no attachments |
| `no-mime-headers.eml` | Text is the body, no attachments |
| `html-only.eml` | HTML set, Text nil |
| `alternative.eml` | both set |
| `attachment.eml` | one attachment: filename, content type, decoded bytes equal the original |
| `inline-related.eml` | attachment with `ContentID == "logo@example.org"` (no brackets) |
| `inline-mixed.eml` | same, part sits in `multipart/mixed` |
| `nested.eml` (mixed → related → alternative) | Text, HTML, one inline, one attachment |
| `rfc2047.eml` | Subject `Grüße aus Köln`, From name decoded |
| `latin1-qp.eml`, `utf8-base64.eml` | Text decoded to the same UTF-8 string |
| `calendar.eml` (`text/calendar`, no disposition) | attachment, one warning |
| `bare-lf.eml` (LF only) | parses like `plain.eml`; `Hash` differs from the CRLF version |
| `headers.eml` | `Headers` holds `X-Priority`, `List-Unsubscribe`, `In-Reply-To`, `References`, `Message-ID`, `X-LM-Tag`, two `X-LM-Tags` in order; holds none of the dropped names |
| `no-from.eml`, `two-from.eml`, `bad-from.eml` | `*bridge.Error`, `ClassInvalidMessage` |
| `unknown-charset.eml` | `ClassInvalidMessage`, text `Malformed message` |

  `TestSplitRecipients` (in `recipients_test.go`), header values and envelope given inline:

| Case | To | Cc | Bcc |
| --- | --- | --- | --- |
| To a,b; Cc c; envelope a,b,c,d | a,b | c | d |
| header address in different case than envelope | matched | | |
| To a; envelope a,a | a | | (none) |
| `Bcc: d` header, envelope a,d | a | | d; no Bcc header in `Headers` |
| `To: undisclosed-recipients:;`, envelope a,b | | | a,b |
| unparseable To, envelope a | | | a |
| To list@example.org, envelope a,b | | | a,b |
| To a,b; envelope a only | a | | |

- [ ] **Step 2: Run** `go test ./internal/mime/`; fails to compile.
- [ ] **Step 3: Implement** with `go-message/mail` (`mail.CreateReader`) and a blank import of `go-message/charset`. Walk parts recursively; classify a part as body (first `text/plain`, first `text/html` without attachment disposition and without filename), else attachment.
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: parse MIME messages into the neutral message`.

---

### Task 4: Lettermint request mapping

**Files:**
- Create: `internal/backend/lettermint/mapping.go`
- Test: `internal/backend/lettermint/mapping_test.go`

**Interfaces:**
- Consumes: `bridge.Message`, `bridge.Invalid`, `config.LettermintConfig`; the Lettermint Go SDK, added here with `go get github.com/lettermint/lettermint-go/v3@latest` and imported as `lm` (its package name `lettermint` equals ours).
- Produces (unexported, same package as Task 5):

```go
// buildRequest returns the SDK request and the Idempotency-Key value ("" = send none).
func buildRequest(cfg config.LettermintConfig, msg *bridge.Message) (req lm.SendMailRequest, idempotencyKey string, err error)
```

  The request type is the SDK's `lm.SendMailRequest` (with `lm.MessageAttachmentInput`, `lm.MessageTagInput`, `lm.SendMailRequestSettings`, `lm.Value`, `lm.Ptr`); do not define an own struct. Rules are the spec's table "Mapping from `Message` to the JSON body" and the idempotency paragraphs. Read the SDK's `generated_types.go` for the exact field types; note any difference from the spec in the README list (Task 11). Decisions:
  - Absent optional values stay absent (zero `Nullable`, nil pointer, nil slice or map), never explicit null.
  - The `to` rules count distinct recipients across To, Cc, Bcc (Review Focus 1).
  - Attachment without filename → `attachment-<n>` (Review Focus 3).
  - Repeated forwarded headers of the same name are joined with `, ` in order. **(plan call)**
  - Header names compare case-insensitively; forwarded names keep their original spelling.
  - Fallback key: `"sb-" + hex(msg.Hash)` (67 characters).
  - Error texts: `Message needs a visible To or Cc recipient`, `Message body empty or too short`, `Invalid X-LM-Tags header`, `Invalid X-LM-Override-<name> header`.

- [ ] **Step 1: Write failing table tests** `TestBuildRequest`, each row a `bridge.Message` literal and assertions on the JSON object obtained by `json.Marshal` of the returned request (so absent fields are checked as absent keys). Rows to include:
  - To a, Cc b, Bcc c → `to:[a] cc:[b] bcc:[c]`; `from` keeps the display name.
  - To empty, Cc b,c → `to:[b] cc:[c]`.
  - To and Cc empty, Bcc d only → `to:[d]`, no `bcc`.
  - To and Cc empty, Bcc d,e → error `ClassInvalidMessage`, text `Message needs a visible To or Cc recipient`.
  - Subject empty → `"(no subject)"`.
  - Text `"ok"` (2 chars) with HTML present → no `text`; Text `"ok"` alone → error `Message body empty or too short`.
  - attachment with ContentID → `content_id` set, `content` is base64 of Data; attachment without filename → `attachment-1`.
  - `Message-ID: <id@example.org>` with preserve on → `headers["Message-ID"]` and `headers["X-LM-Preserve-Message-ID"] == "true"`; preserve off → neither; two Message-ID headers → neither.
  - `X-Lettermint-Route` → `route`, not in `headers`; absent with `DefaultRoute: "broadcast"` → `route: "broadcast"`.
  - `X-LM-Tag` and `X-Tag` both set → `tag` is the `X-LM-Tag` value; neither in `headers`.
  - two `X-LM-Tags` headers `a=b, c=d` and `e=f` → three `tags`; `X-LM-Tags: nope` → error.
  - `X-LM-Metadata-OrderId: 7` and `X-Metadata-OrderId: 8` → `metadata.OrderId == "7"`.
  - `X-LM-Scheduled-At`, the three override headers (`true/false/1/0`, `enforced/opportunistic`; `maybe` → error), `X-Lettermint-Sandbox-Result` → `sandbox_result`.
  - an unknown `X-LM-Foo` → dropped; `X-Priority`, `List-Unsubscribe`, `In-Reply-To`, `References` → in `headers`.
  - a plain message with no optional parts marshals to exactly the keys `from`, `to`, `subject`, `text`.
  - idempotency: app header `Idempotency-Key: abc` → key `abc`, not in `headers`; header with a space → ignored, fallback key; no header, auto on → `sb-…` 67 chars, same message twice gives the same key; no header, auto off → `""`.
- [ ] **Step 2: Run** `go test ./internal/backend/lettermint/`; fails to compile.
- [ ] **Step 3: Implement** `mapping.go`.
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: map messages to the Lettermint send request`.

---

### Task 5: Lettermint backend on the SDK

**Files:**
- Create: `internal/backend/lettermint/backend.go`, `internal/backend/lettermint/send.go`, `internal/backend/registry.go`
- Test: `internal/backend/lettermint/backend_test.go`, `internal/backend/lettermint/send_test.go`, `internal/backend/registry_test.go`

**Interfaces:**
- Consumes: `buildRequest` (Task 4), `bridge.*`, `config.Config`, the SDK (`lm.New`, `lm.WithSendingToken`, `lm.WithBaseURL`, `lm.WithTimeout`, `lm.WithHTTPClient`, `Client.Emails.Send`, `lm.WithIdempotencyKey`, and the error types in the SDK's `errors.go`).
- Produces:

```go
// package lettermint
func New(cfg config.LettermintConfig, httpClient *http.Client) *Backend // implements bridge.Backend
// Limits: MaxRecipients 50, MaxMessageBytes 41943040

// package backend
func New(cfg *config.Config, httpClient *http.Client) (bridge.Backend, error) // unknown cfg.Backend -> error naming it

type ClientOption func(*http.Transport)
func WithProxy(proxy func(*http.Request) (*url.URL, error)) ClientOption // tests; default http.ProxyFromEnvironment
func NewHTTPClient(cfg *config.Config, opts ...ClientOption) (*http.Client, error)
// proxy from environment, extra roots from cfg.CABundle, no redirects
// (CheckRedirect returns http.ErrUseLastResponse), no client-level retry.
```

  Rules: the spec's "Lettermint backend" bullets and the table "API status to error class" with its reply texts. Decisions:
  - `Authenticate`: username equals `lettermint` case-insensitively; password matches `^lm_[0-9A-Za-z]+$`; otherwise `bridge.ErrBadCredentials`. The credential type is unexported and holds the token.
  - `Send` builds an SDK client per call: `lm.New(lm.WithSendingToken(token), lm.WithBaseURL(cfg.APIURL), lm.WithTimeout(cfg.APITimeout), lm.WithHTTPClient(b.httpClient))`, then `client.Emails.Send(ctx, req)` with `lm.WithIdempotencyKey(key)` only when the key is not empty. The SDK copies the HTTP client struct and shares its transport, so connections are reused across sends.
  - `lettermint.New` makes a shallow copy of the given client (never changing the caller's; a nil `Transport` means `http.DefaultTransport`) and wraps the copy's transport once in an unexported `http.RoundTripper` that (a) stores the response status in a holder taken from the request context, and (b) limits the response body to 1 MiB with `io.LimitReader` (Review Focus 4). `Send` puts a new holder into the context before each call. This is how `Result.Status` is known on success, since the SDK does not return it.
  - Success: the SDK returns a response → `Result{MessageID, Status}`. Any SDK error while the holder shows a 2xx status is also success, with an empty `MessageID`: the provider has accepted the message. This covers an `*lm.UnexpectedResponseError` (empty, non-JSON or cut-off body) and a body that could not be read to the end (connection closed or timeout after the headers). Check the holder before classifying the error.
  - A mapping error from `buildRequest` is returned before any request, with `Status` 0. An `*lm.ClientValidationError` (the SDK's own tag and attachment checks) → `ClassInvalidMessage` with its `Message`, `Status` 0.
  - SDK error → `bridge.Error` (use `errors.As`; the typed errors unwrap to `*lm.APIError`):

| SDK error | Class and fields |
| --- | --- |
| `*lm.AuthenticationError` | auth rejected |
| `*lm.PermissionError` | not permitted |
| `*lm.ConflictError` | `Reason` from `Details` (a decoded JSON object, key `reason`); `concurrent_idempotent_requests` → duplicate in progress, else duplicate refused |
| `*lm.ValidationError` | invalid message; `Fields` = sorted keys of `Errors`; the first message of the first key in sorted order is appended to the message |
| `*lm.RateLimitError` | rate limited; `RetryAfter` = seconds as a decimal string, `""` when nil |
| `*lm.ServerError` | provider unavailable |
| other `*lm.APIError` | status 413 → too large; else provider unavailable |
| `*lm.RedirectError` | provider unavailable, `Status` from the error |
| `*lm.UnexpectedResponseError`, status not 2xx | classified by `Status` with the same table, with `http.StatusText(Status)` as the API message |
| `*lm.TimeoutError`, `*lm.ConnectionError`, context errors | unreachable, text `Upstream unreachable` |
| `*lm.ConfigError`, anything else | provider unavailable |

    `Status` and `Code` come from the `*lm.APIError`; `<api message>` is its `Message`. Of an SDK error, only `APIError.Message`, the first field message of a `ValidationError` and a `ClientValidationError`'s `Message` may go into `Text`; `APIError.Body`, `BodyExcerpt` and `err.Error()` go nowhere.

- [ ] **Step 1: Write failing tests.**
  - `TestAuthenticate`: ok for `("lettermint","lm_abcDEF123")` and `("LetterMint", …)`; `ErrBadCredentials` for wrong user, `"abc"`, `"lm_"`, `"lm_team_abc"`, `"lm_abc-def"`, `"lm_a b"`. Fingerprint equals `bridge.Fingerprint(token)`.
  - `TestSendSuccess` against `httptest.Server` (base URL `server.URL + "/v1"`): request is `POST /v1/send`, `Content-Type: application/json`, an HTML body `<b>&</b>` appears unescaped in the received bytes, header `x-lettermint-token` equals the token, `Idempotency-Key` present; `202 {"message_id":"m1","status":"pending"}` → `MessageID == "m1"`, `Status == 202`. Also `200 {}` → success, empty id, `Status == 200`; `202` with body `not json` → success, empty id; `202` with a body that ends early (the handler sets `Content-Length: 100`, writes a few bytes and returns, so the client's read fails with an unexpected EOF) → success, empty id, `Status == 202`; `202` with a 5 MiB body → success, and a counting `http.RoundTripper` wrapper in the test (it wraps the response body) shows at most 1 MiB plus one read buffer was read.
  - `TestSendErrors`, one row per line of the spec's error table, asserting `Class`, exact `Text`, `Status`, and where given `Code`/`Reason`/`Fields`/`RetryAfter`:
    - 401 → auth rejected, `Lettermint rejected the token`
    - 403 `{"error":{"code":"FEATURE_NOT_AVAILABLE","message":"Sandbox not available"}}` → not permitted, `Not permitted: Sandbox not available`
    - 409 reason `concurrent_idempotent_requests` → duplicate in progress, `Duplicate in progress, retry later`
    - 409 reason `invalid_idempotent_request` → duplicate refused, text starts `Duplicate refused, an earlier attempt may have been sent: `
    - 413 → too large, `Message too large for Lettermint`; the same for a 413 with an HTML body
    - 422 `{"message":"The to field is invalid.","errors":{"to.0":["bad@ is not valid"],"cc.0":["also bad"]}}` → invalid message, text contains the message and `also bad` (first key in sorted order) on every run, `Fields == ["cc.0","to.0"]`
    - 403 with an HTML body → not permitted, `Not permitted: Forbidden`
    - 429 with `Retry-After: 30` → rate limited, `RetryAfter == "30"`
    - 500, 503 → unavailable, `Lettermint temporarily unavailable`
    - 302 with `Location` to a second test server → unavailable; the second server receives no request
    - 418 → unavailable
    - 502 with an HTML body (a proxy error page) → unavailable; 401 with an HTML body → auth rejected
    - a message whose `X-LM-Tags` name has 40 characters → invalid message, and the server receives no request
    - server closed before the request → unreachable; handler sleeping past a 50ms timeout → unreachable
  - `TestSendOneAttempt`: the handler counts requests and hijacks and closes the first connection after reading the request; with no idempotency key (auto off) the count stays 1 and the result is unreachable.
  - `TestErrorTextHasNoToken`: for every error row, `Text` and `Error()` do not contain the token.
  - `TestConnectionReuse`: two sends with different tokens against one `httptest.Server` use one TCP connection (count with the server's `ConnState` hook).
  - `TestRegistry`: `backend.New(cfg, http.DefaultClient)` with `lettermint` → backend with name `lettermint`; `nope` → error containing `nope`.
  - `TestHTTPClientCABundle`: a TLS test server with a private CA is reachable only when its CA file is in `CABundle`.
  - `TestHTTPClientProxyDefault`: without options the transport's `Proxy` is `http.ProxyFromEnvironment` (compare with `reflect.ValueOf(...).Pointer()`); with `WithProxy(f)` it is `f`.
- [ ] **Step 2: Run** the package tests; fail to compile.
- [ ] **Step 3: Implement** the three files.
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: add the Lettermint backend on the Lettermint SDK`.

---

### Task 6: Logging, metrics and health

**Files:**
- Create: `internal/observability/log.go`, `internal/observability/metrics.go`, `internal/observability/health.go`
- Test: `internal/observability/observability_test.go`

**Interfaces:**
- Produces:

```go
func NewLogger(w io.Writer, level slog.Level) *slog.Logger // JSON handler

type Transaction struct {
    Backend, CredentialFP, ClientIP, SenderDomain string
    Recipients                                    int
    SizeBytes                                     int64
    Result                                        string // "sent" | "tempfail" | "permfail"
    SMTPCode                                      int
    ProviderStatus                                int
    ProviderCode, ProviderReason                  string
    ProviderFields                                []string
    RetryAfter, MessageID                         string
    Duration                                      time.Duration
}
func LogTransaction(l *slog.Logger, t Transaction) // one line, message "transaction"; level info for sent, warn otherwise

type Metrics struct{ /* unexported collectors */ }
func NewMetrics(reg prometheus.Registerer) *Metrics
func (m *Metrics) SessionOpened()
func (m *Metrics) SessionClosed()
func (m *Metrics) Message(result string, sizeBytes int64) // smtp_bridge_messages_total{result}, smtp_bridge_message_size_bytes
func (m *Metrics) BackendRequest(backend string, status int, d time.Duration) // status label: HTTP status, or "error" for 0 (no response)

type Health struct{ /* atomic flags */ }
func (h *Health) SetReady(ready bool)
func NewHandler(h *Health, gatherer prometheus.Gatherer) http.Handler // /metrics, /healthz (always 200), /readyz (200 or 503)
```

  Metric names are those in the spec's metrics list; no label carries a credential.

- [ ] **Step 1: Write failing tests:** `TestLogTransactionFields` (decode the JSON line; all fields present under stable keys; there is no key for subject, addresses or reply text in the struct at all); `TestMetrics` (after calls, gather and assert the five metric families and the `result` and `status` label values); `TestHealthEndpoints` (`/healthz` 200; `/readyz` 503 before `SetReady(true)`, 200 after, 503 again after `SetReady(false)`).
- [ ] **Step 2: Run** `go test ./internal/observability/`; fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: add logging, metrics and health endpoints`.

---

### Task 7: Tracking listener and certificate source

**Files:**
- Create: `internal/smtpd/listener.go`, `internal/smtpd/certs.go`
- Create: `internal/testutil/cert.go` (imported by tests only)
- Test: `internal/smtpd/listener_test.go`, `internal/smtpd/certs_test.go`

**Interfaces:**
- Produces:

```go
type Tracker struct{ /* mutex, set of open conns, limit, allowlist */ }
func NewTracker(maxSessions int, allowed []netip.Prefix, onOpen, onClose func()) *Tracker

// Wrap returns a listener whose Accept never returns a refused connection.
// replyOnRefuse: write the refusal line before closing (submission and plain listeners);
// false: close silently (listener that will be wrapped by tls.NewListener).
func (t *Tracker) Wrap(l net.Listener, replyOnRefuse bool) net.Listener
func (t *Tracker) Open() int // currently tracked connections
func (t *Tracker) CloseAll() // closes every tracked connection

type CertSource struct{ /* files, cached cert, mtimes */ }
func NewCertSource(certFile, keyFile string, log *slog.Logger) (*CertSource, error) // fails if the pair cannot be loaded
func (c *CertSource) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) // reloads when either mtime changed; keeps the old pair and logs an error if the reload fails
func (c *CertSource) Reload() error // for SIGHUP

// package testutil
// NewCert writes a fresh self-signed pair for 127.0.0.1 and localhost to t.TempDir().
func NewCert(t testing.TB) (certFile, keyFile string, pool *x509.CertPool)
```

  Refusal lines, written with a 2-second write deadline, then close: `421 4.7.0 Too many connections\r\n` and `554 5.7.1 Access denied\r\n`. The allowlist is checked before the session limit; refused connections do not count toward the limit. **(plan call)** The accepted `net.Conn` is a thin wrapper that removes itself from the tracker and calls `onClose` exactly once on `Close`.

- [ ] **Step 1: Write failing tests** using `net.Listen("tcp", "127.0.0.1:0")`:
  - `TestSessionLimit`: limit 1, `replyOnRefuse` true; second dial reads `421 4.7.0 Too many connections`, then EOF; after closing the first, a third dial is accepted; `Open()` follows.
  - `TestAllowlist`: prefix `192.0.2.0/24` (loopback not allowed) → dial reads `554 5.7.1 Access denied`; with `127.0.0.0/8` → accepted.
  - `TestSilentRefuse`: `replyOnRefuse` false → refused dial reads EOF with zero bytes.
  - `TestTLSOverTracker`: `tls.NewListener(tracker.Wrap(l, false), cfg)`; the accepted conn is a `*tls.Conn` (type assertion in the test) and a TLS client handshake succeeds.
  - `TestCloseAll`: two accepted conns; after `CloseAll()` both clients read EOF and `Open() == 0`; `onClose` ran twice.
  - `TestCertReloadOnChange`: write pair A, handshake sees A's serial; overwrite with pair B and bump mtime; next handshake sees B. `TestCertReloadFailureKeepsOld`: overwrite the key with garbage → handshake still sees A, one error logged.
- [ ] **Step 2: Run** `go test ./internal/smtpd/`; fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** tests with `-race`; pass. `mise run ci:check`.
- [ ] **Step 5: Commit** `feat: add connection tracking listener and certificate reload`.

---

### Task 8: SMTP server, sessions and replies

**Files:**
- Create: `internal/smtpd/login.go`, `internal/smtpd/reply.go`, `internal/smtpd/session.go`, `internal/smtpd/server.go`
- Test: `internal/smtpd/reply_test.go`, `internal/smtpd/server_test.go`, `internal/smtpd/fake_test.go` (a `fakeBackend` implementing `bridge.Backend`: accepts user `u` / password `p`, records messages, returns a scripted result or error, can block on a channel)

**Interfaces:**
- Consumes: `Tracker`, `CertSource`, `testutil.NewCert` (Task 7); `mime.ParseWithWarnings` (Task 3); `bridge.*`; `observability.Metrics`, `LogTransaction`, `Health` (Task 6); `config.Config`.
- Produces:

```go
type Server struct{ /* ... */ }
func New(cfg *config.Config, be bridge.Backend, log *slog.Logger, m *observability.Metrics, h *observability.Health) (*Server, error)
func (s *Server) Start() error                    // opens the configured listeners, sets health ready; returns bind errors
func (s *Server) Addrs() (submission, tlsAddr, plain net.Addr) // nil when off; for tests
func (s *Server) ReloadCertificate() error
func (s *Server) Shutdown(ctx context.Context) error // spec's graceful shutdown; ctx is the grace period

func replyFor(err error) *smtp.SMTPError          // *bridge.Error -> code, enhanced code, sanitised text
func sanitizeReplyText(s string) string           // one line, printable ASCII, max 200 chars
```

  Reply codes per class are the spec's table "The backend seam". Other replies and their exact texts are in the spec's "Core: SMTP behaviour". Decisions and library notes (verify each against the pinned go-smtp release; where the library differs, the library wins and Task 11 notes it in the README):
  - Up to three `smtp.Server` values share one go-smtp `Backend`: submission (`TLSConfig` set, STARTTLS), implicit TLS (served on `tls.NewListener(tracker.Wrap(l, false), tlsConfig)`), plain (`AllowInsecureAuth: true`, no `TLSConfig`, a warning logged at start). `tls.Config` uses `GetCertificate` from `CertSource` and `MinVersion: tls.VersionTLS12`.
  - Server settings: `Domain` = hostname, `MaxMessageBytes` and `MaxRecipients` = config value or backend default, `ReadTimeout` and `WriteTimeout` 5 minutes, `EnableSMTPUTF8: true`, `ErrorLog` = an adapter that writes to the `slog` logger at warn level (the library default prints plain text to stderr, outside the JSON log). `Debug` stays unset.
  - AUTH mechanisms `PLAIN` (go-sasl server) and `LOGIN` (`login.go`, a `sasl.Server` with prompts `Username:` and `Password:`). Both call `Backend.Authenticate`; `bridge.ErrBadCredentials` → `535 5.7.8 Authentication credentials invalid`. A failed AUTH logs client IP only.
  - `Mail` without a credential → `530 5.7.0 Authentication required`.
  - `Data(r)`: acquire a slot (buffered channel of size `MaxConcurrentMessages`) within 5 seconds, else `451 4.3.1 Server busy, retry later`; read all of `r`; parse; `Backend.Send` with a context that is not cancelled by shutdown; release the slot in a `defer`. A read error from `r` (client gone, Review Focus 5) releases the slot and sends nothing. An error from reading `r` that is a `*smtp.SMTPError` (the library's own oversize error, 552 5.3.4) is returned unchanged and unwrapped, not through `replyFor`.
  - Success reply `250 2.0.0 Message accepted for delivery id=<id>` (without ` id=…` when the id is empty), returned as `*smtp.SMTPError{Code: 250, EnhancedCode: {2,0,0}}` if the library passes a 250 error value through; otherwise the library's default 250 stands.
  - After `Shutdown` began, `Mail`, `Rcpt` and `Data` return `421 4.3.2 Service shutting down`. `Shutdown` closes the listeners, sets health not ready, waits until no slot is held or `ctx` ends, then `tracker.CloseAll()`.
  - One `LogTransaction` line and one `Metrics.Message` per DATA outcome (including parse failures and slot refusals); `Metrics.BackendRequest` per `Send` that reached the provider or failed on the way: status from `Result.Status` on success, from `bridge.Error.Status` on error, 0 for `ClassUnreachable`. It is not called when `Send` returns `ClassInvalidMessage` with `Status` 0 (no request was made). `Transaction.ProviderStatus` uses the same value. Result is `sent` for 250, `tempfail` for 4xx, `permfail` for 5xx.
  - A success with an empty `Result.MessageID` logs a warning `provider accepted the message without a readable id` next to the transaction line.

- [ ] **Step 1: Write failing unit tests** `TestReplyFor` (each class → code and enhanced code from the spec table; a `*smtp.SMTPError` → returned as it is; any other error → `451 4.3.0`) and `TestSanitizeReplyText` (`"a\r\nb"` → one line; `"Grüße"` → ASCII only; 300 chars → 200).
- [ ] **Step 2: Write failing server tests** in `server_test.go`, each starting a `Server` on `127.0.0.1:0` with `fakeBackend` and driving it with go-smtp's client or a raw `textproto` connection:
  - `TestSubmissionHappyPath`: STARTTLS, AUTH PLAIN, MAIL, two RCPT, DATA, QUIT → reply `250 2.0.0 Message accepted for delivery id=fake-1`; the backend got one message with both recipients and a non-nil credential.
  - `TestAuthLogin`: AUTH LOGIN works. `TestAuthBad`: wrong password → 535 5.7.8.
  - `TestAuthBeforeTLS`: AUTH on the submission listener before STARTTLS is refused with a 5xx (assert the class of reply, log the exact code for the README).
  - `TestMailBeforeAuth` → `530 5.7.0`.
  - `TestImplicitTLS`: dial with `tls.Dial`, AUTH and a full send work; EHLO does not offer STARTTLS.
  - `TestPlainListener`: AUTH without TLS works.
  - `TestTooLarge` (limit 1024, send 4096) → 552. `TestTooManyRecipients` (limit 2, third RCPT) → 452.
  - `TestBackendErrorMapped`: backend returns `&bridge.Error{Class: ClassRateLimited, Text: "Rate limited, retry later"}` → `451 4.7.1 Rate limited, retry later`.
  - `TestMalformedMessage`: DATA without From → `550 5.6.0`.
  - `TestNoSlot`: `MaxConcurrentMessages` 1; first transaction blocks in the backend; a second DATA gets `451 4.3.1` after about 5 seconds (make the wait a field so the test sets 100ms).
  - `TestClientDisconnectMidData`: send half a message and close; afterwards the backend saw no message, a following transaction on a new connection succeeds with `MaxConcurrentMessages` 1, and the tracker's open count returns to 0.
  - `TestShutdown`: one transaction blocked in the backend, one idle authenticated connection, one connection after MAIL. Call `Shutdown` with 5s; the idle connection's next MAIL gets 421 or the connection is closed; release the backend → the blocked client reads its real 250; `Shutdown` returns nil well before 5s; `/readyz` flag is false; new dials are refused.
  - `TestShutdownGraceExpires`: backend never returns; `Shutdown` with 200ms returns `context.DeadlineExceeded` and all connections are closed.
  - `TestTransactionLogAndMetrics`: after one success and one backend error, the captured log has two `transaction` lines with the expected `result` and `provider_status` values and the metrics show `sent` 1 and `tempfail` 1, and backend requests labelled with the two statuses. A success with an empty message id adds one warning line and replies `250 2.0.0 Message accepted for delivery`. A parse failure adds a `permfail` transaction and no backend request. Nothing is written to stderr outside the JSON logger (set `ErrorLog` is exercised by a failed TLS handshake against the implicit TLS listener, which must show up as a JSON line).
- [ ] **Step 3: Run** `go test ./internal/smtpd/`; fails to compile.
- [ ] **Step 4: Implement** `reply.go`, `login.go`, `session.go`, `server.go`.
- [ ] **Step 5: Run** `go test -race ./internal/smtpd/`; pass. `mise run ci:check`.
- [ ] **Step 6: Commit** `feat: add the SMTP server with limits, slots and graceful shutdown`.

---

### Task 9: Process wiring

**Files:**
- Modify: `main.go`
- Create: `internal/devstub/main.go` (a stand-in provider for local use: listens on `:8025`, answers `POST /v1/send` with `202 {"message_id":"dev-<n>","status":"pending"}`, prints one line per request with the recipient count and body size, never the token or content; stdlib only)
- Test: `main_test.go`

**Interfaces:**
- Consumes: `config.Load`, `backend.New`, `backend.NewHTTPClient`, `observability.*`, `smtpd.New`.
- Produces: `func run(ctx context.Context, getenv func(string) string, lookup func(string) (string, bool), stderr io.Writer, sighup <-chan os.Signal) error`; `main` calls it with `signal.NotifyContext` for SIGINT and SIGTERM and exits 1 on error.

  Order: load config (error → print all problems, exit 1) → logger → metrics and health → `backend.NewHTTPClient(cfg)` → `backend.New(cfg, client)` → SMTP server `Start` → metrics HTTP server on `MetricsListen` (read header timeout 10s) → wait for `ctx` → `Shutdown` with `ShutdownGrace` → stop the metrics server. SIGHUP calls `ReloadCertificate` and logs the outcome. The start-up log line carries version, backend name, listener addresses and limits, and no secrets.

- [ ] **Step 1: Write failing tests:** `TestRunInvalidConfig` (no listeners → error naming the variable; nothing listens); `TestRunStartsAndStops` (plain listener and metrics on `127.0.0.1:0` via env, a goroutine runs `run`; poll `/readyz` until 200; `/metrics` contains `smtp_bridge_sessions_active`; cancel the context → `run` returns nil within 2s). For port discovery have `run` log the bound addresses and parse them from the captured log.
- [ ] **Step 2: Run** `go test .`; fails.
- [ ] **Step 3: Implement** `run` and `main`.
- [ ] **Step 4: Run** tests; pass. `mise run ci:check`. Manual check: with `mise run dev:stub` in one terminal and `mise run dev` in another, the bridge logs the plain-listener warning and a message sent to `localhost:2525` (for example with `swaks`, user `lettermint`, password `lm_devtoken`) gets a 250 with `id=dev-1`.
- [ ] **Step 5: Commit** `feat: wire configuration, backend, SMTP and metrics servers`.

---

### Task 10: End-to-end tests with the Lettermint backend

**Files:**
- Create: `internal/e2e/e2e_test.go`, `internal/e2e/stub_test.go` (stub Lettermint API: records method, headers and body per request, replies from a script keyed by a marker in the subject or by call count), `internal/e2e/proxy_test.go` (a minimal HTTP CONNECT proxy that counts tunnels)

**Interfaces:**
- Consumes: the real `smtpd.Server`, `backend.New`, `backend.NewHTTPClient` with `backend.WithProxy`, `observability`, `testutil.NewCert`. No fake backend here.

- [ ] **Step 1: Write the tests** (they should pass against Tasks 1 to 9; a failure is a bug to fix in the owning package, with a unit test added there first):
  - `TestSendThroughBridge`: STARTTLS, AUTH `lettermint` / `lm_testtoken123`, send `testdata/nested.eml` to To, Cc and one envelope-only recipient. The stub got one POST with `x-lettermint-token: lm_testtoken123`, an `Idempotency-Key` starting `sb-`, and JSON with the expected `to`, `cc`, `bcc`, `subject`, `text`, `html` and two attachments; the SMTP reply carries the stub's message id.
  - `TestRetrySameBytesSameKey`: the same message sent twice produces the same `Idempotency-Key`; a changed byte produces another.
  - `TestProviderErrors`: scripted 401, 422, 429, 500, 409 (both reasons) → 535, 550 5.6.0, 451 4.7.1, 451 4.3.0, 451 4.7.0, 550 5.7.0.
  - `TestProviderUnreachable`: stub closed → `451 4.4.1`.
  - `TestAllBccRefused`: two envelope recipients, `To: undisclosed-recipients:;` → `550 5.6.0 Message needs a visible To or Cc recipient`; the stub got no request.
  - `TestLargeMessage`: limit lowered to 2 MiB by env; a 1.9 MiB message with a binary attachment arrives with identical bytes after base64 decoding; a 2.1 MiB message → 552.
  - `TestThroughProxy`: the stub is TLS (`httptest.NewTLSServer`), its CA is given as `CABundle`, `HTTPS_PROXY` points at the CONNECT proxy; a send succeeds and the proxy counted one tunnel. (`http.ProxyFromEnvironment` skips loopback targets and caches the environment, so build the client with `backend.WithProxy(http.ProxyURL(proxyURL))`. That `NewHTTPClient` uses `http.ProxyFromEnvironment` by default is asserted in Task 5 by comparing the transport's `Proxy` function pointer.)
  - `TestNoSecretsInLogsOrMetrics`: log level debug, logs captured. Send a success, a 422 whose stub body quotes `secret-rcpt@example.org` and `Secret Subject 4711`, a failed AUTH with the token typed as username, and a parse failure. Then assert that neither the captured log nor the `/metrics` body contains: the token, `secret-rcpt@example.org`, `Secret Subject 4711`, or a marker string from the message body. Also assert the 422 SMTP reply does contain the provider message (it goes to the app).
  - `TestSessionLimitAndAllowlistOnSubmission`: replies `421 4.7.0` and `554 5.7.1` are readable; on the implicit TLS listener the refused dial fails without a reply.
- [ ] **Step 2: Run** `go test -race ./internal/e2e/`. Fix any failure at its source with a unit test first.
- [ ] **Step 3: Run** `mise run ci:check`.
- [ ] **Step 4: Commit** `test: add end-to-end tests against a stub Lettermint API`.

---

### Task 11: Container image, README and release readiness

**Files:**
- Create: `Dockerfile`, `docker-bake.hcl`, `.dockerignore`
- Modify: `README.md`, `mise.toml` (task `build:docker`, `[env] IMAGE_NAME = "wetransform/smtp-bridge"`)

**Interfaces:**
- Consumes: everything above.

- [ ] **Step 1: `Dockerfile`**, multi-stage: `golang:<same version as mise.toml>` build stage with `CGO_ENABLED=0`, `ARG VERSION=dev`, `go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/smtp-bridge .`; final stage `gcr.io/distroless/static:nonroot`, `COPY` the binary, `USER nonroot`, `EXPOSE 587 465 9090`, `ENTRYPOINT ["/smtp-bridge"]`. Pin both base images by tag and digest. `.dockerignore`: `.git`, `dist`, `build`, `docs`, `.claude`, `REVIEW_NOTES.md`.
- [ ] **Step 2: `docker-bake.hcl`**: variables `TAG` (default `latest`), `IMAGE_NAME`, `PUBLISH_VERSION` (default `dev`); target `defaults` with `tags = ["${IMAGE_NAME}:${TAG}"]`; empty target `docker-metadata-action` inheriting `defaults`; target `default` inheriting `docker-metadata-action` with `context = "./"`, `dockerfile = "Dockerfile"`, `platforms = ["linux/amd64"]`, `args = { VERSION = "${PUBLISH_VERSION}" }`. In `mise.toml` add `[env] IMAGE_NAME = "wetransform/smtp-bridge"` (from now on the check workflow builds and scans the image) and the task `build:docker` running `docker buildx bake default --load`.
- [ ] **Step 3: Verify the image:** `mise run build:docker`, then run it with only the plain listener on high ports, e.g. `docker run --rm --read-only -e SMTP_BRIDGE_LISTEN_SUBMISSION= -e SMTP_BRIDGE_LISTEN_PLAIN=:2525 -p 2525:2525 -p 9090:9090 wetransform/smtp-bridge:latest`; `curl -s localhost:9090/readyz` returns 200; `docker inspect` shows user `nonroot`. If Docker is not available in the environment, say so in the task report instead of claiming this step.
- [ ] **Step 4: README.** Sections: what it is and when to use it (generic wording); quick start with Docker; app settings (host, port, username `lettermint`, token as password); the configuration table (copy from the spec, verified against `config.go`); behaviour (reply codes table, limits, message slots and the memory formula `slots × max message size × 4`, idempotency fallback and its two limits, the 550 after an unknown-outcome failure, the visible-recipient rule including list-style mail); differences from Lettermint's relay (the spec's list, with the actual AUTH-before-TLS reply observed in Task 8); privileged ports and how to use `:2587`/`:2465`; certificates and reload; metrics and health; a `swaks` smoke test against a sandbox token with `X-Lettermint-Sandbox-Result`, including the open check "does the API accept an empty subject"; how to add a backend (implement `bridge.Backend`, register it in `internal/backend/registry.go`, settings under `SMTP_BRIDGE_<NAME>_`); development (`mise install`, `mise run ci:check`, `mise run dev:stub` together with `mise run dev`); differences found against the Lettermint docs and library behaviours that override the design; license.
- [ ] **Step 5: Final checks.** `mise run ci:check` green. `git grep -n -i -E "lm_[a-z0-9]{20,}"` shows only obvious test tokens. `git status --ignored` lists `REVIEW_NOTES.md` and `.claude/` as ignored, and `git ls-files` contains neither.
- [ ] **Step 6: Commit** `feat: add container image and documentation`.
- [ ] **Step 7: Tidy history before the first push** (only when the user asks to push): `git rebase --autosquash master` folds the three `fixup!` commits of the design doc; the commit-convention check fails otherwise. The workflows from Task 1 are verified on the first pull request: `Check` must run `ci:check`, publish the test report, build the image with bake and scan it. If a run fails for a missing organisation secret (`DOCKER_HUB_USERNAME`, `DOCKER_HUB_PASSWORD`), report it; do not work around it in the workflow files.

---

## Spec coverage map

| Spec section | Tasks |
| --- | --- |
| Backend seam, error classes | 1, 8 |
| Core: SMTP behaviour (listeners, TLS, AUTH, limits, slots, shutdown) | 7, 8, 9 |
| Core: MIME to neutral message | 3 |
| Lettermint backend (auth, mapping, idempotency, errors, redirects) | 4, 5 |
| Configuration | 2 |
| Security, logging, metrics, health | 6, 8, 10 |
| Testing and acceptance | 3 to 10 |
| Repository, tools, CI, image, README, license | 1, 11 |
