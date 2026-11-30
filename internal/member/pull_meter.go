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
// minute reaches, and no legitimate minute pulls more distinct workspaces than Track has. One
// caller passing that (plus margin) is pulling ids Track never minted — a leaked token probing —
// and gets one WARN at once, not at the minute's end. The count is re-read when the line is
// crossed, so a workspace minted mid-minute never raises it. margin is a setting Nick fills; 0
// until he does.
type pullMeter struct {
	counter workspaceCounter
	margin  int
	now     func() time.Time

	mu      sync.Mutex
	minute  time.Time
	callers map[string]*callerPulls
}

type callerPulls struct {
	pulls      int
	workspaces map[string]struct{}
	limit      int // Track's workspace count, read on the first pull of the minute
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
	if c.warned || len(c.workspaces) <= c.limit+m.margin {
		return
	}
	n, err := m.counter.CountWorkspaces(ctx)
	if err != nil {
		slog.Warn("service member pull: count workspaces", slog.String("err", err.Error()))
		return
	}
	c.limit = n
	if len(c.workspaces) > n+m.margin {
		c.warned = true
		slog.Warn("service member pull burst",
			slog.String("event", "service_member_pull_burst"),
			slog.String("caller", caller),
			slog.Time("minute", m.minute),
			slog.Int("pulls", c.pulls),
			slog.Int("workspaces", len(c.workspaces)),
			slog.Int("track_workspaces", n),
		)
	}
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
