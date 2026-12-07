package manager_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/manager"
)

// What the inventory tells an operator.
func TestInventoryReportsTheLatestSync(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	h := newSyncHarness(t, up)
	if inv := h.inventory(); inv.LastSync != nil {
		t.Fatalf("no sync has run: %+v", inv.LastSync)
	}
	h.pool.Sync(context.Background())
	if ls := h.inventory().LastSync; ls == nil || !ls.OK || ls.Error != "" || ls.At.IsZero() {
		t.Fatalf("after a good sync: %+v", ls)
	}
	up.setListStatus(http.StatusInternalServerError)
	h.pool.Sync(context.Background())
	ls := h.inventory().LastSync
	if ls == nil || ls.OK || ls.Error == "" {
		t.Fatalf("after a failed listing: %+v", ls)
	}
	if strings.Contains(ls.Error, "boom") {
		t.Fatalf("the response body leaked into the inventory: %q", ls.Error)
	}
	up.setListStatus(0)
	up.setWorkspaces()
	h.pool.Sync(context.Background())
	if ls := h.inventory().LastSync; ls == nil || ls.OK || !strings.Contains(ls.Error, "no workspace") {
		t.Fatalf("an empty listing is a failure: %+v", ls)
	}
}

func getStatus(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 512)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

// readiness is /readyz's status code, and its status and reason.
func readiness(t *testing.T, url string) (code int, status, reason string) {
	t.Helper()
	code, body := getStatus(t, url+"/readyz")
	var v struct{ Status, Reason string }
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("/readyz = %d %q: %v", code, body, err)
	}
	return code, v.Status, v.Reason
}

// /readyz says the manager is degraded while no listing succeeded within
// three sync intervals, and stays 200: a pod must reach the manager anyway.
func TestReadyzSaysDegradedWithoutARecentSync(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	h := newSyncHarness(t, up, func(c *manager.Config) { c.SyncInterval = 10 * time.Second })
	clock := h.withClock()
	status := func(what string) string {
		t.Helper()
		code, s, reason := readiness(t, h.podAPI.URL)
		if code != http.StatusOK {
			t.Fatalf("%s: readyz %d", what, code)
		}
		if s == "degraded" && reason == "" {
			t.Fatalf("%s: degraded without a reason", what)
		}
		return s
	}

	if s := status("before the first sync"); s != "degraded" {
		t.Fatalf("before the first sync: %s", s)
	}
	h.pool.Sync(context.Background())
	if s := status("after a sync"); s != "ok" {
		t.Fatalf("after a sync: %s", s)
	}

	clock.advance(25 * time.Second)
	if s := status("within three intervals"); s != "ok" {
		t.Fatalf("within three intervals: %s", s)
	}
	// An empty listing is a failed sync but does not degrade the manager
	// before the window ends.
	up.setWorkspaces()
	h.pool.Sync(context.Background())
	if s := status("one empty listing"); s != "ok" {
		t.Fatalf("one empty listing: %s", s)
	}
	clock.advance(6 * time.Second)
	if s := status("no success for three intervals"); s != "degraded" {
		t.Fatalf("no success for three intervals: %s", s)
	}
	up.setWorkspaces(wsA)
	h.pool.Sync(context.Background())
	if s := status("after recovering"); s != "ok" {
		t.Fatalf("after recovering: %s", s)
	}
}

func TestReadyzIsOKAfterTheFirstSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	if code, s, _ := readiness(t, h.podAPI.URL); code != http.StatusOK || s != "ok" {
		t.Fatalf("after the first sync: readyz %d %s", code, s)
	}
}

func TestInventoryReportsLeaseAgeAndUpstreamHealth(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	clock := h.withClock()
	if age := h.inventory().OldestLeaseAgeSeconds; age != 0 {
		t.Fatalf("no lease: age %d", age)
	}
	pod := h.newPod("pool-0")
	leaseOne(t, h, pod, "t1")
	clock.advance(90 * time.Second)
	if age := h.inventory().OldestLeaseAgeSeconds; age < 90 || age > 100 {
		t.Fatalf("oldest lease age %d, want about 90", age)
	}

	h.pool.HeartbeatOnce(context.Background())
	eventually(t, "the upstream heartbeat to be recorded", func() bool {
		ws := h.inventory().Workspaces
		return len(ws) == 1 && ws[0].Upstream != nil && ws[0].Upstream.OK && ws[0].Upstream.Op == "heartbeat"
	})

	pod.report("t1", "complete")
	if age := h.inventory().OldestLeaseAgeSeconds; age != 0 {
		t.Fatalf("lease over: age %d", age)
	}
}

func TestInventoryReportsAFailedClaim(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	pod := h.newPod("pool-0")
	pod.start()
	h.upstream.intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/daemon/tasks/claim" {
			http.Error(w, "database is down", http.StatusInternalServerError)
			return true
		}
		return false
	})
	h.dispatch()
	ws := h.inventory().Workspaces
	if len(ws) != 1 || ws[0].Upstream == nil || ws[0].Upstream.OK || ws[0].Upstream.Op != "claim" || ws[0].Upstream.Error == "" {
		t.Fatalf("workspace upstream = %+v", ws)
	}
	if strings.Contains(ws[0].Upstream.Error, "database") {
		t.Fatalf("the response body leaked into the inventory: %q", ws[0].Upstream.Error)
	}
}

func TestPendingFailReportsShowInTheInventory(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	if n := h.inventory().PendingFailReports; n != 0 {
		t.Fatalf("pending %d", n)
	}
}

// A reload that changes nothing is not worth an Info line.
func TestUnchangedSyncLogsNoReload(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	h := newSyncHarness(t, up)
	const msg = "workspace configuration reloaded"
	h.pool.Sync(context.Background())
	if n := strings.Count(h.logs.String(), msg); n != 1 {
		t.Fatalf("the first sync adds a workspace and says so: %d lines\n%s", n, h.logs.String())
	}
	for range 3 {
		h.pool.Sync(context.Background())
	}
	if n := strings.Count(h.logs.String(), msg); n != 1 {
		t.Fatalf("unchanged syncs must stay quiet at Info: %d lines", n)
	}
	up.setWorkspaces(wsA, wsB)
	h.pool.Sync(context.Background())
	if n := strings.Count(h.logs.String(), msg); n != 2 {
		t.Fatalf("a real change is logged: %d lines", n)
	}
}

// workspaceNamed is the inventory's entry for a served workspace.
func workspaceNamed(t *testing.T, inv manager.Inventory, id string) manager.WorkspaceInfo {
	t.Helper()
	for _, w := range inv.Workspaces {
		if w.WorkspaceID == id {
			return w
		}
	}
	t.Fatalf("workspace %s is not in the inventory: %+v", id, inv.Workspaces)
	return manager.WorkspaceInfo{}
}

// The inventory and the dispatch page name a workspace as Multica does, and
// keep the runtime name members see apart.
func TestInventoryNamesAWorkspaceByItsMulticaName(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	up.setName(wsA, "Acme Platform")
	h := newSyncHarness(t, up)
	if _, err := h.pool.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := workspaceNamed(t, h.inventory(), wsA); w.Name != "Acme Platform" || w.RuntimeName != "Pool" {
		t.Fatalf("inventory names the workspace %q with runtime %q, want %q and %q", w.Name, w.RuntimeName, "Acme Platform", "Pool")
	}
	v := h.dispatchView()
	if len(v.Workspaces) != 1 || v.Workspaces[0].Name != "Acme Platform" || v.Workspaces[0].RuntimeName != "Pool" {
		t.Fatalf("dispatch view names %+v, want Acme Platform with runtime Pool", v.Workspaces)
	}
}

// A workspace renamed upstream shows its new name after the next sync, which
// is no change to its settings.
func TestSyncShowsARenamedWorkspace(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	up.setName(wsA, "Acme")
	h := newSyncHarness(t, up)
	if _, err := h.pool.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	up.setName(wsA, "Acme Renamed")
	if got := workspaceNamed(t, h.inventory(), wsA).Name; got != "Acme" {
		t.Fatalf("named %q before the sync, want Acme", got)
	}
	res, err := h.pool.Sync(context.Background())
	if err != nil || len(res.Added)+len(res.Removed)+len(res.Updated)+len(res.Unapplied) != 0 {
		t.Fatalf("sync after a rename: %+v, %v", res, err)
	}
	if w := workspaceNamed(t, h.inventory(), wsA); w.Name != "Acme Renamed" || w.RuntimeName != "Pool" {
		t.Fatalf("after the rename: name %q, runtime name %q", w.Name, w.RuntimeName)
	}
}

// A server that lists no name leaves the runtime name to stand for it.
func TestInventoryFallsBackToTheRuntimeNameWithoutAWorkspaceName(t *testing.T) {
	t.Parallel()
	up := newSyncMultica(t, wsA)
	up.setName(wsA, "")
	h := newSyncHarness(t, up)
	if _, err := h.pool.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := workspaceNamed(t, h.inventory(), wsA); w.Name != "Pool" || w.RuntimeName != "Pool" {
		t.Fatalf("name %q, runtime name %q, want both Pool", w.Name, w.RuntimeName)
	}
}
