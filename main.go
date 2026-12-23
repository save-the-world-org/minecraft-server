// minecraft-server runs a Paper Minecraft server on Infrared: it fetches a
// pinned Java runtime and Paper onto the environment's volume, runs the server,
// and serves a status page and a websocket to the game port on the one HTTPS
// address an environment has.
package main

import (
	"context"
	"encoding/json"
	"fmt"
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
	Admin   bool        `json:"admin"`
	Map     bool        `json:"map"`
	Backup  *backupView `json:"backup,omitempty"`
	Stats   *statsView  `json:"stats,omitempty"`
	Title   string      `json:"title,omitempty"`
	Version string      `json:"version,omitempty"`
	Address string      `json:"address,omitempty"`
	Funnel  string      `json:"-"`
	Bedrock bool        `json:"bedrock"`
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
	s.bedrock = readBedrock(filepath.Join(st.DataDir, "runtime"))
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
		v.Bedrock = s.bedrock.on
		sv := s.stats.view()
		v.Stats = &sv
		v.Title = motd(filepath.Join(s.serverDir, "server.properties"))
		v.Version = gameVersion(v.Paper)
		v.Address = strings.TrimSpace(os.Getenv("GAME_ADDRESS"))
		v.Funnel = funnelURL()
		return v
	}
	// The control room. It answers 503 while the game has failed for good, so
	// the platform's probes and release guard see a server that is down even
	// though this page is up; the page still says why.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		v := view()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if v.Phase == "failed" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		page.Execute(w, v)
	})
	mux.HandleFunc("GET /goat.svg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(goatSVG)
	})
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

// ownProps are the lines of server.properties this process sets on every
// start. The query protocol answers on UDP 25565 unless Bedrock players use
// that port.
func ownProps(query bool) []string {
	own := []string{"server-ip=", "server-port=25565", fmt.Sprintf("enable-query=%t", query), "query.port=25565"}
	if name := worldName(); name != "" {
		own = append(own, "motd="+name)
	}
	return own
}

// worldName is WORLD_NAME, the world's name: an instance setting of a stack
// (one install's own, never the code's). Set, it is the server's message of
// the day on every start, which the game's server list and the control room
// show. Not set, the motd stays as a person or the server left it. Minecraft
// reads server.properties as Latin-1 with escapes, so anything past ASCII is
// written as \uXXXX, and a line break is never let in.
func worldName() string {
	name := strings.Join(strings.Fields(os.Getenv("WORLD_NAME")), " ")
	if r := []rune(name); len(r) > 59 {
		name = string(r[:59])
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r < 0x20 || r == 0x7f:
		case r > 0x7e:
			if r > 0xffff {
				continue
			}
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// writeProps makes server.properties listen on every address of the pod, port
// 25565, so a zone's port (Infrared's network service) reaches the game as
// the websocket at /ws does through this process. A new file also gets a
// message of the day; an existing one keeps every other line, so what a
// person or the server set stays. Earlier versions wrote server-ip=127.0.0.1,
// which a world's volume still holds. It also turns on Minecraft's query
// protocol, the server's status over UDP, on the same port number, for a
// zone that claims the port as UDP too.
func writeProps(path string, query bool) error {
	own := ownProps(query)
	old, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if !slices.ContainsFunc(own, func(p string) bool { return strings.HasPrefix(p, "motd=") }) {
			own = append(own, "motd=A Minecraft server on Infrared")
		}
		return os.WriteFile(path, []byte(strings.Join(own, "\n")+"\n"), 0o644)
	}
	if err != nil {
		return err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimRight(string(old), "\n"), "\n") {
		if key, _, ok := strings.Cut(line, "="); ok && slices.ContainsFunc(own, func(p string) bool { return strings.HasPrefix(p, key+"=") }) {
			continue
		}
		out = append(out, line)
	}
	out = append(out, own...)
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

var page = template.Must(template.New("page").Funcs(viewFuncs).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<link rel="icon" href="/goat.svg" type="image/svg+xml">
<link rel="preconnect" href="https://fonts.googleapis.com"><link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Syncopate:wght@700&display=swap">
` + brandStyle + `
<style>
.hero{display:flex;flex-wrap:wrap;gap:1rem;align-items:stretch;margin:1.2rem 0 1.6rem}
.join{flex:1 1 18rem;background:var(--panel);border:1px solid var(--line);border-radius:.8rem;padding:1rem 1.2rem}
.join .addr{font:600 1.35rem/1.3 ui-monospace,SFMono-Regular,Menlo,monospace;color:var(--light);overflow-wrap:anywhere}
.join button{margin-top:.6rem}
.state{flex:1 1 14rem;background:var(--panel);border:1px solid var(--line);border-radius:.8rem;padding:1rem 1.2rem}
.tiles{display:grid;grid-template-columns:repeat(auto-fill,minmax(10.5rem,1fr));gap:.8rem;margin:1rem 0 1.6rem}
.tile{background:var(--panel);border:1px solid var(--line);border-radius:.8rem;padding:.9rem 1rem}
.tile b{display:block;font-size:1.6rem;line-height:1.2;color:var(--light);font-variant-numeric:tabular-nums}
.tile span{color:var(--muted);font-size:.85rem}
.strip{display:grid;grid-template-columns:repeat(30,1fr);gap:3px;height:2.2rem;margin:.4rem 0 .3rem}
.strip i{border-radius:2px;background:var(--line)}
.strip i.up{background:var(--green)}.strip i.down{background:var(--red)}
.cta{background:linear-gradient(135deg,var(--teal),var(--panel));border:1px solid var(--teal);border-radius:.8rem;padding:1.2rem 1.4rem;margin:2rem 0}
.cta h2{margin-top:0}
.button{display:inline-block;background:var(--green);color:var(--dark);font-weight:700;padding:.55rem 1.1rem;border-radius:.5rem;text-decoration:none}
.mapcard{display:flex;justify-content:space-between;align-items:center;gap:1rem;flex-wrap:wrap;background:var(--panel);border:1px solid var(--line);border-radius:.8rem;padding:1rem 1.2rem;margin:0 0 1.6rem}
</style></head><body><main id="room">
<header class="brand"><img src="/goat.svg" alt="Darkshift" width="34" height="36"><span>Control room</span></header>
<h1>{{.Title}}</h1>
<div class="hero">
<div class="state"><span class="phase {{.Phase}}">{{.Phase}}</span> {{.Detail}}
{{if .Restarts}}<p>The server exited by itself and was restarted {{.Restarts}} {{if eq .Restarts 1}}time{{else}}times{{end}} since {{.RestartsSince.Format "2006-01-02 15:04 UTC"}}.</p>{{end}}
{{with .Stats}}<p class="muted">{{.Online}} playing now{{if .Peak}}, {{.Peak}} at most at once{{end}}.</p>{{end}}</div>
<div class="join">{{if .Address}}<span class="muted">Join with Minecraft: Java Edition{{if .Version}} {{.Version}}{{end}}, under Multiplayer, Add Server</span>
<div class="addr" id="addr">{{.Address}}</div>
<button type="button" onclick="navigator.clipboard&&navigator.clipboard.writeText(document.getElementById('addr').textContent).then(()=>{this.textContent='Copied'})">Copy the address</button>
{{if .Bedrock}}<p class="muted" style="margin:.6rem 0 0">Bedrock Edition, on a phone, tablet or Windows: the same address, port 25565.</p>{{end}}
{{else}}<span class="muted">Minecraft: Java Edition{{if .Version}} {{.Version}}{{end}}{{if .Bedrock}} or Bedrock Edition{{end}}. Ask whoever runs this server for its game address.</span>{{end}}</div>
</div>

{{with .Stats}}
<div class="tiles">
<div class="tile"><b>{{.Online}}</b><span>players online</span></div>
<div class="tile"><b>{{if .TPS}}{{printf "%.1f" (index .TPS 0)}}{{else}}–{{end}}</b><span>ticks a second, of 20</span></div>
<div class="tile"><b>{{if .TPS}}{{printf "%.1f" .MSPT}} ms{{else}}–{{end}}</b><span>a tick on average{{if .TPS}}; longest {{printf "%.0f" .MSPTMax}} ms{{end}}</span></div>
<div class="tile"><b>{{pct .Uptime7d}}</b><span>up, last 7 days</span></div>
<div class="tile"><b>{{if .CPUMax}}{{printf "%.2f" .CPU}}{{else}}{{printf "%.2f" .CPU}}{{end}}</b><span>CPU cores in use{{if .CPUMax}}, of {{printf "%.0f" .CPUMax}}{{end}}</span></div>
<div class="tile"><b>{{bytes .Memory}}</b><span>memory in use{{if .MemoryMax}}, of {{bytes .MemoryMax}}{{end}}</span></div>
<div class="tile"><b>{{bytes .World}}</b><span>the world on disk</span></div>
<div class="tile"><b>{{printf "%.0f" .Hours}} h</b><span>played, by {{.Ever}} {{if eq .Ever 1}}player{{else}}players{{end}}</span></div>
</div>
<h2>Uptime</h2>
<div class="strip" role="img" aria-label="Uptime of each of the last 30 days">{{range .Days}}<i class="{{if lt .Share 0.0}}{{else if ge .Share 0.99}}up{{else}}down{{end}}" title="{{.Day}}: {{pct .Share}}"></i>{{end}}</div>
<p class="muted">Last 24 hours {{pct .Uptime24h}} · 7 days {{pct .Uptime7d}} · 30 days {{pct .Uptime30d}}. A minute counts as up when the game itself is running, not just this page.</p>
{{end}}

{{if .Map}}<div class="mapcard"><div><h2 style="margin:0">The world in 3D</h2><span class="muted">Fly over it in your browser. No account needed.</span></div><a class="button" href="/map/">Open the map</a></div>{{end}}

<h2>Under the hood</h2>
<dl>
<dt>Server</dt><dd>{{.Paper}}</dd>
{{if .Java}}<dt>Java</dt><dd>{{.Java}}</dd>{{end}}
<dt>Java heap</dt><dd>{{.HeapMB}} MB</dd>
<dt>World kept in</dt><dd>{{.DataDir}}{{with .Stats}}{{if .DiskTotal}}, a volume with {{bytes .DiskUsed}} of {{bytes .DiskTotal}} in use{{end}}{{end}}</dd>
{{if .FetchSecs}}<dt>Fetched in</dt><dd>{{printf "%.0f" .FetchSecs}} s</dd>{{end}}
{{if .BootSecs}}<dt>Started in</dt><dd>{{printf "%.0f" .BootSecs}} s</dd>{{end}}
<dt>Up since</dt><dd>{{.Started.Format "2006-01-02 15:04 UTC"}}</dd>
{{with .Backup}}<dt>Newest snapshot</dt><dd>{{if .Newest}}{{.Newest.Format "2006-01-02 15:04 UTC"}}{{else}}none yet{{end}}</dd>
<dt>Snapshot schedule</dt><dd>{{if .Schedule}}on, every {{.Every}}{{else}}off{{end}}</dd>
{{if .Note}}<dt>Last snapshot</dt><dd>{{.Note}}</dd>{{end}}{{end}}
<dt>Map</dt><dd>{{if .Map}}on, at <a href="/map/">/map/</a>{{else}}off{{end}}</dd>
<dt>Admin page</dt><dd>{{if .Admin}}on, at <a href="/admin">/admin</a>{{else}}off. To turn it on, set the secret variable ADMIN_TOKEN to 16 characters or more and restart.{{end}}</dd>
<dt>Numbers</dt><dd><a href="/status.json">/status.json</a></dd>
</dl>

{{if .Funnel}}<section class="cta"><h2>Run your own world</h2>
<p>This server runs on Infrared, Darkshift's platform for running software. It keeps the world backed up, draws the live map and can run a bot next to the game that builds for you. The town here was built that way.</p>
<a class="button" href="{{.Funnel}}">Book a call</a></section>{{end}}

<footer>Not an official Minecraft product. Not approved by or associated with Mojang or Microsoft.</footer>
</main>
<script>
setInterval(()=>{if(document.hidden)return;fetch('/',{cache:'no-store'}).then(r=>r.text()).then(t=>{const d=new DOMParser().parseFromString(t,'text/html').getElementById('room');if(d)document.getElementById('room').innerHTML=d.innerHTML}).catch(()=>{})},20000)
</script>
</body></html>
`))
