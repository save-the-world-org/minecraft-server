package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	minToken      = 16
	sessionCookie = "minecraft_admin"
	sessionLife   = 12 * time.Hour
	maxSessions   = 64
	wrongTries    = 5
	lockout       = time.Minute
	maxCommand    = 256
)

// admin serves /admin: the allow list, the operators, a one-line console and
// the backups, for whoever holds ADMIN_TOKEN. The token is compared and
// never logged, rendered or put in a cookie.
type admin struct {
	s     *server
	token [sha256.Size]byte
	off   bool
	now   func() time.Time
	mux   *http.ServeMux
	limit int64 // the largest upload

	mu          sync.Mutex
	sessions    map[string]time.Time // a session's id and when it ends
	wrong       int                  // wrong tokens in a row, from all callers together
	lockedUntil time.Time
}

func newAdmin(s *server, token string) *admin {
	token = strings.TrimSpace(token)
	a := &admin{s: s, token: sha256.Sum256([]byte(token)), off: len(token) < minToken, now: time.Now,
		sessions: map[string]time.Time{}, mux: http.NewServeMux(), limit: maxUpload}
	m := a.mux
	m.HandleFunc("GET /admin", a.page)
	m.HandleFunc("POST /admin/login", a.login)
	m.HandleFunc("POST /admin/logout", a.signedIn(a.logout))
	m.HandleFunc("GET /admin/players.json", a.signedIn(a.playersJSON))
	m.HandleFunc("POST /admin/players/{action}", a.signedIn(a.player))
	m.HandleFunc("POST /admin/allow-list", a.signedIn(a.allowList))
	m.HandleFunc("POST /admin/guests", a.signedIn(a.guestMode))
	m.HandleFunc("POST /admin/command", a.signedIn(a.command))
	m.HandleFunc("GET /admin/backups.json", a.signedIn(a.backupsJSON))
	m.HandleFunc("POST /admin/backups", a.signedIn(a.upload))
	m.HandleFunc("POST /admin/backups/now", a.signedIn(a.backupNow))
	m.HandleFunc("GET /admin/backups/{name}", a.signedIn(a.download))
	m.HandleFunc("POST /admin/backups/{name}/delete", a.signedIn(a.remove))
	m.HandleFunc("POST /admin/backups/{name}/restore", a.signedIn(a.restore))
	return a
}

// on says whether the admin page is there: ADMIN_TOKEN is 16 characters or more.
func (a *admin) on() bool { return !a.off }

func (a *admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.off {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// A change is a POST, and the session cookie is SameSite=Strict, so
	// another site's page cannot send one with it. A POST that says it comes
	// from another host is refused as well.
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
		a.answer(w, r, http.StatusForbidden, "This request comes from another site.")
		return
	}
	a.mux.ServeHTTP(w, r)
}

// sameOrigin is false when the browser says the request comes from another
// site. Browsers say so in Sec-Fetch-Site, which a page cannot set. Without
// it, the Origin header must name the host the request was sent to: the Host
// header, or, behind the platform's edge, which forwards to an internal
// address, the host the edge was reached on (X-Forwarded-Host). Neither
// header can be set by another site's page.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "cross-site", "same-site":
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	fwd, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	fwd = strings.TrimSpace(fwd)
	return fwd != "" && strings.EqualFold(u.Host, fwd)
}

// checkToken compares a token with ADMIN_TOKEN in constant time. After five
// wrong ones in a row it refuses every token for a minute: locked is true.
func (a *admin) checkToken(token string) (ok, locked bool) {
	sum := sha256.Sum256([]byte(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.now().Before(a.lockedUntil) {
		return false, true
	}
	if subtle.ConstantTimeCompare(sum[:], a.token[:]) == 1 {
		a.wrong = 0
		return true, false
	}
	if a.wrong++; a.wrong >= wrongTries {
		a.wrong = 0
		a.lockedUntil = a.now().Add(lockout)
	}
	return false, false
}

func (a *admin) newSession() string {
	raw := make([]byte, 32)
	rand.Read(raw)
	id := hex.EncodeToString(raw)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for old, ends := range a.sessions {
		if now.After(ends) {
			delete(a.sessions, old)
		}
	}
	for len(a.sessions) >= maxSessions { // drop the one that ends first
		first := ""
		for old, ends := range a.sessions {
			if first == "" || ends.Before(a.sessions[first]) {
				first = old
			}
		}
		delete(a.sessions, first)
	}
	a.sessions[id] = now.Add(sessionLife)
	return id
}

func (a *admin) hasSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ends, ok := a.sessions[c.Value]
	return ok && a.now().Before(ends)
}

// allowed says whether the request is signed in, by its session cookie or by
// "Authorization: Bearer <token>". Otherwise code is the answer to give.
func (a *admin) allowed(r *http.Request) (ok bool, code int, why string) {
	if a.hasSession(r) {
		return true, 0, ""
	}
	if bearer, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); found {
		ok, locked := a.checkToken(strings.TrimSpace(bearer))
		switch {
		case locked:
			return false, http.StatusTooManyRequests, "Too many wrong tokens. Try again in a minute."
		case !ok:
			return false, http.StatusUnauthorized, "That token is not right."
		}
		return true, 0, ""
	}
	return false, http.StatusUnauthorized, "Sign in at /admin, or send the header Authorization: Bearer <token>."
}

func (a *admin) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ok, code, why := a.allowed(r); !ok {
			a.answer(w, r, code, why)
			return
		}
		next(w, r)
	}
}

func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

type answer struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
	Name    string `json:"name,omitempty"`
}

// answer ends a request with one sentence: as JSON for a script, and for a
// person a redirect back to the page after a change, or a short page that
// says what went wrong.
func (a *admin) answer(w http.ResponseWriter, r *http.Request, code int, msg string, name ...string) {
	good := code < 400
	if code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	if wantsJSON(r) {
		out := answer{OK: good, Name: strings.Join(name, "")}
		if good {
			out.Message = msg
		} else {
			out.Error = msg
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(out)
		return
	}
	if good {
		// The page reloads itself once, a few seconds on, for Paper's answer.
		http.Redirect(w, r, "/admin?after=1", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	sorryPage.Execute(w, msg)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *admin) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	ok, locked := a.checkToken(strings.TrimSpace(r.PostFormValue("token")))
	switch {
	case locked:
		a.signIn(w, r, http.StatusTooManyRequests, "Too many wrong tokens. Try again in a minute.")
	case !ok:
		a.signIn(w, r, http.StatusUnauthorized, "That token is not right.")
	default:
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: a.newSession(), Path: "/admin",
			MaxAge: int(sessionLife.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		if wantsJSON(r) {
			writeJSON(w, answer{OK: true, Message: "Signed in."})
			return
		}
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	}
}

// signIn shows the sign-in form, with what went wrong when something did.
func (a *admin) signIn(w http.ResponseWriter, r *http.Request, code int, problem string) {
	if wantsJSON(r) {
		a.answer(w, r, code, problem)
		return
	}
	if code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	signInPage.Execute(w, problem)
}

func (a *admin) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/admin", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	if wantsJSON(r) {
		writeJSON(w, answer{OK: true, Message: "Signed out."})
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// players is what /admin/players.json answers.
type players struct {
	Phase     string   `json:"phase"`
	Allowed   []string `json:"allowed"`
	Operators []string `json:"operators"`
	AllowEnv  bool     `json:"allowListFromEnvironment"` // ALLOW_PLAYERS is set
	AllowOff  bool     `json:"allowListOff"`             // white-list=false: anyone can join
	Bedrock   bool     `json:"bedrock"`                  // Bedrock players can join, through Geyser and Floodgate
	GuestMode string   `json:"guestMode"`                // adventure, spectator, or "" for off
	Builders  []string `json:"builders"`                 // guests who may build while a guest mode is on
	Online    []string `json:"online"`
	Log       []string `json:"log"`
	detail    string
}

func (a *admin) players() players {
	dir := a.s.serverDir
	phase, detail := a.s.st.get()
	_, env := os.LookupEnv("ALLOW_PLAYERS")
	mode, builders, online := a.s.guests.view()
	return players{
		Bedrock:   a.s.bedrock.on,
		GuestMode: mode,
		Builders:  builders,
		Online:    online,
		Phase:     phase,
		detail:    detail,
		Allowed:   append([]string{}, listedNames(filepath.Join(dir, "whitelist.json"))...),
		Operators: append([]string{}, listedNames(filepath.Join(dir, "ops.json"))...),
		AllowEnv:  env,
		AllowOff:  propIs(filepath.Join(dir, "server.properties"), "white-list", "false"),
		Log:       a.s.logs.tail(),
	}
}

// propIs says whether a server.properties file sets key to value.
func propIs(path, key, value string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return slices.Contains(strings.Split(strings.ReplaceAll(string(raw), "\r", ""), "\n"), key+"="+value)
}

func (a *admin) playersJSON(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.players()) }

// The console command behind each of the four changes to the players.
var playerActions = map[string]string{
	"allow":  "whitelist add ",
	"remove": "whitelist remove ",
	"op":     "op ",
	"deop":   "deop ",
}

func (a *admin) player(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	command, ok := playerActions[action]
	builder := action == "builder" || action == "unbuilder"
	if !ok && !builder {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	name := strings.TrimSpace(r.PostFormValue("name"))
	if !playerName.MatchString(name) {
		a.answer(w, r, http.StatusBadRequest, "That is not a Minecraft name: 1 to 16 letters, digits and underscores.")
		return
	}
	if builder {
		lines, err := a.s.guests.setBuilder(name, action == "builder", a.ops())
		a.kept(w, r, lines, err)
		return
	}
	a.send(w, r, command+name)
}

func (a *admin) ops() []string { return listedNames(filepath.Join(a.s.serverDir, "ops.json")) }

// kept answers a change to the guests' setting, which is kept on the volume
// whether or not the server runs, and sends what it means for the players
// online when it does.
func (a *admin) kept(w http.ResponseWriter, r *http.Request, lines []string, err error) {
	if errors.Is(err, errGuestMode) {
		a.answer(w, r, http.StatusBadRequest, sentence(err.Error()))
		return
	}
	if err != nil {
		a.answer(w, r, http.StatusInternalServerError, "The setting could not be kept: "+sentence(err.Error()))
		return
	}
	for _, line := range lines {
		a.s.console.send(line) // no server, no players online: nothing is lost
	}
	a.answer(w, r, http.StatusOK, "Kept. It holds for everyone who joins from now on.")
}

// allowList turns Paper's allow list on or off. Paper writes the change to
// server.properties itself, so it outlives a restart.
func (a *admin) allowList(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	switch r.PostFormValue("on") {
	case "true":
		a.send(w, r, "whitelist on")
	case "false":
		a.send(w, r, "whitelist off")
	default:
		a.answer(w, r, http.StatusBadRequest, "Say on=true or on=false.")
	}
}

func (a *admin) guestMode(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	lines, err := a.s.guests.setMode(strings.TrimSpace(r.PostFormValue("mode")), a.ops())
	a.kept(w, r, lines, err)
}

func (a *admin) command(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	line, err := consoleLine(r.PostFormValue("command"))
	if err != nil {
		a.answer(w, r, http.StatusBadRequest, err.Error())
		return
	}
	a.send(w, r, line)
}

// consoleLine makes one console command of what a person typed: one line, no
// leading slash, at most 256 characters, and not a command that ends the
// server.
func consoleLine(typed string) (string, error) {
	line := strings.TrimPrefix(strings.TrimSpace(oneLine(typed)), "/")
	if line == "" {
		return "", errors.New("Type a command.")
	}
	if utf8.RuneCountInString(line) > maxCommand {
		return "", fmt.Errorf("A command is at most %d characters.", maxCommand)
	}
	switch first, _, _ := strings.Cut(line, " "); strings.ToLower(first) {
	case "stop", "minecraft:stop", "restart", "spigot:restart":
		return "", errors.New("This console does not stop the server: the platform restarts it. Restart the environment there.")
	}
	return line, nil
}

// send writes a command to Paper, which only takes one while it is running.
func (a *admin) send(w http.ResponseWriter, r *http.Request, line string) {
	if phase, _ := a.s.st.get(); phase != "running" {
		a.answer(w, r, http.StatusConflict, sentence((&notNow{phase}).Error()))
		return
	}
	if err := a.s.console.send(line); err != nil {
		a.answer(w, r, http.StatusConflict, sentence(err.Error()))
		return
	}
	a.answer(w, r, http.StatusOK, "Sent. Paper answers in its log, at /admin and in /admin/players.json.")
}

// sentence gives an error's text a capital and a full stop.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

// backupList is what /admin/backups.json answers.
type backupList struct {
	Schedule  bool           `json:"schedule"`
	Every     string         `json:"every,omitempty"`
	Keep      int            `json:"keep"`
	Busy      string         `json:"busy,omitempty"`
	Note      string         `json:"note,omitempty"`
	Restore   string         `json:"restore,omitempty"`
	Snapshots []snapshotInfo `json:"snapshots"` // newest first
}

func (a *admin) backupList() backupList {
	b := a.s.backups
	out := backupList{Schedule: b.every > 0, Keep: b.keep, Snapshots: append([]snapshotInfo{}, b.list()...)}
	if out.Schedule {
		out.Every = b.every.String()
	}
	slices.Reverse(out.Snapshots)
	b.state.Lock()
	out.Busy, out.Note, out.Restore = b.busy, b.note, b.restore
	b.state.Unlock()
	return out
}

func (a *admin) backupsJSON(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.backupList()) }

// problem answers with the code that fits why a snapshot or a restore cannot
// be done now.
func (a *admin) problem(w http.ResponseWriter, r *http.Request, err error) {
	var phase *notNow
	var bad *badArchive
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, os.ErrNotExist):
		a.answer(w, r, http.StatusNotFound, "There is no such snapshot.")
	case errors.Is(err, errBusy), errors.As(err, &phase):
		a.answer(w, r, http.StatusConflict, sentence(err.Error()))
	case errors.As(err, &tooBig):
		a.answer(w, r, http.StatusRequestEntityTooLarge, "A snapshot to upload is at most 2 GiB.")
	case errors.As(err, &bad):
		a.answer(w, r, http.StatusBadRequest, sentence(err.Error()))
	default:
		a.answer(w, r, http.StatusInternalServerError, sentence(err.Error()))
	}
}

// backupNow starts a snapshot and answers at once: how it went is in the
// note on the page and in /admin/backups.json.
func (a *admin) backupNow(w http.ResponseWriter, r *http.Request) {
	take, err := a.s.snapshotStart()
	if err != nil {
		a.problem(w, r, err)
		return
	}
	go take()
	a.answer(w, r, http.StatusAccepted, "A snapshot is being taken. See /admin/backups.json.")
}

func (a *admin) download(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	p, ok := a.s.backups.path(name)
	if !ok {
		a.problem(w, r, os.ErrNotExist)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		a.problem(w, r, os.ErrNotExist)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		a.problem(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func (a *admin) remove(w http.ResponseWriter, r *http.Request) {
	b := a.s.backups
	p, ok := b.path(r.PathValue("name"))
	if !ok {
		a.problem(w, r, os.ErrNotExist)
		return
	}
	if !b.mu.TryLock() { // not the one a restore is reading
		a.problem(w, r, errBusy)
		return
	}
	defer b.mu.Unlock()
	if err := os.Remove(p); err != nil {
		a.problem(w, r, err)
		return
	}
	a.answer(w, r, http.StatusOK, "Deleted.")
}

// upload takes a snapshot in the request's body: the file itself, or a
// browser form's file field. It is written to the volume as it arrives and
// kept only when it reads as a snapshot.
func (a *admin) upload(w http.ResponseWriter, r *http.Request) {
	var body io.Reader = http.MaxBytesReader(w, r.Body, a.limit)
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
		r.Body = io.NopCloser(body)
		parts, err := r.MultipartReader()
		if err != nil {
			a.answer(w, r, http.StatusBadRequest, "The form could not be read.")
			return
		}
		body = nil
		for body == nil {
			part, err := parts.NextPart()
			if err != nil {
				a.answer(w, r, http.StatusBadRequest, "Choose a snapshot file to upload.")
				return
			}
			if part.FileName() != "" {
				body = part
			}
		}
	}
	name, err := a.s.backups.upload(body)
	if err != nil {
		a.problem(w, r, err)
		return
	}
	a.answer(w, r, http.StatusCreated, "Uploaded. Restore it to put it in place.", name)
}

// restore hands the snapshot to the supervisor and answers at once: the
// phase is restoring until it is done, and how it went is on the page and in
// /admin/backups.json.
func (a *admin) restore(w http.ResponseWriter, r *http.Request) {
	if err := a.s.requestRestore(r.PathValue("name")); err != nil {
		a.problem(w, r, err)
		return
	}
	a.answer(w, r, http.StatusAccepted, "The restore has started. See /status.json for the phase and /admin/backups.json for how it went.")
}

// adminView is what the admin page shows.
type adminView struct {
	players
	Detail  string
	Running bool
	Backups backupList
	Refresh bool
	Played  []playerRow
}

func (a *admin) page(w http.ResponseWriter, r *http.Request) {
	if !a.hasSession(r) {
		if r.Header.Get("Authorization") != "" || wantsJSON(r) {
			if ok, code, why := a.allowed(r); !ok {
				a.answer(w, r, code, why)
				return
			}
		} else {
			a.signIn(w, r, http.StatusOK, "")
			return
		}
	}
	p := a.players()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	adminPage.Execute(w, adminView{players: p, Detail: p.detail, Running: p.Phase == "running",
		Backups: a.backupList(), Refresh: r.URL.Query().Get("after") != "", Played: a.s.stats.players()})
}

var adminFuncs = template.FuncMap{
	"size": func(n int64) string {
		if n < 1<<20 {
			return fmt.Sprintf("%.0f kB", float64(n)/(1<<10))
		}
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	},
}

const adminStyle = `<link rel="icon" href="/goat.svg" type="image/svg+xml">
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Syncopate:wght@700&display=swap">` + brandStyle + `<style>
main{max-width:50rem}
nav{display:flex;flex-wrap:wrap;gap:.4rem 1rem;margin:1rem 0;padding:.6rem 0;border-bottom:1px solid var(--line);font-size:.9rem}
form{display:inline}form.row{display:flex;gap:.5rem;margin:.5rem 0;flex-wrap:wrap}
input[type=text],input[type=password]{font:inherit;padding:.35rem .6rem;border-radius:.4rem;border:1px solid var(--line);background:#00131a;color:inherit;flex:1;min-width:10rem}
pre{background:#00131a;padding:.8rem;border-radius:.4rem;overflow:auto;max-height:24rem;font-size:.8rem;line-height:1.35}
ol li{margin:.4rem 0}
</style>`

var adminPage = template.Must(template.New("admin").Funcs(adminFuncs).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="4;url=/admin">{{end}}
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<header class="brand"><img src="/goat.svg" alt="Darkshift" width="30" height="31"><span>Control room · admin</span></header>
<h1>Minecraft server admin</h1>
<nav><a href="/">Control room</a><a href="#players">Players</a><a href="#guests">Guests</a><a href="#console">Console</a><a href="#backups">Backups</a><a href="#restore">How to restore</a></nav>
<p><span class="phase {{.Phase}}">{{.Phase}}</span> {{.Detail}}
<form method="post" action="/admin/logout" style="float:right"><button>Sign out</button></form></p>
{{if not .Running}}<p class="note">The server takes commands only while it is running. The lists below are what is on the volume.</p>{{end}}

<h2 id="players">Allowed players</h2>
{{if .AllowEnv}}<p class="note">ALLOW_PLAYERS is set. The allow list is brought back to that setting on every start, so a change made here lasts only until then. To keep changes made here, remove ALLOW_PLAYERS.</p>{{end}}
{{if .AllowOff}}<p class="note">The allow list is off, so anyone with the address can join.</p>
<form class="row" method="post" action="/admin/allow-list"><input type="hidden" name="on" value="true"><button>Turn the allow list on</button></form>
{{else}}<p>The allow list is on: only the players below, and the operators, can join.</p>
<form class="row" method="post" action="/admin/allow-list" onsubmit="return confirm('Let anyone with the address join?')"><input type="hidden" name="on" value="false"><button class="danger">Turn the allow list off</button></form>{{end}}
{{if .Bedrock}}<p><small>Bedrock players join through Floodgate, by their Xbox gamertag, and show here with a dot before it. To allow one, send <code>fwhitelist add &lt;gamertag&gt;</code> in the console.</small></p>{{end}}
<table>{{range .Allowed}}<tr><td>{{.}}</td><td><form method="post" action="/admin/players/remove"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/allow"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required><button>Allow</button></form>

<h2>Operators</h2>
<table>{{range .Operators}}<tr><td>{{.}}</td><td><form method="post" action="/admin/players/deop"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/op"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required><button>Make operator</button></form>

<h2 id="guests">Guests</h2>
<p>A guest is anyone who is not an operator. {{if eq .GuestMode "adventure"}}Guests are in <b>adventure</b> mode: they walk around and use doors and buttons, and cannot break or place a block.{{else if eq .GuestMode "spectator"}}Guests are in <b>spectator</b> mode: they fly through the world and touch nothing.{{else}}Guest mode is <b>off</b>: a guest plays in the game's own mode, survival unless you changed it, and can break and place blocks.{{end}}</p>
<form class="row" method="post" action="/admin/guests">
<button name="mode" value="adventure"{{if eq .GuestMode "adventure"}} disabled{{end}}>Look, don't touch</button>
<button name="mode" value="spectator"{{if eq .GuestMode "spectator"}} disabled{{end}}>Watch only</button>
<button name="mode" value="off"{{if not .GuestMode}} disabled{{end}}>Off</button></form>
<small>It is set when a player joins, and now for everyone online. An operator is never changed.</small>
<h3>Builders</h3>
<p><small>Guests who may build while a guest mode is on: they are put in survival.</small></p>
<table>{{range .Builders}}<tr><td>{{.}}</td><td><form method="post" action="/admin/players/unbuilder"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/builder"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required><button>Let them build</button></form>
<p><small>Online now: {{range $i, $n := .Online}}{{if $i}}, {{end}}{{$n}}{{else}}nobody{{end}}.</small></p>

<h2>Who has played</h2>
<table><tr><th>Player</th><th>First seen</th><th>Last seen</th><th>Visits</th><th>Hours</th></tr>
{{range .Played}}<tr><td>{{.Name}}{{if .Online}} <small>· online</small>{{end}}</td><td>{{.First.Format "2006-01-02"}}</td><td>{{.Last.Format "2006-01-02 15:04"}}</td><td>{{.Joins}}</td><td>{{printf "%.1f" .Hours}}</td></tr>
{{else}}<tr><td colspan="5"><small>Nobody yet. Counted from the first join after this page was added.</small></td></tr>{{end}}</table>

<h2 id="console">Console</h2>
<form class="row" method="post" action="/admin/command"><input type="text" name="command" maxlength="256" placeholder="One command, such as: list" required><button>Send</button></form>
<small>The server looks a name up with Mojang and answers here. <a href="/admin">Reload</a> to see newer lines.</small>
<pre>{{range .Log}}{{.}}
{{else}}No lines yet.{{end}}</pre>

<h2 id="backups">Backups</h2>
{{with .Backups}}
<p>{{if .Schedule}}A snapshot is taken every {{.Every}} while the server runs.{{else}}The schedule is off.{{end}} The newest {{.Keep}} are kept.
Snapshots are on the same volume as the world: download one to keep a copy elsewhere.</p>
{{if .Busy}}<p class="note">Now: {{.Busy}}.</p>{{end}}
{{if .Note}}<p class="note">{{.Note}}</p>{{end}}
{{if .Restore}}<p class="note">{{.Restore}}</p>{{end}}
<table><tr><th>Snapshot</th><th>Size</th><th></th></tr>
{{range .Snapshots}}<tr><td>{{.Name}}</td><td>{{size .Size}}</td><td>
<a href="/admin/backups/{{.Name}}">Download</a>
<form method="post" action="/admin/backups/{{.Name}}/restore" onsubmit="return confirm('Stop the server and restore this snapshot? Everyone playing is dropped.')"><button>Restore</button></form>
<form method="post" action="/admin/backups/{{.Name}}/delete" onsubmit="return confirm('Delete this snapshot?')"><button class="danger">Delete</button></form>
</td></tr>{{else}}<tr><td><small>None yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/backups/now"><button>Back up now</button></form>
<form class="row" method="post" action="/admin/backups" enctype="multipart/form-data"><input type="file" name="snapshot" accept=".gz,.tgz,application/gzip" required><button>Upload</button></form>
{{end}}

<h2 id="restore">How to restore</h2>
<p>There are two kinds of copy of this world. Pick the newest one from before whatever went wrong.</p>
<h3>1. A snapshot on this page</h3>
<ol>
<li>Find the snapshot under <a href="#backups">Backups</a>. Its name is the time it was taken, in UTC: <code>20261216T120000Z</code> is 16 December 2026, 12:00 UTC.</li>
<li>Press <b>Restore</b> beside it. The server stops, which drops everyone playing.</li>
<li>A snapshot of the world as it is now is taken first, named with <code>-before-restore</code>, so a restore can itself be undone the same way.</li>
<li>The snapshot replaces the world and the server starts again, in about a minute. The control room says <code>restoring</code> meanwhile. If the snapshot cannot be put in place, the world from before is put back.</li>
<li>The map draws the restored world again over the next few minutes.</li>
</ol>
<p><small>Snapshots live on the same disk as the world. They undo griefing or a bad change, not the loss of the disk. Download one now and then to keep it somewhere else.</small></p>
<h3>2. A copy Infrared keeps off this server</h3>
<p>When the environment has backups on, Infrared also copies the whole disk to storage of its own, encrypted with a key only your organization's copies use. Those copies survive losing the disk. To bring one back, ask Darkshift and say which copy you want; doing it yourself, from Infrared, is coming.</p>
<h3>3. A world from somewhere else</h3>
<ol>
<li>Pack the server's folder, the one that holds <code>world/</code> and <code>server.properties</code>, as a <code>.tar.gz</code>.</li>
<li>Upload it under <a href="#backups">Backups</a>. It is kept only if it reads as a snapshot.</li>
<li>Press <b>Restore</b> beside it.</li>
</ol>
<p><small>A Bedrock world, from a console or a phone, has to be converted to a Java world first.</small></p>
</main></body></html>
`))

var signInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<h1>Minecraft server admin</h1>
{{if .}}<p class="note">{{.}}</p>{{end}}
<form class="row" method="post" action="/admin/login"><input type="password" name="token" placeholder="The admin token" autocomplete="current-password" required autofocus><button>Sign in</button></form>
<small>The token is the value of ADMIN_TOKEN.</small>
</main></body></html>
`))

var sorryPage = template.Must(template.New("sorry").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<h1>Minecraft server admin</h1>
<p class="note">{{.}}</p>
<p><a href="/admin">Back to the admin page</a></p>
</main></body></html>
`))
