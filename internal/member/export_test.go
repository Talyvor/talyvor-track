package member

import "time"

// SetPullClock pins the roster-pull meter's clock, so a test can place pulls in a minute.
func (h *Handler) SetPullClock(now func() time.Time) { h.meter.now = now }

// TickPullSummary runs the meter's minute tick at now, as RunPullSummary's ticker does.
func (h *Handler) TickPullSummary(now time.Time) { h.meter.tick(now) }

// PullBurstMargin is the margin over Track's workspace count that the burst line allows.
func PullBurstMargin(workspaces int) int { return burstMargin(workspaces) }
