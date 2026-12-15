// minecraft-server runs a Paper Minecraft server on Infrared: it fetches a
// pinned Java runtime and Paper onto the environment's volume, runs the server,
// and serves a status page and a websocket to the game port on the one HTTPS
// address an environment has.
package main

import (
	"context"
	"encoding/json"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/websocket"
)

const gameAddr = "127.0.0.1:25565"

// The server's state, as the status page and /status.json show it.
type status struct {
	mu sync.Mutex

	Phase     string    `json:"phase"` // fetching, waiting, starting, running, restarting, restoring, stopping, stopped, failed
	Detail    string    `json:"detail,omitempty"`
	Paper     string    `json:"paper"`
	Java      string    `json:"java,omitempty"`
	DataDir   string    `json:"dataDir"`
	HeapMB    int       `json:"heapMB"`
	Started   time.Time `json:"started"`
	FetchSecs float64   `json:"fetchSeconds,omitempty"`
	BootSecs  float64   `json:"bootSeconds,omitempty"`

	// How often the supervisor started Paper again after it exited by
	// itself, and when the first of those was.
	Restarts      int        `json:"restarts"`
	RestartsSince *time.Time `json:"restartsSince,omitempty"`

	// Filled in for the status page and /status.json alone.
	Admin  bool        `json:"admin"`
	Map    bool        `json:"map"`
	Backup *backupView `json:"backup,omitempty"`
}

func (s *status) set(phase, detail string) {
	s.mu.Lock()
	s.Phase, s.Detail = phase, detail
	s.mu.Unlock()
	log.Printf("phase %s %s", phase, detail)
}

// setIf moves from one phase to another, and reports false when the phase
// was not from.
func (s *status) setIf(from, phase, detail string) bool {
	s.mu.Lock()
	ok := s.Phase == from
	if ok {
		s.Phase, s.Detail = phase, detail
	}
	s.mu.Unlock()
	if ok {
		log.Printf("phase %s %s", phase, detail)
	}
	return ok
}

// restarted counts one more start of Paper after it exited by itself.
func (s *status) restarted(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Restarts++; s.RestartsSince == nil {
		at = at.UTC()
		s.RestartsSince = &at
	}
}

func (s *status) get() (phase, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Phase, s.Detail
}

func (s *status) snapshot() *status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &status{Phase: s.Phase, Detail: s.Detail, Paper: s.Paper, Java: s.Java, DataDir: s.DataDir,
		HeapMB: s.HeapMB, Started: s.Started, FetchSecs: s.FetchSecs, BootSecs: s.BootSecs,
		Restarts: s.Restarts, RestartsSince: s.RestartsSince}
}

func main() {
	log.SetFlags(log.LUTC | log.Ldate | log.Ltime)
	port := envOr("PORT", "8080")
	st := &status{Paper: paperJar.name, Started: time.Now().UTC(), HeapMB: heapMB(os.Getenv("MEMORY_LIMIT"))}
	st.DataDir = dataDir(envOr("DATA_DIR", "/data"))
	s := newServer(st, backupEvery(os.Getenv("BACKUP_EVERY")), backupKeep(os.Getenv("BACKUP_KEEP")))
	s.webMap = readWebMap(filepath.Join(st.DataDir, "runtime"))
	adm := newAdmin(s, os.Getenv("ADMIN_TOKEN"))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	srv := &http.Server{Addr: ":" + port, Handler: routes(s, adm, mapAddr), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(ctx)
	}()

	<-ctx.Done()
	<-done
	shut, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(shut)
}

// routes is everything this process serves on its one port.
func routes(s *server, adm *admin, mapAddr string) *http.ServeMux {
	mux := http.NewServeMux()
	view := func() *status {
		v := s.st.snapshot()
		b := s.backups.view()
		v.Admin, v.Map, v.Backup = adm.on(), s.webMap.on, &b
		return v
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { page.Execute(w, view()) })
	mux.HandleFunc("GET /status.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(view())
	})
	// Every /admin route, and 404 for all of them while ADMIN_TOKEN is not set.
	mux.Handle("/admin", adm)
	mux.Handle("/admin/", adm)
	// The web map, for anyone, to look at: 404 while WEB_MAP is not true.
	mux.Handle("/map", mapProxy(s.webMap.on, mapAddr))
	mux.Handle("/map/", mapProxy(s.webMap.on, mapAddr))
	// The game port over a websocket: each binary frame carries the bytes a
	// Minecraft client would send over TCP. No Origin check, as a game client
	// is not a browser page of ours.
	mux.Handle("GET /ws", websocket.Server{Handler: proxyGame})
	return mux
}

// proxyGame carries one websocket's binary frames to the game port and back.
func proxyGame(ws *websocket.Conn) {
	ws.PayloadType = websocket.BinaryFrame
	game, err := net.DialTimeout("tcp", gameAddr, 5*time.Second)
	if err != nil {
		ws.WriteClose(1013) // try again later: the server is not up
		return
	}
	defer game.Close()
	if proxyProtocol() {
		io.WriteString(game, proxyHeader(ws.Request()))
	}
	go func() {
		io.Copy(game, ws)
		game.Close()
	}()
	io.Copy(ws, game)
}

// proxyProtocol says whether the game port expects the PROXY protocol
// (PROXY_PROTOCOL=true): set it together with the zone's port sending it.
func proxyProtocol() bool { return os.Getenv("PROXY_PROTOCOL") == "true" }

// dataDir returns dir when it can be written, and a folder under the temporary
// directory when it cannot, so a missing volume is seen on the status page
// and not as a crash. The path is absolute: Paper runs in a folder of its
// own, where a relative path to the Java runtime would lead nowhere.
func dataDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o755); err == nil {
		probe := filepath.Join(dir, ".write-check")
		if err := os.WriteFile(probe, nil, 0o644); err == nil {
			os.Remove(probe)
			return dir
		}
	}
	fallback := filepath.Join(os.TempDir(), "minecraft-data")
	log.Printf("%s cannot be written: using %s, which does not outlive the pod", dir, fallback)
	os.MkdirAll(fallback, 0o755)
	return fallback
}

// ownProps are the lines of server.properties this process sets on every start.
var ownProps = []string{"server-ip=", "server-port=25565", "enable-query=true", "query.port=25565"}

// writeProps makes server.properties listen on every address of the pod, port
// 25565, so a zone's port (Infrared's network service) reaches the game as
// the websocket at /ws does through this process. A new file also gets a
// message of the day; an existing one keeps every other line, so what a
// person or the server set stays. Earlier versions wrote server-ip=127.0.0.1,
// which a world's volume still holds. It also turns on Minecraft's query
// protocol, the server's status over UDP, on the same port number, for a
// zone that claims the port as UDP too.
func writeProps(path string) error {
	old, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return os.WriteFile(path, []byte(strings.Join(ownProps, "\n")+"\nmotd=A Minecraft server on Infrared\n"), 0o644)
	}
	if err != nil {
		return err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(string(old), "\n"), "\n") {
		if key, _, ok := strings.Cut(line, "="); ok && slices.ContainsFunc(ownProps, func(p string) bool { return strings.HasPrefix(p, key+"=") }) {
			continue
		}
		out = append(out, line)
	}
	out = append(out, ownProps...)
	return os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o644)
}

// heapMB is the Java heap for a container memory limit in bytes: 70 percent
// of it, leaving the rest for the JVM's own memory and this process. 1024
// when the limit is unknown.
func heapMB(limit string) int {
	n, err := strconv.ParseInt(limit, 10, 64)
	if err != nil || n <= 0 {
		return 1024
	}
	mb := int(n / (1024 * 1024) * 70 / 100)
	if mb < 256 {
		mb = 256
	}
	return mb
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Minecraft server</title>
<style>
body{font:16px/1.5 system-ui,sans-serif;margin:0;background:#10151c;color:#e8edf2}
main{max-width:34rem;margin:0 auto;padding:3rem 1rem}
h1{font-size:1.4rem;margin:0 0 1.5rem}
.phase{display:inline-block;padding:.15rem .6rem;border-radius:1rem;background:#243447;font-weight:600}
.running{background:#1f6f43}.failed{background:#8a2c2c}
dl{display:grid;grid-template-columns:auto 1fr;gap:.4rem 1.2rem;margin:1.5rem 0}
dt{color:#9fb0c0}dd{margin:0;overflow-wrap:anywhere}a{color:#8ec5ff}
</style></head><body><main>
<h1>Minecraft server</h1>
<span class="phase {{.Phase}}">{{.Phase}}</span> {{.Detail}}
{{if .Restarts}}<p>The server exited by itself and was restarted {{.Restarts}} {{if eq .Restarts 1}}time{{else}}times{{end}} since {{.RestartsSince.Format "2006-01-02 15:04 UTC"}}.</p>{{end}}
<dl>
<dt>Server</dt><dd>{{.Paper}}</dd>
<dt>Java heap</dt><dd>{{.HeapMB}} MB</dd>
<dt>World kept in</dt><dd>{{.DataDir}}</dd>
{{if .FetchSecs}}<dt>Fetched in</dt><dd>{{printf "%.0f" .FetchSecs}} s</dd>{{end}}
{{if .BootSecs}}<dt>Started in</dt><dd>{{printf "%.0f" .BootSecs}} s</dd>{{end}}
<dt>Up since</dt><dd>{{.Started.Format "2006-01-02 15:04 UTC"}}</dd>
{{with .Backup}}<dt>Newest snapshot</dt><dd>{{if .Newest}}{{.Newest.Format "2006-01-02 15:04 UTC"}}{{else}}none yet{{end}}</dd>
<dt>Snapshot schedule</dt><dd>{{if .Schedule}}on, every {{.Every}}{{else}}off{{end}}</dd>
{{if .Note}}<dt>Last snapshot</dt><dd>{{.Note}}</dd>{{end}}{{end}}
<dt>Map</dt><dd>{{if .Map}}on, at <a href="/map/">/map/</a>{{else}}off{{end}}</dd>
<dt>Admin page</dt><dd>{{if .Admin}}on, at <a href="/admin">/admin</a>{{else}}off. To turn it on, set the secret variable ADMIN_TOKEN to 16 characters or more and restart.{{end}}</dd>
</dl>
</main></body></html>
`))
