package telemetry

// Metric documents one application field in the automatic payload. The
// catalogue is the single source for the settings page, docs/TELEMETRY.md and
// the test that the payload carries nothing else.
type Metric struct {
	Name string
	// Kind: "gauge" (point-in-time), "process counter" (cumulative since the
	// process started; resets on restart) or "error counter" (a process
	// counter in the errors object).
	Kind string
	// Aggregation recommended to the QuollCall administrator.
	Aggregation string
	Description string
}

// Catalog lists every metric and error category Mammoth Mail may send.
var Catalog = []Metric{
	{"inboxes_configured", "gauge", "latest per installation; sum/median across installations", "Inboxes on the installation (domain and connected)."},
	{"connectors_configured", "gauge", "latest per installation; sum/median across installations", "Connected mailboxes (Gmail, Microsoft, One or IMAP)."},
	{"connectors_enabled", "gauge", "latest per installation; sum/median across installations", "Connected mailboxes that are enabled."},
	{"outbound_providers_configured", "gauge", "latest per installation; sum/median across installations", "Domains with a sending provider configured."},
	{"messages_sent_total", "process counter", "per-session delta (resets on restart); sum deltas", "Outbound messages accepted by the sending provider since the process started."},
	{"messages_failed_total", "process counter", "per-session delta (resets on restart); sum deltas", "Failed outbound delivery attempts (retried or final) since the process started."},
	{"messages_synced_total", "process counter", "per-session delta (resets on restart); sum deltas", "New messages detected by connected-mailbox sync since the process started."},
	{"api_send_requests_total", "process counter", "per-session delta (resets on restart); sum deltas", "POST /v1/send requests since the process started."},
	{"outbound_delivery_failed", "error counter", "per-session delta; sum deltas", "Failed outbound delivery attempts (same source as messages_failed_total)."},
	{"connector_sync_failed", "error counter", "per-session delta; sum deltas", "Connected-mailbox sync passes that ended in an error other than a timeout."},
	{"connector_timeout", "error counter", "per-session delta; sum deltas", "Connected-mailbox sync passes that timed out."},
}
