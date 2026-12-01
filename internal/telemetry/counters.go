package telemetry

import "sync/atomic"

// Counters are concurrency-safe, process-local cumulative counters. They reset
// when the process restarts and are never written to the database. All
// methods are safe on a nil receiver, so code paths built without telemetry
// (tests, tools) need no wiring.
type Counters struct {
	messagesSent    atomic.Uint64
	messagesFailed  atomic.Uint64
	messagesSynced  atomic.Uint64
	apiSendRequests atomic.Uint64

	connectorSyncFailed atomic.Uint64
	connectorTimeout    atomic.Uint64
}

// MessageSent counts one outbound message the provider accepted.
func (c *Counters) MessageSent() {
	if c != nil {
		c.messagesSent.Add(1)
	}
}

// MessageFailed counts one failed outbound delivery attempt (retried or terminal).
func (c *Counters) MessageFailed() {
	if c != nil {
		c.messagesFailed.Add(1)
	}
}

// MessagesSynced counts messages newly detected by a connected-mailbox sync pass.
func (c *Counters) MessagesSynced(n int) {
	if c != nil && n > 0 {
		c.messagesSynced.Add(uint64(n))
	}
}

// APISendRequest counts one POST /v1/send request.
func (c *Counters) APISendRequest() {
	if c != nil {
		c.apiSendRequests.Add(1)
	}
}

// ConnectorSyncFailed counts one failed connected-mailbox sync pass; timeout
// marks a pass that ran out of time.
func (c *Counters) ConnectorSyncFailed(timeout bool) {
	if c == nil {
		return
	}
	if timeout {
		c.connectorTimeout.Add(1)
	} else {
		c.connectorSyncFailed.Add(1)
	}
}

// metrics returns the counter metrics. Keep in step with docs/TELEMETRY.md.
func (c *Counters) metrics() map[string]any {
	if c == nil {
		return map[string]any{}
	}
	return map[string]any{
		"messages_sent_total":     c.messagesSent.Load(),
		"messages_failed_total":   c.messagesFailed.Load(),
		"messages_synced_total":   c.messagesSynced.Load(),
		"api_send_requests_total": c.apiSendRequests.Load(),
	}
}

// errors is the SDK error provider: stable categories, never messages.
func (c *Counters) errors() map[string]uint64 {
	if c == nil {
		return nil
	}
	return map[string]uint64{
		"outbound_delivery_failed": c.messagesFailed.Load(),
		"connector_sync_failed":    c.connectorSyncFailed.Load(),
		"connector_timeout":        c.connectorTimeout.Load(),
	}
}
