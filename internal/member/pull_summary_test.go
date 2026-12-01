package member_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/talyvor/track/internal/member"
	"github.com/talyvor/track/internal/testutil"
)

// meteredChain is memberChain with the handler returned, so a test can pin its clock and run
// its minute tick.
func meteredChain(d *testutil.DB, at time.Time) (*member.Handler, http.Handler) {
	h := member.NewHandler(member.NewStore(d.Pool), testSyncSecret)
	h.SetPullClock(func() time.Time { return at })
	r := chi.NewRouter()
	r.Route("/v1", func(r chi.Router) { h.Mount(r) })
	return h, r
}

func pull(t *testing.T, h http.Handler, wsID string) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, getReq(wsID, testSyncSecret))
	if rr.Code != http.StatusOK {
		t.Fatalf("pull %s = %d, want 200", wsID, rr.Code)
	}
}

func countWorkspaces(t *testing.T, d *testutil.DB) int {
	t.Helper()
	var n int
	if err := d.Pool.QueryRow(context.Background(), `SELECT count(*) FROM workspaces`).Scan(&n); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	return n
}

// (B43.48) Docs' normal sweep pulls every workspace Track has, back to back, once every 2
// minutes. In that minute it leaves exactly one INFO summary line — the pull count, the distinct
// workspaces and the caller — and no burst warning, and no line carries a member.
func TestServiceMembers_DocsSweep_OneSummaryNoWarn(t *testing.T) {
	d := testutil.New(t)
	ws := []string{d.Workspace(t).ID, d.Workspace(t).ID, d.Workspace(t).ID}
	seedMember(t, d, ws[0], "alice@corp.com", "admin")
	seedMember(t, d, ws[1], "carol@corp.com", "member")
	minute := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	h, chain := meteredChain(d, minute.Add(5*time.Second))
	logs := captureLogs(t)

	all := countWorkspaces(t, d)
	ids, err := member.NewStore(d.Pool).ListWorkspaceIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids { // the whole sweep, as Docs' enumerate-then-pull does it
		pull(t, chain, id)
	}
	pull(t, chain, ws[0]) // and a second pull of one workspace (a sign-in nudge): still one workspace
	if out := logs.String(); strings.Contains(out, "service member pull summary") {
		t.Fatalf("summary written before the minute closed: %s", out)
	}
	h.TickPullSummary(minute.Add(time.Minute))

	out := logs.String()
	if strings.Count(out, `"msg":"service member pull summary"`) != 1 {
		t.Fatalf("want exactly one summary line, got: %s", out)
	}
	for _, want := range []string{`"caller":"docs"`, `"pulls":` + strconv.Itoa(all+1), `"workspaces":` + strconv.Itoa(all)} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "service member pull burst") {
		t.Fatalf("Docs' normal sweep raised the burst warning: %s", out)
	}
	if strings.Contains(out, "alice@corp.com") || strings.Contains(out, "carol@corp.com") {
		t.Fatalf("PULL LOG LEAKED A MEMBER: %s", out)
	}
	h.TickPullSummary(minute.Add(2 * time.Minute))
	if strings.Count(logs.String(), `"msg":"service member pull summary"`) != 1 {
		t.Fatalf("an idle minute wrote a summary: %s", logs.String())
	}
}

// (B43.48) a leaked token pulling more distinct workspaces in a minute than Track has (the
// sweep's whole set, plus the margin) raises one WARN at once — before the minute closes —
// with counts only.
func TestServiceMembers_Burst_WarnsAtOnce(t *testing.T) {
	d := testutil.New(t)
	ws := d.Workspace(t)
	seedMember(t, d, ws.ID, "alice@corp.com", "admin")
	minute := time.Date(2026, 12, 1, 9, 31, 0, 0, time.UTC)
	_, chain := meteredChain(d, minute.Add(10*time.Second))
	logs := captureLogs(t)

	n := countWorkspaces(t, d)
	burst := n + member.PullBurstMargin(n) + 1
	pull(t, chain, ws.ID)
	for i := 1; i < burst; i++ { // probing ids Track never minted: 200 with an empty roster
		pull(t, chain, "00000000-0000-4000-8000-"+strings.Repeat("0", 12-len(strconv.Itoa(i)))+strconv.Itoa(i))
	}

	out := logs.String()
	if strings.Count(out, `"msg":"service member pull burst"`) != 1 {
		t.Fatalf("want exactly one burst warning, got: %s", out)
	}
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, `"caller":"docs"`) {
		t.Fatalf("burst line is not a WARN naming the caller: %s", out)
	}
	if strings.Contains(out, "alice@corp.com") {
		t.Fatalf("PULL LOG LEAKED A MEMBER: %s", out)
	}
}

// (B43.48) a leaked token that pulls the same real workspaces Docs pulls never passes the
// distinct-workspace line, but its pulls add to Docs': a second whole sweep in the same minute
// passes Track's workspace count plus the margin and raises the WARN at once. One sweep plus a
// few retries stays under it.
func TestServiceMembers_SecondSweep_WarnsOnTotalPulls(t *testing.T) {
	d := testutil.New(t)
	for i := 0; i < 8; i++ { // enough workspaces that a second sweep outruns the margin's floor of 5
		d.Workspace(t)
	}
	ids, err := member.NewStore(d.Pool).ListWorkspaceIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	minute := time.Date(2026, 12, 1, 9, 32, 0, 0, time.UTC)
	_, chain := meteredChain(d, minute.Add(5*time.Second))
	logs := captureLogs(t)

	for _, id := range ids { // Docs' sweep
		pull(t, chain, id)
	}
	for _, id := range ids[:3] { // and three retries
		pull(t, chain, id)
	}
	if out := logs.String(); strings.Contains(out, "service member pull burst") {
		t.Fatalf("one sweep plus a few retries raised the burst warning: %s", out)
	}
	for _, id := range ids { // a second puller sweeping the same real workspaces
		pull(t, chain, id)
	}
	out := logs.String()
	if strings.Count(out, `"msg":"service member pull burst"`) != 1 {
		t.Fatalf("a second whole sweep in one minute: want exactly one burst warning, got: %s", out)
	}
	if !strings.Contains(out, `"level":"WARN"`) || !strings.Contains(out, `"workspaces":`+strconv.Itoa(len(ids))) {
		t.Fatalf("burst line is not a WARN with the distinct-workspace count: %s", out)
	}
}
