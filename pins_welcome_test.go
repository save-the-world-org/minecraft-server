package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPinsAreCheckedAndWrittenAsBlueMapMarkerSets(t *testing.T) {
	for _, bad := range []string{`{}`, `[{"id":"Signs","label":"x","pins":[]}]`, `[{"id":"a","label":"","pins":[]}]`,
		`[{"id":"a","label":"A","pins":[{"label":"","x":1,"y":2,"z":3}]}]`, `[{"id":"a","label":"A","pins":[{"label":"far","x":40000000,"y":2,"z":3}]}]`,
		`[{"id":"a","label":"A","pins":[]},{"id":"a","label":"B","pins":[]}]`} {
		if _, err := readPins([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
	sets, err := readPins([]byte(`[{"id":"signs","label":"Signs","far":2000,"pins":[{"label":"Dad's <house>","detail":"line one\nline \"two\"","x":-10,"y":70,"z":5}]}]`))
	if err != nil {
		t.Fatal(err)
	}
	hocon := strings.Join(markerSets(sets), "\n")
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	for _, want := range []string{`"signs": {`, `label: "Signs"`, `"signs-0": {`, `type: "poi"`, `position: { x: -10.5, y: 70, z: 5.5 }`,
		"label: " + q(`Dad's <house>`), "detail: " + q(`<b>Dad&#39;s &lt;house&gt;</b><br>line one<br>line &#34;two&#34;`), "max-distance: 2000"} {
		if !strings.Contains(hocon, want) {
			t.Errorf("no %s in\n%s", want, hocon)
		}
	}
}

func TestTheAdminAPIPutsPinsOnTheMap(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	a.s.webMap.on = true
	body := `[{"id":"places","label":"Places","pins":[{"label":"The castle","x":100,"y":80,"z":-200}]}]`
	w := callBody(a, "POST", "/admin/map/pins", body, "Bearer", "Accept: application/json")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Saved 1 pins in 1 sets") {
		t.Fatalf("pins answered %d %s", w.Code, w.Body.String())
	}
	conf := read(t, a.s.serverDir, "plugins/BlueMap/maps/world.conf")
	if !strings.Contains(conf, `"places-0": {`) || !strings.Contains(conf, `label: "The castle"`) || !strings.Contains(conf, "render-mask") {
		t.Fatalf("world.conf:\n%s", conf)
	}
	// Written again on every start, from the file a snapshot carries.
	if !exists(a.s.serverDir, pinsFile) {
		t.Fatal("the pins are not kept beside BlueMap's settings")
	}
	if err := a.s.webMap.writeSettings(a.s.serverDir); err != nil || strings.Count(read(t, a.s.serverDir, "plugins/BlueMap/maps/world.conf"), "marker-sets") != 1 {
		t.Fatalf("written again: %v", err)
	}
	if w := callBody(a, "POST", "/admin/map/pins", `[{"id":"x"}]`, "Bearer", "Accept: application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad pins answered %d", w.Code)
	}
}

func TestAWelcomeIsShownOnceOnTheNextJoin(t *testing.T) {
	w := newWelcomes(t.TempDir() + "/welcome.json")
	w.set("Kid_Name", "Welcome home")
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	if w.saw("[09:00:00 INFO]: Someone joined the game", now) != nil || w.saw("[09:00:00 INFO]: kid_name left the game", now) != nil {
		t.Fatal("a welcome for someone else, or on leaving")
	}
	v := w.saw("[09:00:00 INFO]: kid_name joined the game", now)
	if v == nil || v.Name != "kid_name" || v.Message != "Welcome home" {
		t.Fatalf("welcome: %+v", v)
	}
	if w.saw("[09:05:00 INFO]: kid_name joined the game", now) != nil {
		t.Fatal("shown twice")
	}
	if l := newWelcomes(w.path).list(); len(l) != 1 || l[0].Done.IsZero() {
		t.Fatalf("after a restart: %+v", l)
	}
	all := strings.Join(v.commands(), "\n")
	for _, want := range []string{`title kid_name title {"text":"Welcome home","color":"gold","bold":true}`, "summon minecraft:firework_rocket ~3 ~1 ~0", `tellraw @a {"text":"Welcome home, kid_name!"`, "playsound minecraft:ui.toast.challenge_complete"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %s in\n%s", want, all)
		}
	}
}

func TestTheAdminPageSetsAWelcome(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	w := call(a, "POST", "/admin/welcome", url.Values{"name": {"Kid_Name"}, "message": {"G'day, welcome home"}}, "Bearer", "Accept: application/json")
	if w.Code != http.StatusOK {
		t.Fatalf("welcome answered %d %s", w.Code, w.Body.String())
	}
	if page := call(a, "GET", "/admin", nil, "Bearer").Body.String(); !strings.Contains(page, "Kid_Name · “G&#39;day, welcome home”") || !strings.Contains(page, "waiting") {
		t.Fatal("the page does not list the welcome")
	}
	if w := call(a, "POST", "/admin/welcome", url.Values{"name": {"x y"}}, "Bearer", "Accept: application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad name answered %d", w.Code)
	}
	call(a, "POST", "/admin/welcome", url.Values{"name": {"kid_name"}, "drop": {"true"}}, "Bearer", "Accept: application/json")
	if len(a.s.welcomes.list()) != 0 {
		t.Fatal("not dropped")
	}
}

// callBody sends a raw body, as the pins are sent.
func callBody(a *admin, method, path, body string, with ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://minecraft.example.com"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for _, h := range with {
		if h == "Bearer" {
			h = "Authorization: Bearer " + testToken
		}
		name, value, _ := strings.Cut(h, ": ")
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}
