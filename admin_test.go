package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Not a secret: a made-up token for the tests.
const testToken = "test-token-of-24-chars!!"

// testAdmin is an admin page over a server that no Paper runs under. Its
// console writes to the buffer it returns, as if Paper were running.
func testAdmin(t *testing.T, token string) (*admin, *bytes.Buffer) {
	t.Helper()
	os.Unsetenv("ALLOW_PLAYERS")
	s := newServer(&status{DataDir: t.TempDir()}, time.Hour, 4)
	s.backups.free = func(string) (uint64, error) { return 1 << 40, nil }
	sent := &bytes.Buffer{}
	s.console.attach(sent)
	s.st.set("running", "")
	return newAdmin(s, token), sent
}

// call sends one request to the admin page. Each of with is a header as
// "Name: value"; "Bearer" alone stands for the right bearer token.
func call(a *admin, method, path string, form url.Values, with ...string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, "https://minecraft.example.com"+path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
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

func TestAdminIsOffWithoutAToken(t *testing.T) {
	for _, token := range []string{"", "fifteen-chars-.", "   short   "} {
		a, sent := testAdmin(t, token)
		if a.on() {
			t.Errorf("ADMIN_TOKEN=%q turned the admin page on", token)
		}
		for _, route := range []string{"GET /admin", "POST /admin/login", "GET /admin/players.json", "GET /admin/backups.json",
			"POST /admin/command", "POST /admin/players/allow", "POST /admin/backups", "POST /admin/backups/now", "DELETE /admin", "GET /admin/"} {
			method, path, _ := strings.Cut(route, " ")
			// Even the short token itself opens nothing.
			w := call(a, method, path, url.Values{"token": {token}, "name": {"Ada"}, "command": {"list"}}, "Authorization: Bearer "+token)
			if w.Code != http.StatusNotFound {
				t.Errorf("ADMIN_TOKEN=%q: %s answered %d", token, route, w.Code)
			}
		}
		if sent.Len() != 0 {
			t.Errorf("ADMIN_TOKEN=%q: a command reached the server", token)
		}
	}
	if a, _ := testAdmin(t, "sixteen-chars-.."); !a.on() {
		t.Error("a token of 16 characters did not turn the admin page on")
	}
}

func TestStatusPageSaysWhetherTheAdminPageIsOn(t *testing.T) {
	var off, on bytes.Buffer
	page.Execute(&off, &status{Phase: "running", Backup: &backupView{}})
	if !strings.Contains(off.String(), "off. To turn it on, set the secret variable ADMIN_TOKEN to 16 characters or more") {
		t.Errorf("with the admin page off, the status page says:\n%s", off.String())
	}
	at := time.Date(2026, 12, 11, 14, 5, 0, 0, time.UTC)
	page.Execute(&on, &status{Phase: "running", Admin: true, Backup: &backupView{Schedule: true, Every: "6h0m0s", Newest: &at, Note: "snapshot skipped: no room"}})
	for _, want := range []string{`href="/admin"`, "2026-12-11 14:05 UTC", "on, every 6h0m0s", "snapshot skipped: no room"} {
		if !strings.Contains(on.String(), want) {
			t.Errorf("the status page lacks %q:\n%s", want, on.String())
		}
	}
	raw, _ := json.Marshal(&status{Admin: true, Backup: &backupView{Schedule: true, Newest: &at}})
	if !strings.Contains(string(raw), `"admin":true`) || !strings.Contains(string(raw), `"backup":{"schedule":true,"newest":"2026-12-11T14:05:00Z"}`) {
		t.Errorf("status.json: %s", raw)
	}
}

func TestAdminSignIn(t *testing.T) {
	a, _ := testAdmin(t, testToken)

	w := call(a, "GET", "/admin", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/admin/login"`) || strings.Contains(w.Body.String(), "Allowed players") {
		t.Fatalf("not signed in, /admin answered %d:\n%s", w.Code, w.Body.String())
	}
	for _, route := range []string{"GET /admin/players.json", "GET /admin/backups.json", "POST /admin/command", "POST /admin/backups/now", "POST /admin/logout"} {
		method, path, _ := strings.Cut(route, " ")
		if w := call(a, method, path, url.Values{"command": {"list"}}); w.Code != http.StatusUnauthorized {
			t.Errorf("not signed in, %s answered %d", route, w.Code)
		}
	}

	w = call(a, "POST", "/admin/login", url.Values{"token": {"not-the-token-at-all"}})
	if w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
		t.Fatalf("a wrong token answered %d with %d cookies", w.Code, len(w.Result().Cookies()))
	}

	w = call(a, "POST", "/admin/login", url.Values{"token": {testToken}})
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("the right token answered %d with %d cookies", w.Code, len(cookies))
	}
	c := cookies[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/admin" {
		t.Errorf("the cookie: %+v", c)
	}
	if len(c.Value) != 64 || strings.Contains(c.Value, testToken) || strings.Contains(w.Body.String(), testToken) {
		t.Errorf("the cookie should hold a random session id and never the token: %q", c.Value)
	}
	session := "Cookie: " + c.Name + "=" + c.Value

	w = call(a, "GET", "/admin", nil, session)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Allowed players") || strings.Contains(w.Body.String(), testToken) {
		t.Fatalf("signed in, /admin answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin/players.json", nil, session); w.Code != http.StatusOK {
		t.Errorf("signed in, players.json answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin/players.json", nil, "Cookie: "+c.Name+"="+strings.Repeat("0", 64)); w.Code != http.StatusUnauthorized {
		t.Errorf("a made-up session answered %d", w.Code)
	}
	// The token itself is not a session.
	if w := call(a, "GET", "/admin/players.json", nil, "Cookie: "+c.Name+"="+testToken); w.Code != http.StatusUnauthorized {
		t.Errorf("the token as a cookie answered %d", w.Code)
	}

	// A script signs in with the token as a bearer.
	if w := call(a, "GET", "/admin/players.json", nil, "Bearer"); w.Code != http.StatusOK {
		t.Errorf("the bearer token answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin", nil, "Bearer"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Allowed players") {
		t.Errorf("the bearer token on /admin answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin/players.json", nil, "Authorization: Bearer "+testToken+"x"); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong bearer token answered %d", w.Code)
	}

	// A session ends when it is signed out, and after 12 hours.
	if w := call(a, "POST", "/admin/logout", url.Values{}, session); w.Code != http.StatusSeeOther {
		t.Errorf("signing out answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin/players.json", nil, session); w.Code != http.StatusUnauthorized {
		t.Errorf("a signed-out session answered %d", w.Code)
	}
	later := time.Now()
	a.now = func() time.Time { return later }
	old := a.newSession()
	later = later.Add(sessionLife + time.Second)
	if w := call(a, "GET", "/admin/players.json", nil, "Cookie: "+sessionCookie+"="+old); w.Code != http.StatusUnauthorized {
		t.Errorf("a session older than 12 hours answered %d", w.Code)
	}
}

func TestAdminLocksOutAfterFiveWrongTokens(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	wrong := url.Values{"token": {"wrong-wrong-wrong-wrong"}}
	right := url.Values{"token": {testToken}}

	// Four wrong and then the right one: no lockout, and the count starts again.
	for range 4 {
		call(a, "POST", "/admin/login", wrong)
	}
	if w := call(a, "POST", "/admin/login", right); w.Code != http.StatusSeeOther {
		t.Fatalf("the right token after four wrong ones answered %d", w.Code)
	}
	// Five wrong from any mix of callers, form and bearer.
	for i := range 5 {
		var w *httptest.ResponseRecorder
		if i%2 == 0 {
			w = call(a, "POST", "/admin/login", wrong)
		} else {
			w = call(a, "GET", "/admin/players.json", nil, "Authorization: Bearer wrong-wrong-wrong-wrong")
		}
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong token %d answered %d", i+1, w.Code)
		}
	}
	w := call(a, "POST", "/admin/login", right)
	if w.Code != http.StatusTooManyRequests || len(w.Result().Cookies()) != 0 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("the right token during the lockout answered %d", w.Code)
	}
	if w := call(a, "GET", "/admin/players.json", nil, "Bearer"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("the bearer token during the lockout answered %d", w.Code)
	}
	now = now.Add(lockout - time.Second)
	if w := call(a, "POST", "/admin/login", right); w.Code != http.StatusTooManyRequests {
		t.Fatalf("59 seconds on, the right token answered %d", w.Code)
	}
	now = now.Add(2 * time.Second)
	if w := call(a, "POST", "/admin/login", right); w.Code != http.StatusSeeOther {
		t.Fatalf("after a minute, the right token answered %d", w.Code)
	}
}

func TestAdminRefusesAPostFromAnotherSite(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	list := url.Values{"command": {"list"}}
	for _, origin := range []string{"https://evil.example.net", "null", "https://minecraft.example.com.evil.example.net", "http://other:8080"} {
		if w := call(a, "POST", "/admin/command", list, "Bearer", "Origin: "+origin); w.Code != http.StatusForbidden {
			t.Errorf("a POST with Origin %s answered %d", origin, w.Code)
		}
		if w := call(a, "POST", "/admin/login", url.Values{"token": {testToken}}, "Origin: "+origin); w.Code != http.StatusForbidden {
			t.Errorf("a sign-in with Origin %s answered %d", origin, w.Code)
		}
	}
	if sent.Len() != 0 {
		t.Fatalf("a command from another site reached the server: %q", sent.String())
	}
	if w := call(a, "POST", "/admin/command", list, "Bearer", "Origin: https://minecraft.example.com"); w.Code != http.StatusSeeOther {
		t.Errorf("a POST from the page's own origin answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/command", list, "Bearer"); w.Code != http.StatusSeeOther {
		t.Errorf("a POST with no Origin answered %d", w.Code)
	}
	if sent.String() != "list\nlist\n" {
		t.Errorf("the server was sent %q", sent.String())
	}
}

// Behind the platform's edge the request reaches the server under an
// internal address, while the browser's Origin names the public one.
func TestAdminSignInBehindTheEdge(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	signIn := url.Values{"token": {testToken}}
	behind := func(with ...string) int {
		r := httptest.NewRequest("POST", "http://minecraft-server.internal:8080/admin/login", strings.NewReader(signIn.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "https://minecraft.example.com")
		for _, h := range with {
			name, value, _ := strings.Cut(h, ": ")
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Code
	}
	if c := behind("Sec-Fetch-Site: same-origin"); c != http.StatusSeeOther {
		t.Errorf("a browser's own sign-in behind the edge answered %d", c)
	}
	if c := behind("X-Forwarded-Host: minecraft.example.com"); c != http.StatusSeeOther {
		t.Errorf("a sign-in forwarded for the page's host answered %d", c)
	}
	if c := behind(); c != http.StatusForbidden {
		t.Errorf("a sign-in whose Origin names neither host answered %d", c)
	}
	if c := behind("Sec-Fetch-Site: cross-site", "X-Forwarded-Host: minecraft.example.com"); c != http.StatusForbidden {
		t.Errorf("a sign-in the browser calls cross-site answered %d", c)
	}
	if c := behind("Sec-Fetch-Site: same-site", "X-Forwarded-Host: minecraft.example.com"); c != http.StatusForbidden {
		t.Errorf("a sign-in from a sibling site answered %d", c)
	}
}

func TestAdminPlayers(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	for _, bad := range []string{"", "bad name", "Ada\nstop", "Ada;stop", "seventeen_letters", "Ad@", "Ada stop"} {
		for _, action := range []string{"allow", "remove", "op", "deop"} {
			if w := call(a, "POST", "/admin/players/"+action, url.Values{"name": {bad}}, "Bearer"); w.Code != http.StatusBadRequest {
				t.Errorf("%s %q answered %d", action, bad, w.Code)
			}
		}
	}
	if w := call(a, "POST", "/admin/players/ban", url.Values{"name": {"Ada"}}, "Bearer"); w.Code != http.StatusNotFound {
		t.Errorf("an action that is not one answered %d", w.Code)
	}
	if sent.Len() != 0 {
		t.Fatalf("a bad name reached the server: %q", sent.String())
	}
	for action, section := range map[string]string{"allow": "#players", "remove": "#players", "op": "#operators", "deop": "#operators"} {
		if w := call(a, "POST", "/admin/players/"+action, url.Values{"name": {" Ada_2 "}}, "Bearer"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin?after=1"+section {
			t.Errorf("%s answered %d to %s", action, w.Code, w.Header().Get("Location"))
		}
	}
	got := strings.Split(strings.TrimSpace(sent.String()), "\n")
	slices.Sort(got)
	if strings.Join(got, ",") != "deop Ada_2,op Ada_2,whitelist add Ada_2,whitelist remove Ada_2" {
		t.Fatalf("the server was sent %q", got)
	}
	// What was sent shows with the log lines, for the page.
	if lines := strings.Join(a.s.logs.tail(), "|"); !strings.Contains(lines, "> whitelist add Ada_2") {
		t.Errorf("the log lines: %s", lines)
	}

	// A script gets JSON.
	w := call(a, "POST", "/admin/players/allow", url.Values{"name": {"Bob"}}, "Bearer", "Accept: application/json")
	var out answer
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || !out.OK || out.Message == "" {
		t.Errorf("as JSON, allow answered %d %s", w.Code, w.Body.String())
	}
	w = call(a, "POST", "/admin/players/allow", url.Values{"name": {"bad name"}}, "Bearer", "Accept: application/json")
	out = answer{}
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusBadRequest || out.OK || out.Error == "" {
		t.Errorf("as JSON, a bad name answered %d %s", w.Code, w.Body.String())
	}

	// The lists are read from the files Paper keeps.
	write(t, a.s.serverDir, "whitelist.json", `[{"uuid":"1","name":"Ada"},{"uuid":"2","name":"Bob"}]`)
	write(t, a.s.serverDir, "ops.json", `[{"uuid":"1","name":"Ada","level":4}]`)
	write(t, a.s.serverDir, "server.properties", "motd=x\nwhite-list=false\n")
	t.Setenv("ALLOW_PLAYERS", "Ada")
	var p players
	json.Unmarshal(call(a, "GET", "/admin/players.json", nil, "Bearer").Body.Bytes(), &p)
	if strings.Join(p.Allowed, ",") != "Ada,Bob" || strings.Join(p.Operators, ",") != "Ada" || !p.AllowEnv || !p.AllowOff || p.Phase != "running" || len(p.Log) == 0 {
		t.Errorf("players.json: %+v", p)
	}
	html := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	for _, want := range []string{"ALLOW_PLAYERS is set", "brought back to that setting on every start", "The allow list is off", "&gt; whitelist add Ada_2", `value="Bob"`} {
		if !strings.Contains(html, want) {
			t.Errorf("the admin page lacks %q", want)
		}
	}
	os.Unsetenv("ALLOW_PLAYERS")
	write(t, a.s.serverDir, "server.properties", "motd=x\nwhite-list=true\n")
	html = call(a, "GET", "/admin", nil, "Bearer").Body.String()
	if strings.Contains(html, "ALLOW_PLAYERS is set") || strings.Contains(html, "The allow list is off") {
		t.Error("the admin page warns of ALLOW_PLAYERS or of an allow list that is off, and neither is so")
	}
}

func TestAdminCommandGuard(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	for _, refused := range []string{"stop", "/stop", "  STOP  ", "stop now", "Stop\n", "minecraft:stop", "restart", "", "   ", "\r\n",
		"say " + strings.Repeat("x", maxCommand-3)} {
		w := call(a, "POST", "/admin/command", url.Values{"command": {refused}}, "Bearer", "Accept: application/json")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%.20q answered %d", refused, w.Code)
		}
		if strings.Contains(strings.ToLower(refused), "stop") && !strings.Contains(w.Body.String(), "the platform restarts it") {
			t.Errorf("%q was refused with %s", refused, w.Body.String())
		}
	}
	if sent.Len() != 0 {
		t.Fatalf("a refused command reached the server: %q", sent.String())
	}
	for typed, want := range map[string]string{
		"list":                           "list\n",
		"/say stop the\r\nstop\nmachine": "say stop thestopmachine\n", // one line, never two commands
		"say " + strings.Repeat("y", maxCommand-4): "say " + strings.Repeat("y", maxCommand-4) + "\n",
	} {
		sent.Reset()
		if w := call(a, "POST", "/admin/command", url.Values{"command": {typed}}, "Bearer"); w.Code != http.StatusSeeOther || sent.String() != want {
			t.Errorf("%.20q answered %d and sent %.40q", typed, w.Code, sent.String())
		}
	}
}

func TestAdminCommandsOnlyWhileRunning(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	for _, phase := range []string{"fetching", "waiting", "starting", "restoring", "stopping", "stopped", "failed"} {
		a.s.st.set(phase, "")
		for path, form := range map[string]url.Values{
			"/admin/command":       {"command": {"list"}},
			"/admin/players/allow": {"name": {"Ada"}},
			"/admin/players/deop":  {"name": {"Ada"}},
		} {
			w := call(a, "POST", path, form, "Bearer", "Accept: application/json")
			var out answer
			json.Unmarshal(w.Body.Bytes(), &out)
			if w.Code != http.StatusConflict || !strings.Contains(out.Error, "The server is "+phase) {
				t.Errorf("while %s, %s answered %d %s", phase, path, w.Code, w.Body.String())
			}
		}
	}
	// Running by the phase, and the process gone a moment ago.
	a.s.st.set("running", "")
	a.s.console.detach()
	if w := call(a, "POST", "/admin/command", url.Values{"command": {"list"}}, "Bearer"); w.Code != http.StatusConflict {
		t.Errorf("with no process, a command answered %d", w.Code)
	}
	if sent.Len() != 0 {
		t.Fatalf("a command reached the server: %q", sent.String())
	}
}

func TestAdminBackups(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	b := a.s.backups
	a.s.st.set("failed", "") // no Paper: a snapshot archives the folder as it is
	write(t, a.s.serverDir, "world/level.dat", "the world")
	write(t, filepath.Dir(b.dir), "secret.tar.gz", "not a snapshot")

	// Back up now answers at once; the snapshot shows in backups.json.
	if w := call(a, "POST", "/admin/backups/now", url.Values{}, "Bearer", "Accept: application/json"); w.Code != http.StatusAccepted {
		t.Fatalf("back up now answered %d %s", w.Code, w.Body.String())
	}
	until(t, "the snapshot", func() bool { return len(b.list()) == 1 && b.mu.TryLock() })
	b.mu.Unlock()
	var list backupList
	json.Unmarshal(call(a, "GET", "/admin/backups.json", nil, "Bearer").Body.Bytes(), &list)
	if len(list.Snapshots) != 1 || list.Snapshots[0].Size == 0 || !list.Schedule || list.Keep != 4 || !strings.Contains(list.Note, "snapshot taken") {
		t.Fatalf("backups.json: %+v", list)
	}
	name := list.Snapshots[0].Name

	// Download: the file, and nothing that is not a snapshot's name.
	w := call(a, "GET", "/admin/backups/"+name, nil, "Bearer")
	onDisk, _ := os.ReadFile(filepath.Join(b.dir, name))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), onDisk) || !strings.Contains(w.Header().Get("Content-Disposition"), name) {
		t.Fatalf("download answered %d with %d bytes", w.Code, w.Body.Len())
	}
	if w := call(a, "GET", "/admin/backups/"+name, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("download, not signed in, answered %d", w.Code)
	}
	for _, bad := range []string{"..%2Fsecret.tar.gz", "..%2Fserver%2Fworld%2Flevel.dat", "secret.tar.gz", "20200101T000000Z.tar.gz", name + ".partial", "%2Fetc%2Fpasswd"} {
		if w := call(a, "GET", "/admin/backups/"+bad, nil, "Bearer"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "not a snapshot") {
			t.Errorf("download of %s answered %d", bad, w.Code)
		}
		if w := call(a, "POST", "/admin/backups/"+bad+"/delete", url.Values{}, "Bearer"); w.Code != http.StatusNotFound {
			t.Errorf("delete of %s answered %d", bad, w.Code)
		}
		if w := call(a, "POST", "/admin/backups/"+bad+"/restore", url.Values{}, "Bearer"); w.Code != http.StatusNotFound {
			t.Errorf("restore of %s answered %d", bad, w.Code)
		}
	}
	if !exists(filepath.Dir(b.dir), "secret.tar.gz") || !exists(a.s.serverDir, "world/level.dat") {
		t.Fatal("a file outside the backups folder was deleted")
	}

	// Upload: the snapshot just downloaded, as a script sends it and as a browser form does.
	upload := func(body []byte, kind string, with ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "https://minecraft.example.com/admin/backups", bytes.NewReader(body))
		r.Header.Set("Content-Type", kind)
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, r)
		return rec
	}
	var out answer
	w = upload(onDisk, "application/gzip")
	if json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusCreated || !strings.HasSuffix(out.Name, "-uploaded.tar.gz") {
		t.Fatalf("upload answered %d %s", w.Code, w.Body.String())
	}
	if kept, _ := os.ReadFile(filepath.Join(b.dir, out.Name)); !bytes.Equal(kept, onDisk) {
		t.Fatal("the uploaded snapshot is not the bytes sent")
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, _ := mw.CreateFormFile("snapshot", "world.tar.gz")
	part.Write(onDisk)
	mw.Close()
	if w := upload(form.Bytes(), mw.FormDataContentType()); w.Code != http.StatusCreated {
		t.Fatalf("upload from a form answered %d %s", w.Code, w.Body.String())
	}
	if got := len(b.list()); got != 3 {
		t.Fatalf("%d snapshots after two uploads", got)
	}

	// What does not read as a snapshot is not kept, and neither is its partial file.
	hostile, _ := os.ReadFile(snapshotOf(t, filepath.Join(t.TempDir(), "h.tar.gz"), file("../escape", "x")))
	for what, body := range map[string][]byte{"not gzip": []byte("hello"), "a path above": hostile, "nothing": nil, "half a snapshot": onDisk[:len(onDisk)/2]} {
		if w := upload(body, "application/gzip"); w.Code != http.StatusBadRequest {
			t.Errorf("an upload of %s answered %d %s", what, w.Code, w.Body.String())
		}
	}
	a.limit = int64(len(onDisk) - 1)
	if w := upload(onDisk, "application/gzip"); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an upload over the limit answered %d %s", w.Code, w.Body.String())
	}
	entries, _ := os.ReadDir(b.dir)
	if len(entries) != 3 {
		t.Fatalf("the backups folder holds %d files after refused uploads", len(entries))
	}

	// Delete.
	if w := call(a, "POST", "/admin/backups/"+name+"/delete", url.Values{}, "Bearer"); w.Code != http.StatusSeeOther || exists(b.dir, name) {
		t.Errorf("delete answered %d", w.Code)
	}
	// Not while a snapshot or a restore is under way.
	b.mu.Lock()
	if w := call(a, "POST", "/admin/backups/"+out.Name+"/delete", url.Values{}, "Bearer"); w.Code != http.StatusConflict || !exists(b.dir, out.Name) {
		t.Errorf("delete during a snapshot answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/backups/now", url.Values{}, "Bearer"); w.Code != http.StatusConflict {
		t.Errorf("back up now during a snapshot answered %d", w.Code)
	}
	b.mu.Unlock()

	// Restore is for a server that is running or has exited, and nothing else.
	a.s.st.set("starting", "")
	if w := call(a, "POST", "/admin/backups/"+out.Name+"/restore", url.Values{}, "Bearer"); w.Code != http.StatusConflict {
		t.Errorf("restore while starting answered %d", w.Code)
	}
	a.s.st.set("running", "")
	go func() { <-a.s.restores }() // the supervisor, taking the request
	if w := call(a, "POST", "/admin/backups/"+out.Name+"/restore", url.Values{}, "Bearer", "Accept: application/json"); w.Code != http.StatusAccepted {
		t.Errorf("restore answered %d %s", w.Code, w.Body.String())
	}
}

// A chest with its items is one setblock tens of thousands of characters long.
func TestTheConsoleTakesAChestFullOfItems(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	item := `{Slot:0b,id:"minecraft:netherite_sword",count:1,components:{"minecraft:enchantments":{"minecraft:sharpness":5}}},`
	line := "setblock 0 70 0 minecraft:chest{Items:[" + strings.Repeat(item, 270) + "]}"
	if len(line) < 30000 || len(line) > maxCommand {
		t.Fatalf("the test command is %d characters", len(line))
	}
	if w := call(a, "POST", "/admin/command", url.Values{"command": {line}}, "Bearer", "Accept: application/json"); w.Code != http.StatusOK {
		t.Fatalf("answered %d %s", w.Code, w.Body.String())
	}
	if sent.String() != line+"\n" {
		t.Fatalf("Paper was sent %d characters", sent.Len())
	}
}
