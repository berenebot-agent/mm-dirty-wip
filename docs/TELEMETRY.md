# Telemetry, privacy and feedback

Mammoth Mail can send **optional** technical statistics about an installation,
and lets signed-in users send feedback from inside the app. Both use
[QuollCall](https://github.com/dellarb/quollcall), a small open-source collector
operated by HGO Labs at **`https://quollcall.hgolabs.com`**.

Telemetry tells us how many installations exist, which versions and platforms
they run, roughly how much the main features are used, and how often key
operations fail. It describes the **installation**, not the people using it.
We do not track users or browsers, set cookies or analytics scripts, or collect
content.

## Consent

Telemetry is **off until an installation administrator turns it on.** The
installation is in one of three states:

| State | Behaviour |
| --- | --- |
| Undecided (new install, or an upgrade from a version without telemetry) | Nothing is sent. A banner offers the choice to the system administrator. |
| Enabled | Reports are sent as described below. |
| Disabled | Nothing is sent automatically. The banner does not return. |

- Only the **system administrator** (the installation-level role) sees the
  banner and the **Settings → Privacy & Telemetry** tab, and only they can change
  the choice. Account admins, mailbox users and API keys cannot. On a hosted or
  multi-tenant installation this is the platform operator, not a tenant.
- The banner offers **Enable telemetry** and **Keep disabled** as equal
  choices, and a **View collected data** link. Closing it without choosing
  leaves telemetry off and hides it for that browser session.
- The decision is stored in `<DATA_DIR>/telemetry-consent.json`, so it survives
  restarts, browser changes and ordinary upgrades.
- If a release **materially expands** what is collected, it raises the consent
  policy version. Consent given under an older policy then stops reporting and
  the banner asks again. Nothing new is sent until the administrator enables it again.
- Before consent, Mammoth Mail makes **no** request to QuollCall, generates no
  identity, does no proof of work and reads no metrics.

### Withdrawing consent

Choose **Disable telemetry** on the Privacy & Telemetry tab. The decision is
saved and applied immediately. Any report in progress is cancelled where
possible, and nothing further is sent automatically. A report the collector has
already received cannot be recalled. Mammoth Mail has no remote-deletion
control. Previously submitted data expires under the collector's retention
policy, described below.

### `DO_NOT_TRACK`

Setting `DO_NOT_TRACK=1` or `DO_NOT_TRACK=true` in the server environment
**forces automatic reporting off**, whatever the stored choice. The settings tab
explains when the override is active. Explicit feedback still works.

## What an automatic report contains

The first report is sent when telemetry is enabled. After that, reports are
sent every **24 hours** (with up to 10% jitter), plus one when the application
version changes. The settings tab
shows a **live preview** of the exact `data` object the next report would
contain. Building the preview does not contact the collector or create an
identity.

### Common fields

| Field | Meaning |
| --- | --- |
| `consent_level`, `consent_version` | `1` and the consent policy version (currently `1`) |
| `session_id` | Random identifier for this server process. It changes on every restart. |
| `environment` | `self-hosted` or `hosted` (from `TELEMETRY_ENVIRONMENT`) |
| `deployment` | Deployment method, when known: the Docker image sets `docker` |
| `platform` | Operating system and CPU architecture, e.g. `linux/amd64` |
| `uptime_seconds` | Seconds since the server process started |
| `metrics`, `errors` | The application metrics below |

### Envelope (added only when a report is actually transmitted)

| Field | Meaning |
| --- | --- |
| `product` | `mammoth-mail` |
| `version` | The running build identity (`MAIL_BUILD` / the image stamp), normalised |
| `public_key` | The **persistent pseudonymous installation identifier** (see below) |
| `timestamp`, `submission_id` | Send time and a random per-submission identifier |
| `proof` | Proof of work, used as an anti-abuse measure |
| signature header | Ed25519 signature over the request |

The collector also sees the server's IP address when it connects. QuollCall uses
IP addresses in memory for abuse controls and does not store them.

### Application metrics

All values are installation-wide. Nothing is per user, per account, per
mailbox or per tenant.

| Field | Type | Meaning | Recommended aggregation |
| --- | --- | --- | --- |
| `inboxes_configured` | gauge | Inboxes on the installation (domain and connected) | latest per installation; sum/median across installations |
| `connectors_configured` | gauge | Connected mailboxes (Gmail, Microsoft, One or IMAP) | latest per installation; sum/median |
| `connectors_enabled` | gauge | Connected mailboxes that are enabled | latest per installation; sum/median |
| `outbound_providers_configured` | gauge | Domains with a sending provider configured | latest per installation; sum/median |
| `messages_sent_total` | process counter | Outbound messages accepted by the sending provider since the process started | per-session delta; sum deltas |
| `messages_failed_total` | process counter | Failed outbound delivery attempts (retried or final) since the process started | per-session delta; sum deltas |
| `messages_synced_total` | process counter | New messages detected by connected-mailbox sync since the process started | per-session delta; sum deltas |
| `api_send_requests_total` | process counter | `POST /v1/send` requests since the process started | per-session delta; sum deltas |

| Error category (`errors`) | Type | Meaning |
| --- | --- | --- |
| `outbound_delivery_failed` | process counter | Failed outbound delivery attempts (same source as `messages_failed_total`) |
| `connector_sync_failed` | process counter | Connected-mailbox sync passes that ended in an error other than a timeout |
| `connector_timeout` | process counter | Connected-mailbox sync passes that timed out |

- **Gauges** are counts read from small configuration tables at report time. If
  the read fails, the gauges are omitted rather than reported as zero.
- **Process counters** start at zero when the server starts, are held in
  memory only (no database writes), and reset on restart. Use `session_id` to
  tell sessions apart. Values are cumulative within a session.
- Error counters carry a fixed category only, never an error message, provider
  response or log line.

### Never collected

Email addresses, mailbox or folder names, subjects, bodies, attachments,
contacts, domains or hostnames, credentials, API keys, OAuth tokens, SMTP/IMAP
connection details, logs, provider responses, account or tenant identifiers,
and anything typed into the application.

## Installation identity

On the **first permitted transmission** (an enabled report or a feedback
submission), the QuollCall SDK creates an Ed25519 key pair and stores it with
its proof and scheduling state under `<DATA_DIR>/quollcall/mammoth-mail/`
(mode `0600`). The public key is the installation identifier. It lets the
collector count installations and link one installation's reports over time.
It is **pseudonymous, not anonymous**. It is not derived from hardware or
other system details.

Keep the directory on upgrades and moves. To reset the identity deliberately
(or after cloning an installation), stop Mammoth Mail and delete that directory.
Deleting it does not remove data already held by the collector.

## Feedback

The **Feedback** button in the header keeps the email and GitHub options and
adds a **Submit feedback** form, available to any signed-in user:

- Category: General feedback, Feature request or Bug report
- Optional subject (up to 200 characters)
- Message (required, up to 5,000 characters)
- Optional reply email. It is never pre-filled from your account.
- Optional **basic technical context**: only `environment`, `platform` and
  `deployment`, exactly as shown next to the checkbox

The form is sent to this Mammoth Mail server, which relays it to QuollCall.
Your browser never contacts the collector. Each submission also carries the
application version and the persistent pseudonymous installation identifier
(creating it on first use) with a signature, timestamp and proof of work. The
first submission can take a little longer while that proof is computed.

Feedback is a separate explicit action. It works whether telemetry is enabled
or disabled, **does not enable telemetry**, and attaches no usage statistics,
logs, files or configuration. It requires a signed-in session and CSRF token
and is limited to 5 submissions per user per hour. If delivery cannot be
confirmed (for example the connection drops), the form keeps your message and
warns that it may already have been received before you send it again.

## Retention

QuollCall keeps telemetry snapshots and feedback for **365 days** by default.
An inactive identity expires once it has no retained snapshots. See the
[QuollCall privacy policy](https://github.com/dellarb/quollcall/blob/main/docs/privacy.md)
for details, including backups and abuse-control records.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `DO_NOT_TRACK` | unset | `1` or `true` forces automatic reporting off |
| `TELEMETRY_ENVIRONMENT` | `self-hosted` | Set `hosted` on a hosted/multi-tenant platform |
| `TELEMETRY_DEPLOYMENT` | `docker` in the image | Optional deployment label (lowercase letters, digits, `-`, `_`) |

An invalid value only disables telemetry or omits the label, with a warning in
the log. Telemetry and feedback are never on the critical path: if the
collector is unreachable or the client cannot start, Mammoth Mail starts and
runs normally.
