package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BlueMap, the plugin that renders the world as a 3D map in the browser.
// 5.31 runs on Minecraft 26.1.1 to 26.4. To move to a newer one, change all
// three lines from https://api.modrinth.com/v2/project/bluemap/version: the
// Paper file's name and url, and the SHA-256 of the file itself, taken after
// checking it against the SHA-512 Modrinth gives.
var bluemapJar = pinned{
	name:   "bluemap-5.31-paper.jar",
	url:    "https://cdn.modrinth.com/data/swbUV1cr/versions/wTJt3v7t/bluemap-5.31-paper.jar",
	sha256: "161b6001aa746a047bc42f4938c7f54d55bec43f380114002a6ce46522e8cc9a",
}

// Where BlueMap's own web server listens: this machine alone. The map is
// reached through /map/ on this process's port.
const mapAddr = "127.0.0.1:8100"

// webMap is the web map's settings, read from the environment.
type webMap struct {
	on     bool
	radius int    // blocks around x, z that are rendered; 0 for the whole world
	x, z   int    // the centre of the rendered square
	jar    string // the checked jar, kept beside Paper's
	// threads render at once, 1 to maxMapThreads. One unless asked: the
	// server has little CPU, and the game's main thread comes first. More
	// draws a large world sooner, on an environment given a CPU for each.
	threads int
	// unlit draws chunks that have no light data as if in full daylight
	// (BlueMap's ignore-missing-light-data). A world converted from Bedrock
	// has none until the game loads each chunk, and BlueMap leaves such a
	// chunk black.
	unlit bool
	// ambient is the light every block gets in the browser, 0 to 1
	// (BlueMap's ambient-light): a world whose light data says dark, as a
	// world converted from Bedrock can, shows black at 0. It changes how the
	// map is shown, not how it is drawn.
	ambient float64
}

const maxMapThreads = 8

// readWebMap reads WEB_MAP, WEB_MAP_RADIUS, WEB_MAP_X, WEB_MAP_Z,
// WEB_MAP_THREADS, WEB_MAP_IGNORE_MISSING_LIGHT and WEB_MAP_AMBIENT_LIGHT. The map is on only for WEB_MAP=true.
func readWebMap(runtimeDir string) webMap {
	m := webMap{on: os.Getenv("WEB_MAP") == "true", jar: filepath.Join(runtimeDir, bluemapJar.name)}
	m.radius = max(mapNumber("WEB_MAP_RADIUS"), 0)
	m.x, m.z = mapNumber("WEB_MAP_X"), mapNumber("WEB_MAP_Z")
	m.threads = 1
	m.unlit = os.Getenv("WEB_MAP_IGNORE_MISSING_LIGHT") == "true"
	if v := strings.TrimSpace(os.Getenv("WEB_MAP_AMBIENT_LIGHT")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 1 {
			m.ambient = f
		} else {
			log.Printf("WEB_MAP_AMBIENT_LIGHT=%q is not 0 to 1: using 0", v)
		}
	}
	if v := strings.TrimSpace(os.Getenv("WEB_MAP_THREADS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= maxMapThreads {
			m.threads = n
		} else {
			log.Printf("WEB_MAP_THREADS=%q is not 1 to %d: using 1", v, maxMapThreads)
		}
	}
	return m
}

// mapNumber is a whole number of blocks from the environment: 0 when it is
// not set or does not read as one.
func mapNumber(key string) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < -30_000_000 || n > 30_000_000 {
		log.Printf("%s=%q is not a number of blocks: using 0", key, v)
		return 0
	}
	return n
}

// fetch downloads the plugin beside Paper's jar, checked like it, when the
// map is on. Nothing is downloaded while it is off.
func (m webMap) fetch() error {
	if !m.on {
		return nil
	}
	return fetch(bluemapJar, m.jar)
}

// apply brings the server directory to what the settings say, before Paper
// starts. On: the plugin's jar in plugins/ and the settings this process
// owns. Off: no BlueMap jar in plugins/, so the plugin does not load; its
// settings and what it rendered stay where they are. Every plugins/bluemap-*.jar
// is this process's own: one from an earlier pin is removed as well.
func (m webMap) apply(serverDir string) error {
	plugins := filepath.Join(serverDir, "plugins")
	want := filepath.Join(plugins, bluemapJar.name)
	old, _ := filepath.Glob(filepath.Join(plugins, "bluemap-*.jar"))
	for _, p := range old {
		if m.on && p == want {
			continue
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	if !m.on {
		return nil
	}
	if sum, err := fileSHA256(want); err != nil || sum != bluemapJar.sha256 {
		if err := copyChecked(m.jar, want, bluemapJar.sha256); err != nil {
			return fmt.Errorf("the web map's plugin: %w", err)
		}
	}
	conf := filepath.Join(plugins, "BlueMap")
	for _, gone := range []string{"world_the_nether.conf", "world_the_end.conf"} {
		// The maps BlueMap writes for the other two dimensions by itself.
		if err := os.Remove(filepath.Join(conf, "maps", gone)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return m.writeSettings(serverDir)
}

// writeSettings writes the lines this process owns in BlueMap's files, the
// map's pins among them.
func (m webMap) writeSettings(serverDir string) error {
	conf := filepath.Join(serverDir, "plugins", "BlueMap")
	for name, lines := range m.settings() {
		if sets := loadPins(serverDir); name == "maps/world.conf" && len(sets) > 0 {
			lines = append(lines, markerSets(sets)...)
		}
		if err := writeOwned(filepath.Join(conf, filepath.FromSlash(name)), lines); err != nil {
			return err
		}
	}
	return nil
}

// settings are the lines this process sets in BlueMap 5.31's files, by file.
// The key names are BlueMap's own, read from the files 5.31 writes and from
// its WebserverConfig, which has "ip" though its file does not list it.
func (m webMap) settings() map[string][]string {
	mask := "render-mask: []" // no limit: everything that exists
	if m.radius > 0 {
		mask = fmt.Sprintf("render-mask: [{ min-x: %d, max-x: %d, min-z: %d, max-z: %d }]",
			m.x-m.radius, m.x+m.radius, m.z-m.radius, m.z+m.radius)
	}
	return map[string][]string{
		// accept-download lets BlueMap fetch Minecraft's client file from
		// Mojang for the textures: WEB_MAP=true is the operator saying yes.
		"core.conf":      {"accept-download: true", fmt.Sprintf("render-thread-count: %d", max(m.threads, 1))},
		"webserver.conf": {"enabled: true", `ip: "127.0.0.1"`, "port: 8100"},
		// The map is open to anyone with the address: it does not say where
		// the players are.
		"plugin.conf": {"live-player-markers: false"},
		"maps/world.conf": {
			`world: "world"`,
			`dimension: "minecraft:overworld"`,
			`name: "World"`,
			fmt.Sprintf("start-pos: { x: %d, z: %d }", m.x, m.z),
			mask,
			fmt.Sprintf("ignore-missing-light-data: %t", m.unlit),
			"ambient-light: " + strconv.FormatFloat(m.ambient, 'f', -1, 64),
		},
	}
}

// The line that starts this process's part of a BlueMap file.
const ownedMark = "# Set by minecraft-server on every start: the lines from here to the end are replaced."

// writeOwned sets lines in one of BlueMap's files, which are HOCON: a key
// given twice takes its last value, so the lines go at the end, after
// ownedMark, and everything before the mark is kept as it is. A file that is
// not there yet gets these lines alone, and BlueMap uses its defaults for
// the rest.
func writeOwned(path string, lines []string) error {
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	kept, _, _ := strings.Cut(string(old), ownedMark)
	if kept != "" && !strings.HasSuffix(kept, "\n") {
		kept += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(kept+ownedMark+"\n"+strings.Join(lines, "\n")+"\n"), 0o644)
}

// copyChecked copies src to dest when src has the checksum sum, beside dest
// first and then renamed, so a stopped copy is never taken for a whole one.
func copyChecked(src, dest, sum string) error {
	if got, err := fileSHA256(src); err != nil {
		return err
	} else if got != sum {
		return fmt.Errorf("%s has checksum %s, want %s", filepath.Base(src), got, sum)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	part := dest + ".part"
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, dest)
}

// mapProxy serves /map/ from BlueMap's web server at addr, which listens on
// this machine alone: the path without /map, GET and HEAD only, and nothing
// of the caller's sign-in. While the map is off every address answers 404.
// BlueMap's web app asks for everything by relative address (./assets,
// settings.json, maps/...), so it works under /map/ as it is, as long as the
// address ends in the slash: /map is sent on to /map/.
const mapStarting = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="5"><title>The map is starting</title>
<style>body{font:16px/1.5 system-ui,sans-serif;margin:0;background:#10151c;color:#e8edf2;display:grid;place-items:center;min-height:100vh}</style>
</head><body><main><h1>The map is starting</h1><p>The map is not up: it starts with the server, a little after it. This page tries again by itself.</p></main></body></html>
`

func mapProxy(on bool, addr string) http.Handler {
	if !on {
		return http.NotFoundHandler()
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: addr})
			r.Out.Host = addr
			for _, h := range []string{"Cookie", "Authorization", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				r.Out.Header.Del(h)
			}
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       60 * time.Second,
			MaxIdleConnsPerHost:   8,
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			return nil
		},
		// The map starts a little after the server, on every start. That is
		// no fault, so it is not answered as one: a person gets a page that
		// tries again by itself, and a map already open, which keeps asking
		// for its files, is told they are not there yet.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "5")
			if r.URL.Path == "/" || r.URL.Path == "" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				io.WriteString(w, mapStarting)
				return
			}
			http.Error(w, "The map is not up: it starts with the server, a little after it.", http.StatusNotFound)
		},
	}
	strip := http.StripPrefix("/map", proxy)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "The map is read-only.", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/map" {
			http.Redirect(w, r, "/map/", http.StatusPermanentRedirect)
			return
		}
		strip.ServeHTTP(w, r)
	})
}
