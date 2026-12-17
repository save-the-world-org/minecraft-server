package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestsAreHeldInTheModeSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guests.json")
	g := newGuests(path)
	ops := []string{"Owner"}
	join := func(n string) string { return strings.Join(g.saw("[09:36:50 INFO]: "+n+" joined the game", ops), "|") }

	// Off: nobody is touched.
	if got := join("Guest"); got != "" {
		t.Fatalf("with no mode set, a join sent %q", got)
	}
	// Turning it on reaches the guest already online, never the operator.
	join("Owner")
	lines, err := g.setMode("adventure", ops)
	if err != nil || strings.Join(lines, "|") != "gamemode adventure Guest" {
		t.Fatalf("setMode: %v %q", err, lines)
	}
	if got := join("Late"); got != "gamemode adventure Late" {
		t.Errorf("a guest who joined was sent %q", got)
	}
	if got := join("owner"); got != "" {
		t.Errorf("an operator was sent %q", got)
	}
	// A builder is put in survival, now and when they join.
	if lines, _ := g.setBuilder("late", true, ops); strings.Join(lines, "|") != "gamemode survival Late" {
		t.Errorf("a new builder online was sent %q", lines)
	}
	if lines, _ := g.setBuilder("Late", false, ops); strings.Join(lines, "|") != "gamemode adventure Late" {
		t.Errorf("a builder no more was sent %q", lines)
	}
	// Nobody can type a join line, and a player who left is not online.
	for _, line := range []string{
		"[09:36:50 INFO]: <Guest> Owner joined the game",
		"[09:36:50 INFO]: [Not Secure] <Guest> X joined the game",
		"[09:36:50 INFO]: X joined the game; stop",
	} {
		if got := g.saw(line, ops); got != nil {
			t.Errorf("%q sent %q", line, got)
		}
	}
	g.saw("[09:40:02 INFO]: Guest left the game", ops)
	if _, _, online := g.view(); strings.Join(online, ",") != "Late,owner" {
		t.Errorf("online: %v", online)
	}
	// The setting outlives the process; a mode that is not one is refused.
	g.setBuilder("Friend", true, ops)
	if kept := newGuests(path); kept.Mode != "adventure" || strings.Join(kept.Builders, ",") != "Friend" {
		t.Errorf("read back: %+v", kept)
	}
	if _, err := g.setMode("creative", ops); err != errGuestMode {
		t.Errorf("creative: %v", err)
	}
	// Off again: the guests online go back to survival.
	if lines, _ := g.setMode("off", ops); strings.Join(lines, "|") != "gamemode survival Late" {
		t.Errorf("turning it off sent %q", lines)
	}
}

func TestAdminGuestsAndAllowListSwitch(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	write(t, a.s.serverDir, "ops.json", `[{"uuid":"1","name":"Owner","level":4}]`)
	a.s.guests.saw("[09:36:50 INFO]: Guest joined the game", nil)

	for _, on := range []string{"true", "false"} {
		if w := call(a, "POST", "/admin/allow-list", url.Values{"on": {on}}, "Bearer"); w.Code != http.StatusSeeOther {
			t.Errorf("allow-list on=%s answered %d", on, w.Code)
		}
	}
	if w := call(a, "POST", "/admin/allow-list", url.Values{"on": {"maybe"}}, "Bearer"); w.Code != http.StatusBadRequest {
		t.Errorf("allow-list on=maybe answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/guests", url.Values{"mode": {"creative"}}, "Bearer"); w.Code != http.StatusBadRequest {
		t.Errorf("a mode that is not one answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/guests", url.Values{"mode": {"spectator"}}, "Bearer"); w.Code != http.StatusSeeOther {
		t.Errorf("guests answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/players/builder", url.Values{"name": {"Guest"}}, "Bearer"); w.Code != http.StatusSeeOther {
		t.Errorf("builder answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/players/builder", url.Values{"name": {"bad name"}}, "Bearer"); w.Code != http.StatusBadRequest {
		t.Errorf("a bad builder name answered %d", w.Code)
	}
	if got := sent.String(); got != "whitelist on\nwhitelist off\ngamemode spectator Guest\ngamemode survival Guest\n" {
		t.Fatalf("the server was sent %q", got)
	}
	var p players
	json.Unmarshal(call(a, "GET", "/admin/players.json", nil, "Bearer").Body.Bytes(), &p)
	if p.GuestMode != "spectator" || strings.Join(p.Builders, ",") != "Guest" || strings.Join(p.Online, ",") != "Guest" {
		t.Errorf("players.json: %+v", p)
	}
	html := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	for _, want := range []string{"<b>spectator</b>", "Turn the allow list off", `action="/admin/players/unbuilder"`, `Online now: <b id="online">Guest</b>`} {
		if !strings.Contains(html, want) {
			t.Errorf("the admin page lacks %q", want)
		}
	}

	// The setting is kept while the server is not running; nothing is sent.
	a.s.st.set("starting", "")
	a.s.console.detach()
	if w := call(a, "POST", "/admin/guests", url.Values{"mode": {"adventure"}}, "Bearer"); w.Code != http.StatusSeeOther {
		t.Errorf("guests while starting answered %d", w.Code)
	}
	if mode, _, _ := a.s.guests.view(); mode != "adventure" {
		t.Errorf("the mode kept is %q", mode)
	}
}
