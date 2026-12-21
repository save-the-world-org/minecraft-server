package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The lines Paper printed for the command bluemap on 21 Dec 2026, the bullet
// as it came out.
var blueMapStatus = []string{
	"[20:54:23 INFO]: BlueMap Status >",
	" ? 3 render-threads are running",
	" ",
	" ? map world is currently being updated",
	" ? progress: 36.883%",
	" ? remaining time: 4 hours",
	" ? updating region (8, -7)",
	" ",
}

func TestMapProgressReadsBlueMapsStatus(t *testing.T) {
	m := newMapProgress()
	at := time.Date(2026, 12, 21, 20, 54, 23, 0, time.UTC)
	m.now = func() time.Time { return at }
	if m.view() != nil {
		t.Fatal("a status before BlueMap said anything")
	}
	m.ask()
	for i, line := range blueMapStatus {
		if !m.read(line) {
			t.Errorf("%q, an answer to this process, would show in the console", line)
		}
		if i == 1 && m.read("[20:54:23 INFO]: TPS from last 1m, 5m, 15m: 20.0, 20.0, 20.0") {
			t.Error("Paper's own line between BlueMap's was taken as BlueMap's")
		}
	}
	if m.read("[20:54:24 INFO]: Done (53.589s)! For help, type \"help\"") {
		t.Error("a line after the status was kept out of the console")
	}
	if m.view() != nil {
		t.Fatal("a status shown before it is whole")
	}
	at = at.Add(mapStatusTakes + time.Second)
	v := m.view()
	if v == nil || v.Threads != 3 || !v.Drawing || v.Percent != 36.883 || v.Remaining != "4 hours" || v.Region != "8, -7" || v.RegionZ != -7 {
		t.Fatalf("read as %+v", v)
	}

	// A person who types bluemap sees the answer.
	at = at.Add(time.Minute)
	if m.read(blueMapStatus[0]) || m.read(" • 1 render-thread is running") {
		t.Error("a person's own bluemap was kept out of the console")
	}
	at = at.Add(mapStatusTakes + time.Second)
	if v := m.view(); v.Drawing || v.Threads != 1 {
		t.Fatalf("a map that is up to date read as %+v", v)
	}
	// An old status is not shown, and none once Paper has stopped.
	at = at.Add(4 * time.Minute)
	if m.view() != nil {
		t.Fatal("a status four minutes old is shown")
	}
	at = at.Add(-4 * time.Minute)
	m.gone()
	if m.view() != nil {
		t.Fatal("a status after Paper stopped")
	}
}

func TestTheAdminPageShowsHowFarTheMapIsDrawn(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	if page := call(a, "GET", "/admin", nil, "Bearer").Body.String(); !strings.Contains(page, `id="map" class="cost" hidden`) {
		t.Fatal("the map's box shows with the map off")
	}
	a.s.webMap.on = true
	a.s.mapDrawn.ask()
	for _, line := range blueMapStatus {
		a.s.mapDrawn.read(line)
	}
	a.s.mapDrawn.started = a.s.mapDrawn.started.Add(-time.Minute)
	page := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	for _, want := range []string{"Drawing: 36.9%, about 4 hours left.", `<progress id="map-bar" max="100" value="36.883">`, "3 drawing threads · now on region 8, -7"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
	w := call(a, "GET", "/admin/players.json", nil, "Bearer", "Accept: application/json")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"map":{"threads":3,"drawing":true,"percent":36.883`) {
		t.Fatalf("players.json: %d %s", w.Code, w.Body.String())
	}
}
