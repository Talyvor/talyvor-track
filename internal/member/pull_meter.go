package member

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// memberSyncCaller names the one service that holds the member-sync secret (config.go: the Docs
// sync). The secret is the only credential this endpoint takes, so it is the only caller there is;
// the name is logged, never the token.
const memberSyncCaller = "docs"

// workspaceCounter is how many workspaces Track has: the whole set Docs' sweep pulls.
type workspaceCounter interface {
	CountWorkspaces(ctx context.Context) (int, error)
}

// pullMeter keeps mass roster pulls visible at INFO now that a good pull logs at DEBUG (B43.46).
// Per caller and per UTC minute it counts the successful pulls and the distinct workspaces, and
// writes ONE INFO summary line when the minute closes — counts only, never a member or a workspace.
//
// THE BURST LINE. Docs' sweep pulls every workspace Track has back to back every 2 minutes, so a
// single minute can hold a whole sweep: Track's workspace count, not half of it, is what a normal
// minute reaches. One caller passing that count plus the margin, in a minute, gets one WARN at
// once, not at the minute's end, on either of two counts:
//   - distinct workspaces: no legitimate minute pulls more than Track has, so this is a caller
//     pulling ids Track never minted — a leaked token probing;
//   - total successful pulls: with one secret there is one caller name, so a leaked token that
//     pulls the same real workspaces Docs pulls adds to Docs' count, and a second whole sweep in
//     one minute doubles it.
//
// The margin (burstMargin) absorbs Docs' retries and sign-in nudges. The count is re-read when the
// line is crossed, so a workspace minted mid-minute never raises it.
type pullMeter struct {
	counter workspaceCounter
	now     func() time.Time

	mu      sync.Mutex
	minute  time.Time
	callers map[string]*callerPulls
}

type callerPulls struct {
	pulls      int
	workspaces map[string]struct{}
	limit      int // Track's workspace count plus the margin, read when the line is first crossed
	warned     bool
}

func newPullMeter(counter workspaceCounter) *pullMeter {
	return &pullMeter{counter: counter, now: time.Now, callers: map[string]*callerPulls{}}
}

// record counts one successful pull.
func (m *pullMeter) record(ctx context.Context, caller, workspaceID string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollLocked(now)
	c := m.callers[caller]
	if c == nil {
		c = &callerPulls{workspaces: map[string]struct{}{}, limit: -1}
		m.callers[caller] = c
	}
	c.pulls++
	c.workspaces[workspaceID] = struct{}{}
	if c.warned || (len(c.workspaces) <= c.limit && c.pulls <= c.limit) {
		return
	}
	n, err := m.counter.CountWorkspaces(ctx)
	if err != nil {
		slog.Warn("service member pull: count workspaces", slog.String("err", err.Error()))
		return
	}
	c.limit = n + burstMargin(n)
	if len(c.workspaces) > c.limit || c.pulls > c.limit {
		c.warned = true
		slog.Warn("service member pull burst",
			slog.String("event", "service_member_pull_burst"),
			slog.String("caller", caller),
			slog.Time("minute", m.minute),
			slog.Int("pulls", c.pulls),
			slog.Int("workspaces", len(c.workspaces)),
			slog.Int("track_workspaces", n),
			slog.Int("margin", burstMargin(n)),
		)
	}
}

// burstMargin is how far over Track's workspace count a minute may go before the burst line:
// 10 percent of the count, at least 5, so Docs' retries never trip it.
func burstMargin(workspaces int) int {
	return max(5, workspaces/10)
}

// tick closes the minute once now has left it, writing its summary lines.
func (m *pullMeter) tick(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rollLocked(now)
}

func (m *pullMeter) rollLocked(now time.Time) {
	minute := now.UTC().Truncate(time.Minute)
	if minute.Equal(m.minute) {
		return
	}
	for caller, c := range m.callers {
		slog.Info("service member pull summary",
			slog.String("event", "service_member_pull_summary"),
			slog.String("caller", caller),
			slog.Time("minute", m.minute),
			slog.Int("pulls", c.pulls),
			slog.Int("workspaces", len(c.workspaces)),
		)
	}
	m.minute = minute
	m.callers = map[string]*callerPulls{}
}

// run ticks every minute until ctx ends, so a minute's summary is written even when no pull follows it.
func (m *pullMeter) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.tick(m.now())
		}
	}
}
