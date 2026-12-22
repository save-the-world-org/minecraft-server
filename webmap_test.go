package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var time2026 = time.Date(2026, 12, 15, 14, 5, 0, 0, time.UTC)

// pinnedPlugin makes bluemapJar a download of body from a test server for
// the length of the test, and returns how often it was asked for.
func pinnedPlugin(t *testing.T, body string) (asked func() int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		w.Write([]byte(body))
	}))
	sum := sha256.Sum256([]byte(body))
	real := bluemapJar
	bluemapJar = pinned{name: real.name, url: srv.URL, sha256: hex.EncodeToString(sum[:])}
	t.Cleanup(func() { bluemapJar = real; srv.Close() })
	return func() int { mu.Lock(); defer mu.Unlock(); return n }
}

func TestBlueMapIsPinnedLikePaper(t *testing.T) {
	if !strings.HasPrefix(bluemapJar.url, "https://cdn.modrinth.com/") || !strings.HasSuffix(bluemapJar.url, "/"+bluemapJar.name) || len(bluemapJar.sha256) != 64 {
		t.Fatalf("the pin: %+v", bluemapJar)
	}
}

func TestWebMapSettingsFromTheEnvironment(t *testing.T) {
	for _, key := range []string{"WEB_MAP", "WEB_MAP_RADIUS", "WEB_MAP_X", "WEB_MAP_Z"} {
		t.Setenv(key, "")
	}
	if m := readWebMap("/data/runtime"); m.on || m.radius != 0 || m.x != 0 || m.z != 0 {
		t.Fatalf("with nothing set: %+v", m)
	}
	for _, v := range []string{"1", "yes", "TRUE", "on"} {
		t.Setenv("WEB_MAP", v)
		if readWebMap("/data/runtime").on {
			t.Errorf("WEB_MAP=%q turned the map on", v)
		}
	}
	t.Setenv("WEB_MAP", "true")
	t.Setenv("WEB_MAP_RADIUS", " 256 ")
	t.Setenv("WEB_MAP_X", "-1000")
	t.Setenv("WEB_MAP_Z", "junk")
	m := readWebMap("/data/runtime")
	if !m.on || m.radius != 256 || m.x != -1000 || m.z != 0 || m.jar != "/data/runtime/"+bluemapJar.name {
		t.Fatalf("read as %+v", m)
	}
	t.Setenv("WEB_MAP_RADIUS", "-5")
	if m := readWebMap("/data/runtime"); m.radius != 0 {
		t.Fatalf("a radius below 0 read as %d", m.radius)
	}
}

// A world converted from Bedrock has no light data until the game loads each
// chunk, and BlueMap draws such a chunk black unless told otherwise.
func TestWebMapDrawsChunksWithoutLightWhenAsked(t *testing.T) {
	for v, want := range map[string]string{"": "false", "true": "true", "yes": "false"} {
		t.Setenv("WEB_MAP_IGNORE_MISSING_LIGHT", v)
		if line := "ignore-missing-light-data: " + want; !slices.Contains(readWebMap("/data/runtime").settings()["maps/world.conf"], line) {
			t.Errorf("WEB_MAP_IGNORE_MISSING_LIGHT=%q: no %q", v, line)
		}
	}
}

func TestWebMapLightsEveryBlockAsAsked(t *testing.T) {
	for v, want := range map[string]string{"": "0", "1": "1", "0.75": "0.75", "2": "0", "dark": "0"} {
		t.Setenv("WEB_MAP_AMBIENT_LIGHT", v)
		if line := "ambient-light: " + want; !slices.Contains(readWebMap("/data/runtime").settings()["maps/world.conf"], line) {
			t.Errorf("WEB_MAP_AMBIENT_LIGHT=%q: no %q", v, line)
		}
	}
}

func TestWebMapRendersWithTheThreadsAskedFor(t *testing.T) {
	for v, want := range map[string]int{"": 1, "3": 3, " 8 ": 8, "0": 1, "9": 1, "many": 1} {
		t.Setenv("WEB_MAP_THREADS", v)
		m := readWebMap("/data/runtime")
		if m.threads != want {
			t.Errorf("WEB_MAP_THREADS=%q read as %d, want %d", v, m.threads, want)
		}
		if line := fmt.Sprintf("render-thread-count: %d", want); !slices.Contains(m.settings()["core.conf"], line) {
			t.Errorf("WEB_MAP_THREADS=%q: core.conf is %v", v, m.settings()["core.conf"])
		}
	}
}

func TestWebMapFetchesThePluginOnlyWhenOnAndChecksIt(t *testing.T) {
	asked := pinnedPlugin(t, "the plugin")
	dir := t.TempDir()
	off := webMap{jar: filepath.Join(dir, "off.jar")}
	if err := off.fetch(); err != nil || asked() != 0 || exists(dir, "off.jar") {
		t.Fatalf("with the map off: %v, %d downloads", err, asked())
	}
	on := webMap{on: true, jar: filepath.Join(dir, "on.jar")}
	if err := on.fetch(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dir, "on.jar"); got != "the plugin" || asked() != 1 {
		t.Fatalf("the file holds %q after %d downloads", got, asked())
	}
	if err := on.fetch(); err != nil || asked() != 1 {
		t.Fatalf("a file that is there and right was fetched again: %v, %d downloads", err, asked())
	}

	bluemapJar.sha256 = strings.Repeat("0", 64)
	bad := webMap{on: true, jar: filepath.Join(dir, "bad.jar")}
	if err := bad.fetch(); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("a download with the wrong checksum: %v", err)
	}
	if exists(dir, "bad.jar") {
		t.Fatal("a download with the wrong checksum was kept")
	}
}

func TestWebMapOnPutsThePluginAndItsSettingsInPlace(t *testing.T) {
	pinnedPlugin(t, "the plugin")
	dir := t.TempDir()
	serverDir := filepath.Join(dir, "server")
	m := webMap{on: true, jar: filepath.Join(dir, "runtime", bluemapJar.name)}
	if err := m.apply(serverDir); err == nil {
		t.Fatal("a plugin that was never fetched was put in place")
	}
	if err := m.fetch(); err != nil {
		t.Fatal(err)
	}
	// What an earlier pin and BlueMap itself left behind.
	write(t, serverDir, "plugins/bluemap-5.30-paper.jar", "an older plugin")
	write(t, serverDir, "plugins/other.jar", "somebody's plugin")
	write(t, serverDir, "plugins/BlueMap/maps/world_the_nether.conf", "name: nether\n")
	write(t, serverDir, "plugins/BlueMap/maps/world_the_end.conf", "name: end\n")
	write(t, serverDir, "plugins/BlueMap/core.conf", "accept-download: false\nmetrics: false")
	write(t, serverDir, "plugins/BlueMap/webapp.conf", "use-cookies: false\n")

	if err := m.apply(serverDir); err != nil {
		t.Fatal(err)
	}
	if got := read(t, serverDir, "plugins/"+bluemapJar.name); got != "the plugin" {
		t.Fatalf("the plugin in plugins/ holds %q", got)
	}
	for _, gone := range []string{"plugins/bluemap-5.30-paper.jar", "plugins/BlueMap/maps/world_the_nether.conf", "plugins/BlueMap/maps/world_the_end.conf"} {
		if exists(serverDir, gone) {
			t.Errorf("%s is still there", gone)
		}
	}
	if read(t, serverDir, "plugins/other.jar") != "somebody's plugin" || read(t, serverDir, "plugins/BlueMap/webapp.conf") != "use-cookies: false\n" {
		t.Error("a file that is not this process's was changed")
	}
	want := map[string]string{
		"core.conf":       "accept-download: false\nmetrics: false\n" + ownedMark + "\naccept-download: true\nrender-thread-count: 1\n",
		"webserver.conf":  ownedMark + "\nenabled: true\nip: \"127.0.0.1\"\nport: 8100\n",
		"plugin.conf":     ownedMark + "\nlive-player-markers: false\n",
		"maps/world.conf": ownedMark + "\nworld: \"world\"\ndimension: \"minecraft:overworld\"\nname: \"World\"\nstart-pos: { x: 0, z: 0 }\nrender-mask: []\nignore-missing-light-data: false\nambient-light: 0\n",
	}
	for name, content := range want {
		if got := read(t, serverDir, "plugins/BlueMap/"+name); got != content {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, content)
		}
	}

	// The next start, with a radius: the same files, written again, with what
	// a person put above the mark kept and nothing twice.
	write(t, serverDir, "plugins/BlueMap/maps/world.conf", "sky-color: \"#000000\"\n"+read(t, serverDir, "plugins/BlueMap/maps/world.conf"))
	write(t, serverDir, "plugins/"+bluemapJar.name, "a jar that was cut short")
	m.radius, m.x, m.z = 256, 1000, -2000
	if err := m.apply(serverDir); err != nil {
		t.Fatal(err)
	}
	if got := read(t, serverDir, "plugins/"+bluemapJar.name); got != "the plugin" {
		t.Fatalf("a wrong jar in plugins/ was left: %q", got)
	}
	world := "sky-color: \"#000000\"\n" + ownedMark + "\nworld: \"world\"\ndimension: \"minecraft:overworld\"\nname: \"World\"\nstart-pos: { x: 1000, z: -2000 }\n" +
		"render-mask: [{ min-x: 744, max-x: 1256, min-z: -2256, max-z: -1744 }]\nignore-missing-light-data: false\nambient-light: 0\n"
	if got := read(t, serverDir, "plugins/BlueMap/maps/world.conf"); got != world {
		t.Errorf("world.conf:\n%s\nwant:\n%s", got, world)
	}
	if got := read(t, serverDir, "plugins/BlueMap/core.conf"); got != want["core.conf"] {
		t.Errorf("core.conf after a second start:\n%s", got)
	}
}

func TestWebMapOffRemovesThePlugin(t *testing.T) {
	pinnedPlugin(t, "the plugin")
	dir := t.TempDir()
	serverDir := filepath.Join(dir, "server")
	m := webMap{on: true, jar: filepath.Join(dir, "runtime", bluemapJar.name)}
	if err := m.fetch(); err != nil {
		t.Fatal(err)
	}
	if err := m.apply(serverDir); err != nil {
		t.Fatal(err)
	}
	write(t, serverDir, "plugins/other.jar", "somebody's plugin")
	write(t, serverDir, "bluemap/web/maps/world/settings.json", "{}")

	m.on = false
	if err := m.apply(serverDir); err != nil {
		t.Fatal(err)
	}
	if exists(serverDir, "plugins/"+bluemapJar.name) {
		t.Fatal("the plugin is still in plugins/ with the map off")
	}
	for _, kept := range []string{"plugins/other.jar", "plugins/BlueMap/core.conf", "bluemap/web/maps/world/settings.json"} {
		if !exists(serverDir, kept) {
			t.Errorf("%s was removed", kept)
		}
	}
	// A server that never had the map is left alone, plugins folder or not.
	if err := (webMap{}).apply(filepath.Join(dir, "new")); err != nil || exists(dir, "new") {
		t.Fatalf("off, on a new volume: %v", err)
	}
}

func TestEveryStartAppliesTheWebMap(t *testing.T) {
	pinnedPlugin(t, "the plugin")
	s := testServer(t)
	s.webMap = webMap{on: true, radius: 256, jar: filepath.Join(s.st.DataDir, "runtime", bluemapJar.name)}
	if err := s.webMap.fetch(); err != nil {
		t.Fatal(err)
	}
	stop := supervised(t, s)
	if !exists(s.serverDir, "plugins/"+bluemapJar.name) || !strings.Contains(read(t, s.serverDir, "plugins/BlueMap/maps/world.conf"), "min-x: -256, max-x: 256") {
		t.Fatal("Paper started without the plugin and its settings")
	}
	stop()

	// Turned off, the next start takes the plugin away.
	s.webMap.on = false
	stop = supervised(t, s)
	defer stop()
	if exists(s.serverDir, "plugins/"+bluemapJar.name) {
		t.Fatal("Paper started with the plugin though the map is off")
	}
}

// mapBackend stands in for BlueMap's web server, and notes each request.
func mapBackend(t *testing.T) (addr string, seen func() []*http.Request) {
	t.Helper()
	var mu sync.Mutex
	var got []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r)
		mu.Unlock()
		w.Header().Set("Set-Cookie", "tracker=1")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write([]byte("bluemap " + r.URL.RequestURI()))
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), func() []*http.Request { mu.Lock(); defer mu.Unlock(); return got }
}

// ask sends one request to everything the process serves.
func ask(h http.Handler, method, path string, with ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://minecraft.example.com"+path, nil)
	for _, h := range with {
		name, value, _ := strings.Cut(h, ": ")
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// testRoutes is the whole of the HTTP port over a server nothing runs under.
func testRoutes(t *testing.T, mapOn bool, mapAddr string) http.Handler {
	t.Helper()
	a, _ := testAdmin(t, testToken)
	a.s.webMap.on = mapOn
	return routes(a.s, a, mapAddr)
}

func TestMapIsServedUnderMapWhileItIsOn(t *testing.T) {
	addr, seen := mapBackend(t)
	h := testRoutes(t, true, addr)

	for path, want := range map[string]string{
		"/map/":                                   "/",
		"/map/index.html":                         "/index.html",
		"/map/assets/index-a1b2.js":               "/assets/index-a1b2.js",
		"/map/maps/world/tiles/0/x-1/z2.prbm":     "/maps/world/tiles/0/x-1/z2.prbm",
		"/map/maps/world/settings.json?123456789": "/maps/world/settings.json?123456789",
	} {
		w := ask(h, "GET", path, "Cookie: "+sessionCookie+"=abc", "Authorization: Bearer "+testToken)
		if w.Code != http.StatusOK || w.Body.String() != "bluemap "+want {
			t.Errorf("GET %s answered %d %q, want what BlueMap has at %s", path, w.Code, w.Body.String(), want)
		}
		if w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "public, max-age=86400" {
			t.Errorf("GET %s: headers %v", path, w.Header())
		}
	}
	for _, r := range seen() {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Forwarded-For") != "" {
			t.Errorf("%s reached BlueMap with %v", r.URL.Path, r.Header)
		}
	}
	if w := ask(h, "HEAD", "/map/"); w.Code != http.StatusOK {
		t.Errorf("HEAD /map/ answered %d", w.Code)
	}
	if w := ask(h, "GET", "/map"); w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "/map/" {
		t.Errorf("GET /map answered %d to %q", w.Code, w.Header().Get("Location"))
	}

	// Read-only: nothing but GET and HEAD goes through.
	before := len(seen())
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE"} {
		for _, path := range []string{"/map", "/map/", "/map/maps/world/settings.json"} {
			if w := ask(h, method, path); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s answered %d", method, path, w.Code)
			}
		}
	}
	if len(seen()) != before {
		t.Errorf("%d requests that were not GET or HEAD reached BlueMap", len(seen())-before)
	}
}

func TestMapSaysSoWhenBlueMapIsNotUp(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close() // nothing listens there any more
	// A person gets a page that tries again, not a fault: the map starts
	// after the server on every start, and a release is judged by its errors.
	routes := testRoutes(t, true, addr)
	w := ask(routes, "GET", "/map/")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "not up") || !strings.Contains(w.Body.String(), `http-equiv="refresh"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /map/ with BlueMap down answered %d %q", w.Code, w.Body.String())
	}
	// A map already open keeps asking for its files: they are not there yet.
	if w := ask(routes, "GET", "/map/maps/world/live/players.json"); w.Code != http.StatusNotFound || w.Header().Get("Retry-After") == "" {
		t.Fatalf("a map file with BlueMap down answered %d", w.Code)
	}
}

func TestMapIsNotThereWhileItIsOff(t *testing.T) {
	addr, seen := mapBackend(t)
	h := testRoutes(t, false, addr)
	for _, route := range []string{"GET /map", "GET /map/", "GET /map/index.html", "HEAD /map/", "POST /map/", "GET /map/maps/world/settings.json"} {
		method, path, _ := strings.Cut(route, " ")
		if w := ask(h, method, path); w.Code != http.StatusNotFound {
			t.Errorf("%s answered %d", route, w.Code)
		}
	}
	if len(seen()) != 0 {
		t.Errorf("%d requests reached BlueMap with the map off", len(seen()))
	}
}

func TestStatusSaysWhetherTheMapIsOnAndHowOftenPaperWasRestarted(t *testing.T) {
	for _, on := range []bool{false, true} {
		h := testRoutes(t, on, "127.0.0.1:1")
		var got struct {
			Map      *bool `json:"map"`
			Restarts *int  `json:"restarts"`
		}
		if err := json.Unmarshal(ask(h, "GET", "/status.json").Body.Bytes(), &got); err != nil || got.Map == nil || *got.Map != on || got.Restarts == nil || *got.Restarts != 0 {
			t.Errorf("map on %v: status.json says %+v (%v)", on, got, err)
		}
		page := ask(h, "GET", "/").Body.String()
		if link := strings.Contains(page, `<a href="/map/">`); link != on {
			t.Errorf("map on %v: the status page links to it: %v", on, link)
		}
		if strings.Contains(page, "restarted") {
			t.Errorf("a server that never crashed says it was restarted:\n%s", page)
		}
	}

	a, _ := testAdmin(t, testToken)
	a.s.st.restarted(time2026)
	var one bytes.Buffer
	page.Execute(&one, a.s.st.snapshot())
	if !strings.Contains(one.String(), "restarted 1 time since 2026-12-15 14:05 UTC") {
		t.Errorf("after one restart the status page says:\n%s", one.String())
	}
	a.s.st.restarted(time2026.AddDate(0, 0, 1))
	a.s.st.restarted(time2026.AddDate(0, 0, 2))
	body := ask(routes(a.s, a, "127.0.0.1:1"), "GET", "/").Body.String()
	if !strings.Contains(body, "restarted 3 times since 2026-12-15 14:05 UTC") {
		t.Errorf("after three restarts the status page says:\n%s", body)
	}
	raw := ask(routes(a.s, a, "127.0.0.1:1"), "GET", "/status.json").Body.String()
	if !strings.Contains(raw, `"restarts":3,"restartsSince":"2026-12-15T14:05:00Z"`) {
		t.Errorf("status.json: %s", raw)
	}
}

func TestWriteOwnedKeepsWhatIsAboveTheMark(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "deep", "a.conf")
	if err := writeOwned(path, []string{"a: 1"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dir, "deep/a.conf"); got != ownedMark+"\na: 1\n" {
		t.Fatalf("a new file:\n%s", got)
	}
	os.WriteFile(path, []byte("# BlueMap's own\na: 0\nb: [\n  1\n]\n"+ownedMark+"\na: 1\nstale: true\n"), 0o644)
	if err := writeOwned(path, []string{"a: 2", "b: []"}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dir, "deep/a.conf"); got != "# BlueMap's own\na: 0\nb: [\n  1\n]\n"+ownedMark+"\na: 2\nb: []\n" {
		t.Fatalf("a file written again:\n%s", got)
	}
}
