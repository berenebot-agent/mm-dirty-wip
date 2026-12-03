package telemetry

// Metric documents one application field in the automatic payload. The
// catalogue is the single source for the settings page, docs/TELEMETRY.md and
// the test that the payload carries nothing else.
type Metric struct {
	Name string
	// Kind: "gauge" (point-in-time), "process counter" (cumulative since the
	// process started; resets on restart) or "error counter" (a process
	// counter in the errors object). Process counters count from process
	// start whatever the consent state, so the first report after opting in
	// can include activity from before consent; nothing is sent before it.
	Kind string
	// Aggregation recommended to the QuollCall administrator, naming one of
	// QuollCall's metric aggregations (latest, sum, average, counter_delta,
	// percentage). Error categories have no aggregation setting.
	Aggregation string
	Description string
}

const (
	gaugeAgg   = "sum or average (each installation's latest in-window value)"
	counterAgg = "counter_delta, persistent counter off (resets on restart)"
	errorAgg   = "none to set: error series always use counter-delta rules"
)

// Catalog lists every metric and error category Mammoth Mail may send.
var Catalog = []Metric{
	{"inboxes_configured", "gauge", gaugeAgg, "Inboxes on the installation (domain and connected)."},
	{"connectors_configured", "gauge", gaugeAgg, "Connected mailboxes (Gmail, Microsoft, One or IMAP)."},
	{"connectors_enabled", "gauge", gaugeAgg, "Connected mailboxes that are enabled."},
	{"outbound_providers_configured", "gauge", gaugeAgg, "Domains with a sending provider configured."},
	{"messages_sent_total", "process counter", counterAgg, "Outbound messages accepted by the sending provider since the process started."},
	{"messages_failed_total", "process counter", counterAgg, "Failed outbound delivery attempts (retried or final) since the process started."},
	{"messages_synced_total", "process counter", counterAgg, "New messages detected by connected-mailbox sync since the process started."},
	{"api_send_requests_total", "process counter", counterAgg, "POST /v1/send requests since the process started."},
	{"outbound_delivery_failed", "error counter", errorAgg, "Failed outbound delivery attempts (same source as messages_failed_total)."},
	{"connector_sync_failed", "error counter", errorAgg, "Connected-mailbox sync passes that ended in an error other than a timeout."},
	{"connector_timeout", "error counter", errorAgg, "Connected-mailbox sync passes that timed out."},
}
