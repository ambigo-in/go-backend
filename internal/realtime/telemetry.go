package realtime

import "sync/atomic"

// HubMetrics tracks live connection and throughput counters for Centrifuge.
type HubMetrics struct {
	ConnectedClients     atomic.Int64
	ActiveDrivers        atomic.Int64
	ConnectionsTotal     atomic.Int64
	DisconnectsTotal     atomic.Int64
	SessionEvictions     atomic.Int64
	SessionReplacedKicks atomic.Int64
	LocationRPCsTotal    atomic.Int64
	HeartbeatRPCsTotal   atomic.Int64
	DeclineRPCsTotal     atomic.Int64
	PublishedEventsTotal atomic.Int64
	PublishErrorsTotal   atomic.Int64
}

// Snapshot returns a point-in-time copy of all hub metrics.
func (m *HubMetrics) Snapshot() map[string]int64 {
	return map[string]int64{
		"connected_clients":      m.ConnectedClients.Load(),
		"active_drivers":         m.ActiveDrivers.Load(),
		"connections_total":      m.ConnectionsTotal.Load(),
		"disconnects_total":      m.DisconnectsTotal.Load(),
		"session_evictions":      m.SessionEvictions.Load(),
		"session_replaced_kicks": m.SessionReplacedKicks.Load(),
		"location_rpcs_total":    m.LocationRPCsTotal.Load(),
		"heartbeat_rpcs_total":   m.HeartbeatRPCsTotal.Load(),
		"decline_rpcs_total":     m.DeclineRPCsTotal.Load(),
		"published_events_total": m.PublishedEventsTotal.Load(),
		"publish_errors_total":   m.PublishErrorsTotal.Load(),
	}
}
