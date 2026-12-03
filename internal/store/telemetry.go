package store

import "context"

// TelemetryGauges returns the installation-wide configuration counts reported
// by opt-in telemetry: point-in-time gauges over small configuration tables,
// never message or log rows. See docs/TELEMETRY.md.
func (s *Store) TelemetryGauges(ctx context.Context) (map[string]any, error) {
	var inboxes, connectors, connectorsEnabled, senders int64
	err := s.read.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM inboxes),
		(SELECT count(*) FROM inboxes WHERE kind='standalone'),
		(SELECT count(*) FROM inboxes WHERE kind='standalone' AND enabled=1),
		(SELECT count(*) FROM domain_sending_configs)`).Scan(&inboxes, &connectors, &connectorsEnabled, &senders)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"inboxes_configured":            inboxes,
		"connectors_configured":         connectors,
		"connectors_enabled":            connectorsEnabled,
		"outbound_providers_configured": senders,
	}, nil
}
