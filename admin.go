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
	"strconv"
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
	// The longest command Minecraft takes: a setblock of a chest with its
	// items, from the API, is longer than a line anyone types.
	maxCommand = 32500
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
	m.HandleFunc("POST /admin/backups/{name}/name", a.signedIn(a.nameSnapshot))
	m.HandleFunc("POST /admin/backups/{name}/pin", a.signedIn(a.pin(true)))
	m.HandleFunc("POST /admin/backups/{name}/unpin", a.signedIn(a.pin(false)))
	m.HandleFunc("POST /admin/backups/settings", a.signedIn(a.backupSettings))
	m.HandleFunc("POST /admin/backups/tidy", a.signedIn(a.tidy))
	m.HandleFunc("POST /admin/upload/{id}", a.signedIn(a.part))
	m.HandleFunc("POST /admin/upload/{id}/done", a.signedIn(a.partsDone))
	m.HandleFunc("POST /admin/map/pins", a.signedIn(a.pinsAt))
	m.HandleFunc("POST /admin/welcome", a.signedIn(a.welcomeAt))
	m.HandleFunc("GET /admin/showcase.json", a.signedIn(a.showcaseJSON))
	m.HandleFunc("POST /admin/showcase/build", a.signedIn(a.showcaseAsk("build")))
	m.HandleFunc("POST /admin/showcase/publish", a.signedIn(a.showcaseAsk("publish")))
	m.HandleFunc("POST /admin/showcase/next", a.signedIn(a.showcaseNext))
	m.HandleFunc("POST /admin/showcase/status", a.signedIn(a.showcaseStatus))
	m.HandleFunc("GET /admin/showcase/map.tar", a.signedIn(a.showcaseMap))
	m.HandleFunc("GET /admin/showcase/pins.json", a.signedIn(a.showcasePins))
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
			return false, http.StatusTooManyRequests, "Too many wrong passwords. Try again in a minute."
		case !ok:
			return false, http.StatusUnauthorized, "That password is not right."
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
		// What was done shows at the top of the page for a few seconds,
		// through a cookie that only this host can set (__Host-), and the
		// page opens at the section the change was made in. It reloads
		// itself once, a few seconds on, for Paper's answer.
		http.SetCookie(w, &http.Cookie{Name: saidCookie, Value: url.QueryEscape(msg), Path: "/",
			MaxAge: 15, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/admin?after=1"+sectionFor(r.URL.Path), http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	sorryPage.Execute(w, msg)
}

// saidCookie carries what a change did to the page it redirects to.
const saidCookie = "__Host-admin-said"

// said is the last change's message, while its cookie lasts.
func said(r *http.Request) string {
	c, err := r.Cookie(saidCookie)
	if err != nil {
		return ""
	}
	msg, err := url.QueryUnescape(c.Value)
	if err != nil || len(msg) > 300 {
		return ""
	}
	return msg
}

// sectionFor is the part of the page a change was made in.
func sectionFor(path string) string {
	switch {
	case strings.HasPrefix(path, "/admin/players/op"), strings.HasPrefix(path, "/admin/players/deop"):
		return "#operators"
	case strings.HasPrefix(path, "/admin/players/builder"), strings.HasPrefix(path, "/admin/players/unbuilder"), path == "/admin/guests":
		return "#guests"
	case strings.HasPrefix(path, "/admin/players"), path == "/admin/allow-list":
		return "#players"
	case path == "/admin/command":
		return "#console"
	case strings.HasPrefix(path, "/admin/backups"):
		return "#backups"
	case strings.HasPrefix(path, "/admin/showcase"):
		return "#showcase"
	}
	return ""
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
		a.signIn(w, r, http.StatusTooManyRequests, "Too many wrong passwords. Try again in a minute.")
	case !ok:
		a.signIn(w, r, http.StatusUnauthorized, "That password is not right.")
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
	Map       *mapView `json:"map,omitempty"` // how far the web map is drawn, while it is on and the game runs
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
		Map:       a.mapView(),
		Log:       a.s.logs.tail(),
	}
}

func (a *admin) mapView() *mapView {
	if !a.s.webMap.on {
		return nil
	}
	return a.s.mapDrawn.view()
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
	// A Bedrock player is allowed through Floodgate, by their Xbox gamertag,
	// whose spaces Floodgate spells as underscores. Floodgate lists them with
	// a dot before the name, and takes them off its own way too.
	bedrock := a.s.bedrock.on && r.PostFormValue("edition") == "bedrock"
	if bedrock {
		name = strings.TrimPrefix(strings.ReplaceAll(name, " ", "_"), ".")
	}
	if !playerName.MatchString(name) {
		a.answer(w, r, http.StatusBadRequest, "That is not a Minecraft name: 1 to 16 letters, digits and underscores.")
		return
	}
	if builder {
		lines, err := a.s.guests.setBuilder(name, action == "builder", a.ops())
		a.kept(w, r, lines, err)
		return
	}
	switch {
	case action == "allow" && bedrock:
		command = "fwhitelist add "
	case action == "remove" && strings.HasPrefix(name, "."):
		command, name = "fwhitelist remove ", name[1:]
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
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10) // a long command, form-encoded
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
	a.answer(w, r, http.StatusOK, "Sent. The server's answer shows in the console on the admin page and in /admin/players.json.")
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
	Set       bool           `json:"setOnPage"` // the schedule was chosen on this page
	Covered   []snapshotInfo `json:"covered,omitempty"`
	Pinned    int            `json:"pinned"` // how many are pinned, kept besides the newest Keep
	DiskUsed  int64          `json:"diskUsedBytes"`
	Copies    copyCost       `json:"infraredCopies"`
}

// Infrared copies the server's volume on its own schedule, set in the
// Product (every 6 hours, kept 7 days), at the hosted plane's proposed price
// of $0.10 a GiB a month with a $5 minimum, not charged yet. Each copy is the
// whole volume, snapshots included, so what this page keeps is copied again
// in every one.
const (
	copiesKept     = 28 // 7 days of copies every 6 hours
	copyPricePerGi = 0.10
	copyMinimum    = 5.0
)

type copyCost struct {
	Count   int     `json:"count"`
	Bytes   int64   `json:"bytes"`   // the most they hold: the volume as used now, each time
	Dollars float64 `json:"dollars"` // a month, at the proposed price
}

func costOfCopies(used int64) copyCost {
	c := copyCost{Count: copiesKept, Bytes: used * copiesKept}
	c.Dollars = max(copyMinimum, float64(c.Bytes)/(1<<30)*copyPricePerGi)
	return c
}

func (a *admin) backupList() backupList {
	b := a.s.backups
	every, keep := b.settings()
	out := backupList{Schedule: every > 0, Keep: keep, Snapshots: append([]snapshotInfo{}, b.list()...)}
	if out.Schedule {
		out.Every = every.String()
	}
	slices.Reverse(out.Snapshots)
	for _, s := range out.Snapshots {
		if s.Pinned {
			out.Pinned++
		}
	}
	out.Covered = b.covered()
	out.DiskUsed = a.s.stats.view().DiskUsed
	out.Copies = costOfCopies(out.DiskUsed)
	b.state.Lock()
	out.Busy, out.Note, out.Restore, out.Set = b.busy, b.note, b.restore, b.set
	b.state.Unlock()
	return out
}

// backupSettings sets how often a snapshot is taken and how many stay, from
// the page: every (6h, 12h, 24h or off) and keep (1 to 10).
func (a *admin) backupSettings(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	every, err := time.ParseDuration(r.FormValue("every"))
	if r.FormValue("every") == "off" {
		every, err = 0, nil
	}
	keep, kerr := strconv.Atoi(r.FormValue("keep"))
	if err != nil || kerr != nil {
		a.answer(w, r, http.StatusBadRequest, sentence(errBackupSettings.Error()))
		return
	}
	if err := a.s.backups.setSettings(every, keep); err != nil {
		a.problem(w, r, err)
		return
	}
	msg := fmt.Sprintf("Saved: a snapshot every %s, and the newest %d kept.", everyText(every.String()), keep)
	if every == 0 {
		msg = fmt.Sprintf("Saved: no snapshots on a schedule, and the newest %d kept.", keep)
	}
	a.answer(w, r, http.StatusOK, msg)
}

// tidy deletes the uploads a newer scheduled snapshot already holds.
func (a *admin) tidy(w http.ResponseWriter, r *http.Request) {
	n, bytes, err := a.s.backups.tidy()
	if err != nil {
		a.problem(w, r, err)
		return
	}
	a.answer(w, r, http.StatusOK, fmt.Sprintf("Deleted %d upload%s, %.0f MB.", n, map[bool]string{true: "", false: "s"}[n == 1], float64(bytes)/(1<<20)))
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
	case errors.Is(err, errPinned):
		a.answer(w, r, http.StatusConflict, sentence(err.Error()))
	case errors.Is(err, errBackupSettings), errors.Is(err, errLabel), errors.As(err, new(*errLabelTaken)):
		a.answer(w, r, http.StatusBadRequest, sentence(err.Error()))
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
// The form may give it a name (name) and pin it (pin=on).
func (a *admin) backupNow(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	b := a.s.backups
	label, err := b.checkLabel(r.FormValue("name"))
	if err != nil {
		a.problem(w, r, err)
		return
	}
	pin := r.FormValue("pin") != ""
	take, err := a.s.snapshotStart()
	if err != nil {
		a.problem(w, r, err)
		return
	}
	go func() {
		name, err := take()
		if err != nil || (label == "" && !pin) {
			return
		}
		if err := b.setMark(name, &label, &pin); err != nil {
			b.setNote("snapshot %s taken, but not named or pinned: %v", name, err)
		}
	}()
	msg := "A snapshot is being taken."
	switch {
	case label != "" && pin:
		msg = fmt.Sprintf("A snapshot called %q is being taken, and will be pinned.", label)
	case label != "":
		msg = fmt.Sprintf("A snapshot called %q is being taken.", label)
	case pin:
		msg = "A snapshot is being taken, and will be pinned."
	}
	a.answer(w, r, http.StatusAccepted, msg+" See /admin/backups.json.")
}

// nameSnapshot gives a snapshot a name of its own, from the form's name: one
// no other snapshot has. An empty name takes its name away.
func (a *admin) nameSnapshot(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	b := a.s.backups
	name, ok := b.find(r.PathValue("name"))
	if !ok {
		a.problem(w, r, os.ErrNotExist)
		return
	}
	label := r.FormValue("name")
	if err := b.setMark(name, &label, nil); err != nil {
		a.problem(w, r, err)
		return
	}
	if label, _ = cleanLabel(label); label == "" {
		a.answer(w, r, http.StatusOK, "Its name is taken away.", name)
		return
	}
	a.answer(w, r, http.StatusOK, fmt.Sprintf("Named %q.", label), name)
}

// pin pins a snapshot, or unpins it.
func (a *admin) pin(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b := a.s.backups
		name, ok := b.find(r.PathValue("name"))
		if !ok {
			a.problem(w, r, os.ErrNotExist)
			return
		}
		if err := b.setMark(name, nil, &on); err != nil {
			a.problem(w, r, err)
			return
		}
		if on {
			a.answer(w, r, http.StatusOK, "Pinned: the schedule will not delete it.", name)
			return
		}
		a.answer(w, r, http.StatusOK, "Unpinned: it counts toward how many are kept again.", name)
	}
}

func (a *admin) download(w http.ResponseWriter, r *http.Request) {
	name, ok := a.s.backups.find(r.PathValue("name"))
	p, found := a.s.backups.path(name)
	if !ok || !found {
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
	label := ""
	for _, s := range a.s.backups.list() {
		if s.Name == name {
			label = s.Label
		}
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+downloadName(name, label)+`"`)
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func (a *admin) remove(w http.ResponseWriter, r *http.Request) {
	b := a.s.backups
	name, ok := b.find(r.PathValue("name"))
	if !ok {
		a.problem(w, r, os.ErrNotExist)
		return
	}
	if err := b.remove(name); err != nil {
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

// part adds one part of an upload in parts: POST /admin/upload/<id>?offset=<n>
// with up to 64 MB of the file as the body, offset 0 first and then the size
// so far, which each answer gives. POST /admin/upload/<id>/done keeps it.
func (a *admin) part(w http.ResponseWriter, r *http.Request) {
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		a.answer(w, r, http.StatusBadRequest, "Say where this part starts, as ?offset=<bytes so far>.")
		return
	}
	size, err := a.s.backups.addPart(r.PathValue("id"), offset, http.MaxBytesReader(w, r.Body, maxPart))
	var gap *errPartOffset
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &gap):
		a.answer(w, r, http.StatusConflict, sentence(err.Error()))
	case errors.As(err, &tooBig) && tooBig.Limit == maxPart:
		a.answer(w, r, http.StatusRequestEntityTooLarge, "One part is at most 64 MB.")
	case err != nil:
		a.problem(w, r, err)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			OK   bool  `json:"ok"`
			Size int64 `json:"size"`
		}{true, size})
	}
}

func (a *admin) partsDone(w http.ResponseWriter, r *http.Request) {
	name, err := a.s.backups.finishParts(r.PathValue("id"))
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
	Detail    string
	Running   bool
	Backups   backupList
	Refresh   bool
	Played    []playerRow
	Welcomes  []welcome
	Showcase  studioView
	SiteSetup string // where this world gets a showcase site of its own, when it has none
	Said      string // what the last change did, for a few seconds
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
	adminPage.Execute(w, adminView{players: p, Welcomes: a.s.welcomes.list(), Detail: p.detail, Running: p.Phase == "running",
		Backups: a.backupList(), Refresh: r.URL.Query().Get("after") != "", Played: a.s.stats.players(), Said: said(r), Showcase: a.s.showcase.view(), SiteSetup: siteSetupURL()})
}

var adminFuncs = template.FuncMap{
	"gb":      func(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) },
	"dollars": func(d float64) string { return fmt.Sprintf("$%.0f", d) },
	"seq": func(from, to int) []int {
		var out []int
		for i := from; i <= to; i++ {
			out = append(out, i)
		}
		return out
	},
	"size": func(n int64) string {
		if n < 1<<20 {
			return fmt.Sprintf("%.0f kB", float64(n)/(1<<10))
		}
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	},
	// iso is a time for a <time> element, which the page's script shows in
	// the reader's own time zone; utc is what shows without the script.
	"iso": func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"utc": func(t time.Time) string { return t.UTC().Format("Mon 2 Jan 2006, 15:04 UTC") },
	"kind": func(name string) string {
		switch {
		case strings.Contains(name, beforeRestore):
			return "Taken before a restore"
		case strings.Contains(name, uploaded):
			return "Uploaded"
		}
		return "Snapshot"
	},
	"every": everyText,
}

// everyText says a schedule's Go duration, 6h0m0s, as a person would: 6 hours.
func everyText(d string) string {
	v, err := time.ParseDuration(d)
	if err != nil || v <= 0 {
		return d
	}
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case v%time.Hour == 0:
		return unit(int(v/time.Hour), "hour")
	case v%time.Minute == 0:
		return unit(int(v/time.Minute), "minute")
	}
	return v.String()
}

const adminStyle = `<link rel="icon" href="/goat.svg" type="image/svg+xml">
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Syncopate:wght@700&display=swap">` + brandStyle + `<style>
main{max-width:50rem}
nav{position:sticky;top:0;z-index:1;background:var(--dark);display:flex;flex-wrap:wrap;gap:.4rem 1rem;margin:1rem 0;padding:.6rem 0;border-bottom:1px solid var(--line);font-size:.9rem}
h2{scroll-margin-top:4rem}
form{display:inline}form.row{display:flex;gap:.5rem;margin:.5rem 0;flex-wrap:wrap;align-items:center}
input[type=text],input[type=password],select{font:inherit;padding:.35rem .6rem;border-radius:.4rem;border:1px solid var(--line);background:#00131a;color:inherit}
input[type=text],input[type=password]{flex:1;min-width:0;width:10rem}
input[type=file]{max-width:100%;color:var(--muted)}
pre{background:#00131a;padding:.8rem;border-radius:.4rem;overflow:auto;max-height:24rem;font-size:.8rem;line-height:1.35;white-space:pre-wrap;overflow-wrap:anywhere}
ol li{margin:.4rem 0}
.scroll{overflow-x:auto}
td.act{text-align:right}td.act>*{margin:.15rem 0 .15rem .3rem}
td.act a{display:inline-block;padding:.35rem .4rem}
.done{background:var(--panel);border-left:3px solid var(--green);padding:.5rem .8rem;margin:.8rem 0}
progress{width:100%;height:1rem;accent-color:var(--green)}
.cost{background:var(--panel);border-left:3px solid var(--line, #888);padding:.5rem .8rem;margin:.8rem 0}.cost p{margin:.3rem 0}
label{display:inline-flex;gap:.4rem;align-items:center}
.summary{display:flex;flex-wrap:wrap;gap:.4rem 1.4rem;align-items:center;margin:.6rem 0}
.pill{display:inline-block;padding:0 .5rem;border-radius:1rem;background:var(--teal);font-size:.75rem;margin-left:.4rem;vertical-align:middle}
.sub{display:block;font-size:.75rem;color:var(--muted);overflow-wrap:anywhere}
@media (max-width:34rem){th.hide,td.hide{display:none}}
</style>`

// adminScript shows every <time> in the reader's own time zone, with how long
// ago it was where asked; keeps the console and who is online current; and
// stops a form from being sent twice.
const adminScript = `<script>
(function(){
var rtf=window.Intl&&Intl.RelativeTimeFormat?new Intl.RelativeTimeFormat(undefined,{numeric:'auto'}):null;
function ago(d){if(!rtf)return'';var s=(d-Date.now())/1000,a=Math.abs(s),u=a<60?['second',1]:a<3600?['minute',60]:a<86400?['hour',3600]:['day',86400];return rtf.format(Math.round(s/u[1]),u[0]);}
function times(){document.querySelectorAll('time[datetime]').forEach(function(t){var d=new Date(t.getAttribute('datetime'));if(isNaN(d))return;
var f=t.hasAttribute('data-date')?d.toLocaleDateString(undefined,{day:'numeric',month:'short',year:'numeric'}):d.toLocaleString(undefined,{weekday:'short',day:'numeric',month:'short',hour:'numeric',minute:'2-digit'});
t.title=d.toString();t.textContent=t.hasAttribute('data-ago')?f+' · '+ago(d):f;});}
times();setInterval(times,60000);
if(/[?&]after=/.test(location.search))setTimeout(function(){location.replace('/admin'+location.hash)},4000);
document.querySelectorAll('form').forEach(function(f){f.addEventListener('submit',function(){var b=f.querySelector('button[type=submit],button:not([type])');
setTimeout(function(){if(b){b.disabled=true;b.textContent=f.dataset.busy||'Working…';}},0);});});
var pre=document.getElementById('log'),online=document.getElementById('online');
if(pre)pre.scrollTop=pre.scrollHeight;
function poll(){if(document.hidden)return;fetch('/admin/players.json',{headers:{Accept:'application/json'},credentials:'same-origin'}).then(function(r){return r.ok?r.json():null}).then(function(p){if(!p)return;
if(pre&&p.log){var end=pre.scrollTop+pre.clientHeight>=pre.scrollHeight-8;pre.textContent=p.log.length?p.log.join('\n'):'No lines yet.';if(end)pre.scrollTop=pre.scrollHeight;}
if(online){var n=p.online||[];online.textContent=n.length?n.join(', '):'nobody';}
var mb=document.getElementById('map');if(mb){var m=p.map;mb.hidden=!m;if(m){var bar=document.getElementById('map-bar');bar.hidden=!m.drawing;bar.value=m.percent;
document.getElementById('map-text').textContent=m.drawing?'Drawing: '+m.percent.toFixed(1)+'%'+(m.remaining?', about '+m.remaining+' left':'')+'.':'Up to date: it redraws what changes a little after the world is saved.';
document.getElementById('map-detail').textContent=m.threads+' drawing thread'+(m.threads==1?'':'s')+(m.region?' · now on region '+m.region+', a 512-block square':'');}}}).catch(function(){});}
var sc=document.getElementById('sc-now');
function pollShowcase(){if(document.hidden||!sc)return;fetch('/admin/showcase.json',{headers:{Accept:'application/json'},credentials:'same-origin'}).then(function(r){return r.ok?r.json():null}).then(function(v){if(!v)return;var c=v.current;sc.hidden=!c;if(!c)return;
document.getElementById('sc-kind').textContent=c.kind=='publish'?'Publishing':'Building';document.getElementById('sc-step').textContent=c.state=='queued'?'waiting for the factory':(c.step||'starting');
document.getElementById('sc-detail').textContent=c.detail||'';document.getElementById('sc-bar').value=c.percent||0;}).catch(function(){});}
setInterval(function(){poll();pollShowcase();},5000);
var up=document.querySelector('form[data-parts]');
if(up&&window.fetch&&window.crypto&&crypto.getRandomValues)up.addEventListener('submit',function(e){
var file=up.querySelector('input[type=file]').files[0],b=up.querySelector('button');if(!file)return;
e.preventDefault();e.stopImmediatePropagation();
var id=Array.prototype.map.call(crypto.getRandomValues(new Uint8Array(16)),function(x){return('0'+x.toString(16)).slice(-2)}).join(''),size=32<<20,at=0;
function fail(why){b.disabled=false;b.textContent='Upload';alert('The upload stopped: '+why);}
function next(){if(at>=file.size)return fetch('/admin/upload/'+id+'/done',{method:'POST',credentials:'same-origin'}).then(function(r){
if(r.ok&&r.redirected){location.assign(r.url);return;}return r.text().then(function(t){document.open();document.write(t);document.close();});});
b.textContent='Uploading… '+Math.floor(100*at/file.size)+'%, keep this page open';
return fetch('/admin/upload/'+id+'?offset='+at,{method:'POST',body:file.slice(at,at+size),credentials:'same-origin',headers:{Accept:'application/json'}})
.then(function(r){return r.json().then(function(j){if(!r.ok)throw new Error(j.error||r.status);at=j.size;return next();});});}
b.disabled=true;next().catch(function(err){fail(err.message||err);});},true);
})();
</script>`

var adminPage = template.Must(template.New("admin").Funcs(adminFuncs).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<noscript><meta http-equiv="refresh" content="4;url=/admin"></noscript>{{end}}
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<header class="brand"><img src="/goat.svg" alt="Darkshift" width="30" height="31"><span>Control room · admin</span></header>
<h1>Minecraft server admin</h1>
<nav><a href="/">Control room</a><a href="#players">Players</a><a href="#guests">Guests</a><a href="#console">Console</a><a href="#backups">Backups</a><a href="#restore">How to restore</a><a href="#showcase">Showcase site</a></nav>
{{if .Said}}<p class="done" role="status">{{.Said}}</p>{{end}}
<div class="summary"><span><span class="phase {{.Phase}}">{{.Phase}}</span> {{.Detail}}</span>
<span>Online now: <b id="online">{{range $i, $n := .Online}}{{if $i}}, {{end}}{{$n}}{{else}}nobody{{end}}</b></span>
{{with .Backups.Snapshots}}<span>Newest snapshot: <time datetime="{{iso (index . 0).Time}}" data-ago>{{utc (index . 0).Time}}</time></span>{{end}}
<form method="post" action="/admin/logout" style="margin-left:auto"><button>Sign out</button></form></div>
{{if not .Running}}<p class="note">The server takes commands only while it is running. The lists below are what is on the volume.</p>{{end}}
<div id="map" class="cost"{{if not .Map}} hidden{{end}}><p><b>The map</b> · <a href="/map/">open it</a></p>
<p id="map-text">{{with .Map}}{{if .Drawing}}Drawing: {{printf "%.1f" .Percent}}%{{with .Remaining}}, about {{.}} left{{end}}.{{else}}Up to date: it redraws what changes a little after the world is saved.{{end}}{{end}}</p>
<progress id="map-bar" max="100" value="{{with .Map}}{{.Percent}}{{end}}"{{with .Map}}{{if not .Drawing}} hidden{{end}}{{end}}></progress>
<p><small id="map-detail">{{with .Map}}{{.Threads}} drawing thread{{if ne .Threads 1}}s{{end}}{{with .Region}} · now on region {{.}}, a 512-block square{{end}}{{end}}</small></p></div>

<h2 id="players">Allowed players</h2>
{{if .AllowEnv}}<p class="note">ALLOW_PLAYERS is set. The allow list is brought back to that setting on every start, so a change made here lasts only until then. To keep changes made here, remove ALLOW_PLAYERS.</p>{{end}}
{{if .AllowOff}}<p class="note">The allow list is off, so anyone with the address can join.</p>
<form class="row" method="post" action="/admin/allow-list"><input type="hidden" name="on" value="true"><button>Turn the allow list on</button></form>
{{else}}<p>The allow list is on: only the players below, and the operators, can join.</p>{{end}}
<table>{{range .Allowed}}<tr><td>{{.}}{{if eq (slice . 0 1) "."}}<span class="pill">Bedrock</span>{{end}}</td><td class="act"><form method="post" action="/admin/players/remove" onsubmit="return confirm('Take {{.}} off the allow list? They can no longer join.')"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/allow"><input type="text" name="name" maxlength="16" placeholder="{{if .Bedrock}}Minecraft name or Xbox gamertag{{else}}Minecraft name{{end}}" required aria-label="Player name">
{{if .Bedrock}}<select name="edition" aria-label="Edition"><option value="java">Java</option><option value="bedrock">Bedrock</option></select>{{end}}<button>Allow</button></form>
{{if .Bedrock}}<p><small>Bedrock players (phones, tablets, consoles, Windows) are allowed by their Xbox gamertag. Ask them to try joining once first: the server can only allow a gamertag it has seen. They show here with a dot before the name.</small></p>{{end}}
{{if not .AllowOff}}<form class="row" method="post" action="/admin/allow-list" onsubmit="return confirm('Let anyone with the address join?')"><input type="hidden" name="on" value="false"><button class="danger">Turn the allow list off</button></form>{{end}}

<h3>Welcome</h3>
<p><small>A big title, fireworks and a cheer in chat, the next time this player joins. Once.</small></p>
<table>{{range .Welcomes}}<tr><td>{{.Name}} · “{{.Message}}”{{if .Done.IsZero}}<span class="pill">waiting</span>{{else}} <small>shown <time datetime="{{iso .Done}}" data-ago>{{utc .Done}}</time></small>{{end}}</td><td class="act"><form method="post" action="/admin/welcome"><input type="hidden" name="name" value="{{.Name}}"><input type="hidden" name="drop" value="true"><button>Remove</button></form></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/welcome"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required aria-label="Player name"><input type="text" name="message" maxlength="60" placeholder="Welcome back" aria-label="Message"><button>Welcome them</button></form>

<h2 id="operators">Operators</h2>
<p><small>Operators can use every command in the game and are never put in a guest mode.</small></p>
<table>{{range .Operators}}<tr><td>{{.}}</td><td class="act"><form method="post" action="/admin/players/deop" onsubmit="return confirm('Take operator rights from {{.}}?')"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/op"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required aria-label="Player name"><button>Make operator</button></form>

<h2 id="guests">Guests</h2>
<p>A guest is anyone who is not an operator. {{if eq .GuestMode "adventure"}}Guests are in <b>adventure</b> mode: they walk around and use doors and buttons, and cannot break or place a block.{{else if eq .GuestMode "spectator"}}Guests are in <b>spectator</b> mode: they fly through the world and touch nothing.{{else}}Guest mode is <b>off</b>: a guest plays in the game's own mode, survival unless you changed it, and can break and place blocks.{{end}}</p>
<form class="row" method="post" action="/admin/guests">
<button name="mode" value="adventure"{{if eq .GuestMode "adventure"}} disabled{{end}}>Look, don't touch</button>
<button name="mode" value="spectator"{{if eq .GuestMode "spectator"}} disabled{{end}}>Watch only</button>
<button name="mode" value="off"{{if not .GuestMode}} disabled{{end}}>Off</button></form>
<small>It is set when a player joins, and now for everyone online. An operator is never changed.</small>
<h3>Builders</h3>
<p><small>Guests who may build while a guest mode is on: they are put in survival.</small></p>
<table>{{range .Builders}}<tr><td>{{.}}</td><td class="act"><form method="post" action="/admin/players/unbuilder"><input type="hidden" name="name" value="{{.}}"><button>Remove</button></form></td></tr>{{else}}<tr><td><small>Nobody yet.</small></td></tr>{{end}}</table>
<form class="row" method="post" action="/admin/players/builder"><input type="text" name="name" maxlength="16" placeholder="Minecraft name" required aria-label="Player name"><button>Let them build</button></form>

<h2 id="played">Who has played</h2>
<div class="scroll"><table><tr><th>Player</th><th class="hide">First seen</th><th>Last seen</th><th class="hide">Visits</th><th>Hours</th></tr>
{{range .Played}}<tr><td>{{.Name}}{{if .Online}}<span class="pill">online</span>{{end}}</td><td class="hide"><time datetime="{{iso .First}}" data-date>{{utc .First}}</time></td><td>{{if .Online}}now{{else}}<time datetime="{{iso .Last}}" data-ago>{{utc .Last}}</time>{{end}}</td><td class="hide">{{.Joins}}</td><td>{{printf "%.1f" .Hours}}</td></tr>
{{else}}<tr><td colspan="5"><small>Nobody yet. Counted from the first join after this page was added.</small></td></tr>{{end}}</table></div>

<h2 id="console">Console</h2>
<form class="row" method="post" action="/admin/command"><input type="text" name="command" maxlength="32500" placeholder="One command, such as: list" required aria-label="Command"><button>Send</button></form>
<small>The server's newest lines, updated every few seconds.</small>
<pre id="log" aria-live="polite">{{range .Log}}{{.}}
{{else}}No lines yet.{{end}}</pre>

<h2 id="backups">Backups</h2>
{{with .Backups}}
<p>{{if .Schedule}}A snapshot is taken every {{every .Every}} while the server runs, unless nobody has played since the last one.{{else}}No snapshots are taken on a schedule.{{end}} The newest {{.Keep}} are kept{{if .Pinned}}, and the {{.Pinned}} you pinned besides{{end}}. Pin a snapshot to keep it until you unpin it, and name it to find it again.</p>
<form class="row" method="post" action="/admin/backups/settings" data-busy="Saving…"><label>Take one <select name="every" aria-label="How often">
<option value="6h0m0s"{{if eq .Every "6h0m0s"}} selected{{end}}>every 6 hours</option><option value="12h0m0s"{{if eq .Every "12h0m0s"}} selected{{end}}>every 12 hours</option><option value="24h0m0s"{{if eq .Every "24h0m0s"}} selected{{end}}>once a day</option><option value="off"{{if not .Schedule}} selected{{end}}>never, only by hand</option></select></label>
<label>and keep <select name="keep" aria-label="How many to keep">{{range $n := seq 1 10}}<option{{if eq $n $.Backups.Keep}} selected{{end}}>{{$n}}</option>{{end}}</select></label><button>Save</button></form>
{{if not .Set}}<p><small>These come from BACKUP_EVERY and BACKUP_KEEP until you save here; after that this page decides.</small></p>{{end}}
<div class="cost"><p><b>What backups cost.</b> This server's disk holds {{gb .DiskUsed}}: the world and the snapshots below. Infrared also copies the whole disk every 6 hours and keeps 7 days of copies, {{.Copies.Count}} in all, so each snapshot here is stored again in every copy. At Infrared's proposed price of $0.10 a GB a month that is up to about <b>{{dollars .Copies.Dollars}} a month</b> ($5 at least; not charged yet).</p>
<p><small>Pinned snapshots stay until you unpin them, so each is in every one of Infrared's copies too. To keep it low: keep fewer snapshots here, delete uploads once they are covered, and keep your own copies off the server. Snapshots are skipped while nobody plays, so an idle world costs the least.</small></p></div>
{{if .Busy}}<p class="note">Now: {{.Busy}}.</p>{{end}}
{{if .Note}}<p class="note">{{.Note}}</p>{{end}}
{{if .Restore}}<p class="note">{{.Restore}}</p>{{end}}
<div class="scroll"><table><tr><th>Taken</th><th class="hide">Size</th><th></th></tr>
{{range $i, $s := .Snapshots}}<tr><td>{{with .Label}}<b>{{.}}</b> · {{end}}<time datetime="{{iso .Time}}" data-ago>{{utc .Time}}</time>{{if eq $i 0}}<span class="pill">newest</span>{{end}}{{if .Pinned}}<span class="pill">pinned</span>{{end}}<span class="sub">{{kind .Name}} · {{.Name}}</span>
<form class="row" method="post" action="/admin/backups/{{.Name}}/name"><input type="text" name="name" value="{{.Label}}" maxlength="60" placeholder="Give it a name" aria-label="Name for {{.Name}}"><button>{{if .Label}}Rename{{else}}Name{{end}}</button></form></td><td class="hide">{{size .Size}}</td><td class="act">
<a href="/admin/backups/{{.Name}}" download>Download</a>
{{if .Pinned}}<form method="post" action="/admin/backups/{{.Name}}/unpin"><button>Unpin</button></form>{{else}}<form method="post" action="/admin/backups/{{.Name}}/pin"><button>Pin</button></form>{{end}}
<form method="post" action="/admin/backups/{{.Name}}/restore" data-busy="Restoring…" onsubmit="return confirm('Put the world back to this snapshot?\n\nThe server stops, everyone playing is dropped, and it starts again in about a minute. The world as it is now is saved first, so this can be undone.')"><button>Restore</button></form>
{{if not .Pinned}}<form method="post" action="/admin/backups/{{.Name}}/delete" onsubmit="return confirm('Delete this snapshot for good?')"><button class="danger">Delete</button></form>{{end}}
</td></tr>{{else}}<tr><td><small>None yet.</small></td></tr>{{end}}</table></div>
<form class="row" method="post" action="/admin/backups/now" data-busy="Starting…"><input type="text" name="name" maxlength="60" placeholder="Name it (optional)" aria-label="Name for the new snapshot"><label><input type="checkbox" name="pin"> Pin it</label><button>Back up now</button></form>
{{with .Covered}}<p class="note">{{len .}} uploaded snapshot{{if gt (len .) 1}}s are{{else}} is{{end}} already in a newer snapshot: {{range $i, $s := .}}{{if $i}}, {{end}}{{$s.Name}} ({{size $s.Size}}){{end}}. You only need {{if gt (len .) 1}}them{{else}}it{{end}} to go back to the moment {{if gt (len .) 1}}they were{{else}}it was{{end}} restored.</p>
<form class="row" method="post" action="/admin/backups/tidy" data-busy="Deleting…" onsubmit="return confirm('Delete the uploads a newer snapshot already holds?')"><button class="danger">Delete covered uploads</button></form>{{end}}
<p><small><b>Keep your own copy.</b> Download the newest snapshot now and then and put it somewhere you trust, such as Google Drive or a USB drive. A copy you hold costs nothing here, and survives anything that happens to this server.</small></p>
<h3>Upload a snapshot</h3>
<form class="row" method="post" action="/admin/backups" enctype="multipart/form-data" data-parts data-busy="Uploading… keep this page open"><input type="file" name="snapshot" accept=".gz,.tgz,application/gzip" required aria-label="Snapshot file"><button>Upload</button></form>
<small>A <code>.tar.gz</code> of a server folder, up to 2 GiB. See <a href="#restore">How to restore</a>.</small>
{{end}}

<h2 id="restore">How to restore</h2>
<p>There are two kinds of copy of this world. Pick the newest one from before whatever went wrong.</p>
<h3>1. A snapshot on this page</h3>
<ol>
<li>Find the snapshot under <a href="#backups">Backups</a> by when it was taken. Times are in your own time zone.</li>
<li>Press <b>Restore</b> beside it. The server stops, which drops everyone playing.</li>
<li>The world as it is now is saved first, as a snapshot marked "Taken before a restore", so a restore can itself be undone the same way.</li>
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

<h2 id="showcase">Showcase site</h2>
<p>A website about this world to share with friends and keep for good, even once the server is gone: the map, every territory with its story and pictures, the whole flight through the world at any speed, and a highlight reel. The showcase factory builds it from the world, its map and the film of it.</p>
{{with .Showcase}}
<p id="sc-worker"><small>{{if .Connected}}The factory is connected: it picks up a job within a minute.{{else if .Worker.Seen.IsZero}}No factory has connected yet. A job waits here until one does.{{else}}The factory was last here <time datetime="{{iso .Worker.Seen}}" data-ago>{{utc .Worker.Seen}}</time>. A job waits here until it comes back.{{end}}</small></p>
{{if .Published}}<p>The site: <a id="sc-site" href="{{.Published}}">{{.Published}}</a></p>{{else if $.SiteSetup}}<p id="sc-setup">This world has no site of its own yet. <a href="{{$.SiteSetup}}">Give it one</a>: the stack hub makes the site's repository and its Product in your org, signed in as you. Then press Build the site.</p>{{end}}
<div id="sc-now" class="cost"{{if not .Current}} hidden{{end}}><p><b id="sc-kind">{{with .Current}}{{if eq .Kind "publish"}}Publishing{{else}}Building{{end}}{{end}}</b> · <span id="sc-step">{{with .Current}}{{if eq .State "queued"}}waiting for the factory{{else}}{{.Step}}{{end}}{{end}}</span></p>
<p><small id="sc-detail">{{with .Current}}{{.Detail}}{{end}}</small></p>
<progress id="sc-bar" max="100" value="{{with .Current}}{{.Percent}}{{end}}"></progress></div>
<form class="row" method="post" action="/admin/showcase/build" data-busy="Asking…"><button{{if .Current}} disabled{{end}}>Build the site</button></form>
<form class="row" method="post" action="/admin/showcase/publish" data-busy="Asking…" onsubmit="return confirm('Publish the newest build? Everyone with the address sees it.')"><button>Publish</button></form>
<p><small>Build makes the site from the world as it is now, with any new film. Publish puts the newest build live.</small></p>
<div class="scroll"><table><tr><th>Asked</th><th>Job</th><th>State</th><th></th></tr>
{{range .Jobs}}<tr><td><time datetime="{{iso .Asked}}" data-ago>{{utc .Asked}}</time></td><td>{{if eq .Kind "publish"}}Publish{{else}}Build{{end}}<span class="sub">{{.ID}}</span></td><td>{{.State}}{{if and (eq .State "running") .Step}} · {{.Step}}{{end}}{{if eq .State "failed"}}<span class="sub">{{.Detail}}</span>{{end}}</td><td class="act">{{with .Result}}{{with .URL}}<a href="{{.}}">Site</a>{{end}}{{with .PR}}<a href="{{.}}">Change</a>{{end}}{{end}}</td></tr>
{{else}}<tr><td colspan="4"><small>Nothing yet.</small></td></tr>{{end}}</table></div>
{{end}}
</main>` + adminScript + `</body></html>
`))

var signInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<header class="brand"><img src="/goat.svg" alt="Darkshift" width="30" height="31"><span>Control room · admin</span></header>
<h1>Minecraft server admin</h1>
{{if .}}<p class="note" role="alert">{{.}}</p>{{end}}
<form class="row" method="post" action="/admin/login"><input type="password" name="token" placeholder="Admin password" aria-label="Admin password" autocomplete="current-password" required autofocus><button>Sign in</button></form>
<small>The password set as this server's ADMIN_TOKEN in Infrared. <a href="/">Back to the control room</a></small>
</main></body></html>
`))

var sorryPage = template.Must(template.New("sorry").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Minecraft server admin</title>` + adminStyle + `</head><body><main>
<header class="brand"><img src="/goat.svg" alt="Darkshift" width="30" height="31"><span>Control room · admin</span></header>
<h1>Minecraft server admin</h1>
<p class="note" role="alert">{{.}}</p>
<p><a href="/admin" onclick="if(history.length>1){history.back();return false}">Back to the admin page</a></p>
</main></body></html>
`))
