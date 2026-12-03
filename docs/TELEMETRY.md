# Telemetry & privacy

Mammoth Mail is built for people who want control over their email and infrastructure. That includes deciding whether to share information about their installation with us.

**Automatic telemetry is off by default and entirely opt-in.** All features remain available regardless of your choice. On a new installation or an upgrade from a version without telemetry, the system administrator can choose whether to participate.

## Choose what you share

| Option | What is shared |
| --- | --- |
| **Count my install** | App version, basic platform and installation information, and a randomly generated installation identifier. |
| **Share usage metadata** | The above, plus installation-wide counts of configured inboxes and connectors, messages sent and synced, and fixed error categories. |
| **Don't share data** | Automatic telemetry stays off. |

Automatic reports contain no email content, addresses, contacts, mailbox names, domains, credentials or account details. The data describes the installation as a whole, rather than individual users or mailboxes.

You can review the next report and change your choice at any time in **Settings → Privacy & Telemetry**. Declining saves your choice so the banner does not return under the same consent policy. For an installation-wide override, set `DO_NOT_TRACK=1` in the server environment.

## Why offer telemetry?

Knowing which versions and platforms are in use, how features are used and where failures occur helps us prioritise improvements. Even choosing to count your installation helps us understand how many people run Mammoth Mail.

## Feedback

You can also send feedback, feature requests and bug reports from the app. This is a separate, optional action and is available with telemetry turned off. You decide what to write and whether to include a reply email or basic technical context. The form also sends the application version and installation identifier.

## Open to inspection

Mammoth Mail and its telemetry collector, [QuollCall](https://github.com/dellarb/quollcall), are open source. The service is operated by HGO Labs at `https://telemetry.hgolabs.com`. Reports use a persistent, randomly generated installation identifier rather than an account identity. See the [QuollCall privacy policy](https://github.com/dellarb/quollcall/blob/main/docs/privacy.md) for retention and data handling.

---

## Technical reference

## Consent

Telemetry is **off until an installation administrator turns it on.** The
installation has the following consent states:

| State | Behaviour |
| --- | --- |
| Undecided (new install, or an upgrade from a version without telemetry) | Nothing is sent. A banner offers the choice to the system administrator. |
| Enabled: usage metadata (level 2) | Reports are sent as described below. |
| Enabled: install count only (level 1) | Only the common fields and the envelope are sent: no `metrics` and no `errors`. |
| Disabled | Nothing is sent automatically. The banner does not return. |

- Only the **system administrator** (the installation-level role) sees the
  banner and the **Settings → Privacy & Telemetry** tab, and only they can change
  the choice. Account admins, mailbox users and API keys cannot.
- The banner offers **Count my install**, **Share usage metadata** and **Don't Share Data**. The settings tab includes the report preview and full disclosure. Leaving the banner unanswered keeps telemetry off.
- The decision is stored in `<DATA_DIR>/telemetry-consent.json`, so it survives
  restarts, browser changes and ordinary upgrades.
- If a release **materially expands** what is collected, it raises the consent
  policy version. Consent given under an older policy then stops reporting and
  the banner asks again. Nothing new is sent until the administrator enables it again.
- Before consent, Mammoth Mail makes **no** request to QuollCall, generates no
  identity, does no proof of work and reads no metrics. The in-memory process
  counters (below) still count from server start, though, so the first report
  after enabling can include activity from before consent.
- At startup, stored consent is honoured only if Mammoth Mail can rewrite the
  consent file. If it cannot, a later withdrawal could not be saved either, so
  reporting is held off and the settings tab says so until telemetry is enabled
  again with a writable data directory.

### Withdrawing consent

Choose **Disable telemetry** on the Privacy & Telemetry tab. The decision is
saved and applied immediately. Any report in progress is cancelled where
possible, and nothing further is sent automatically. A report the collector has
already received cannot be recalled. Mammoth Mail has no remote-deletion
control. Previously submitted data expires under the collector's retention
policy, described below.

Concurrent changes are applied one at a time, so the saved choice, the settings
tab and the reporting client always agree on the last decision.

If the withdrawal **cannot be saved** (for example the disk is full or the data
directory is read-only), reporting still stops immediately and the settings tab
shows "Disabled — not saved yet" with a warning. Mammoth Mail then:

1. deletes the stored consent file if it can (a missing file reads as "no
   decision", which sends nothing and shows the banner again after a restart);
2. retries saving the withdrawal every minute and once more at shutdown;
3. at the next startup, does not report under stored consent it cannot rewrite.

The remaining gap: if neither the save nor the deletion works and the server
restarts after the data directory becomes writable again, the old consent
still applies. The settings tab, the warning in the log and the step above make
this visible; disable telemetry again after such a restart.

### `DO_NOT_TRACK`

Setting `DO_NOT_TRACK=1` or `DO_NOT_TRACK=true` in the server environment
**forces automatic reporting off**, whatever the stored choice. The settings tab
explains when the override is active. Explicit feedback still works.

## What an automatic report contains

The first report is sent when telemetry is enabled. After that, reports are
sent every **24 hours** (with up to 10% jitter), plus one when the application
version changes. Open **Preview of the next report** in the settings tab to
see a live preview of the `data` object. Building the preview does not
contact the collector or create an identity.

### Common fields

| Field | Meaning |
| --- | --- |
| `consent_level`, `consent_version` | `1` (install count only) or `2` (usage metadata), and the consent policy version (currently `1`) |
| `session_id` | Random identifier for this server process. It changes on every restart. |
| `environment` | Always `self-hosted` (set by the SDK) |
| `deployment` | Deployment method, when known: the Docker image sets `docker` |
| `platform` | Operating system and CPU architecture, e.g. `linux/amd64` |
| `uptime_seconds` | Seconds since the server process started |
| `metrics`, `errors` | The application metrics below |

### Envelope (added only when a report is actually transmitted)

| Field | Meaning |
| --- | --- |
| `product` | `mammoth-mail` |
| `version` | The semantic release version (e.g. `0.1.0-beta.9`) for release images; otherwise the running build identity (`MAIL_BUILD` / the image stamp), normalised |
| `public_key` | The **persistent pseudonymous installation identifier** (see below) |
| `timestamp`, `submission_id` | Send time and a random per-submission identifier |
| `proof` | Proof of work, used as an anti-abuse measure |
| signature header | Ed25519 signature over the request |

The collector also sees the server's IP address when it connects. QuollCall uses
IP addresses in memory for abuse controls and does not store them.

### Application metrics

All values are installation-wide. Nothing is per user, per account, per
mailbox or per tenant.

Recommended aggregations use the modes QuollCall supports (`latest`, `sum`,
`average`, `counter_delta`, `percentage`):

| Field | Type | Meaning | Recommended aggregation |
| --- | --- | --- | --- |
| `inboxes_configured` | gauge | Inboxes on the installation (domain and connected) | `sum` or `average` (each installation's latest in-window value) |
| `connectors_configured` | gauge | Connected mailboxes (Gmail, Microsoft, One or IMAP) | `sum` or `average` |
| `connectors_enabled` | gauge | Connected mailboxes that are enabled | `sum` or `average` |
| `outbound_providers_configured` | gauge | Domains with a sending provider configured | `sum` or `average` |
| `messages_sent_total` | process counter | Outbound messages accepted by the sending provider since the process started | `counter_delta`, persistent counter off |
| `messages_failed_total` | process counter | Failed outbound delivery attempts (retried or final) since the process started | `counter_delta`, persistent counter off |
| `messages_synced_total` | process counter | New messages detected by connected-mailbox sync since the process started | `counter_delta`, persistent counter off |
| `api_send_requests_total` | process counter | `POST /v1/send` requests since the process started | `counter_delta`, persistent counter off |

Error categories have no aggregation setting: QuollCall's error series always
use counter-delta rules.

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
- Process counters count **whatever the consent state**: they start with the
  process, not with consent. The first report after telemetry is enabled can
  therefore include aggregate activity from before it was enabled (for example
  messages sent earlier in the same process). Nothing is transmitted before
  consent. With `counter_delta` and persistent counters off, QuollCall treats a
  session's first report as a baseline, so that earlier activity does not
  count as an increment.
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

## Feedback submission details

The **Feedback** button in the header opens a dialog that points at the project
mailbox and repository as links in its text, with a **Submit feedback** form
below, available to any signed-in user:

- Category: General feedback, Feature request or Bug report
- Optional subject (up to 200 characters)
- Message (required, up to 5,000 characters)
- Optional reply email. It is never pre-filled from your account.
- Optional **basic technical context**: only `platform` and
  `deployment`, exactly as shown next to the checkbox

The form is sent to this Mammoth Mail server, which relays it to QuollCall.
Your browser never contacts the collector. Each submission also carries the
application version and the persistent pseudonymous installation identifier
(creating it on first use) with a signature, timestamp and proof of work. The
first submission can take a little longer while that proof is computed.

Feedback is a separate explicit action. It works whether telemetry is enabled
or disabled, **does not enable telemetry**, and attaches no usage statistics,
logs, files or configuration. It requires a signed-in session and CSRF token
and is limited to 5 submissions per user per hour. A successful send shows a
short thank-you screen for the current opening of the dialog. Reopen **Feedback**
to fill out a fresh form. If delivery cannot be confirmed (for example, the
connection drops), the form keeps your message and warns that it may already
have been received before you send it again.

## Retention

QuollCall keeps telemetry snapshots and feedback for **365 days** by default.
An inactive identity expires once it has no retained snapshots. See the
[QuollCall privacy policy](https://github.com/dellarb/quollcall/blob/main/docs/privacy.md)
for details, including backups and abuse-control records.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `DO_NOT_TRACK` | unset | `1` or `true` forces automatic reporting off |
| `TELEMETRY_DEPLOYMENT` | `docker` in the image | Optional deployment label (lowercase letters, digits, `-`, `_`) |

An invalid value only disables telemetry or omits the label, with a warning in
the log. Telemetry and feedback are never on the critical path: if the
collector is unreachable or the client cannot start, Mammoth Mail starts and
runs normally.
