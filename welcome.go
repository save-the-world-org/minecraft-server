package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// welcomes are greetings the admin page sets up for a player's next join: a
// title across their screen, fireworks around them, a sound and a line in
// everyone's chat, once. They are kept in welcome.json on the volume.
type welcomes struct {
	mu      sync.Mutex
	path    string
	Waiting map[string]*welcome `json:"waiting"` // by lower case name
}

type welcome struct {
	Name    string    `json:"name"`
	Message string    `json:"message"`
	Done    time.Time `json:"done,omitzero"` // when it was shown; zero while it waits
}

const defaultWelcome = "Welcome back"

func newWelcomes(path string) *welcomes {
	w := &welcomes{path: path, Waiting: map[string]*welcome{}}
	if raw, err := os.ReadFile(path); err == nil {
		var kept welcomes
		if json.Unmarshal(raw, &kept) == nil {
			for k, v := range kept.Waiting {
				if v != nil && playerName.MatchString(v.Name) {
					w.Waiting[k] = v
				}
			}
		}
	}
	return w
}

func (w *welcomes) save() {
	raw, err := json.Marshal(w)
	if err == nil {
		tmp := w.path + ".tmp"
		if os.WriteFile(tmp, append(raw, '\n'), 0o644) == nil {
			os.Rename(tmp, w.path)
		}
	}
}

// set waits to welcome name with message on their next join.
func (w *welcomes) set(name, message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.Waiting[strings.ToLower(name)] = &welcome{Name: name, Message: message}
	w.save()
}

// drop forgets a welcome, shown or not.
func (w *welcomes) drop(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.Waiting, strings.ToLower(name))
	w.save()
}

// saw takes a line of Paper's log and returns the welcome for a player who
// has just joined and has one waiting, marking it shown.
func (w *welcomes) saw(line string, now time.Time) *welcome {
	m := cameOrWent.FindStringSubmatch(line)
	if m == nil || m[2] != "joined" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	v := w.Waiting[strings.ToLower(m[1])]
	if v == nil || !v.Done.IsZero() {
		return nil
	}
	v.Done = now.UTC()
	w.save()
	shown := *v
	shown.Name = m[1]
	return &shown
}

func (w *welcomes) list() []welcome {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []welcome
	for _, v := range w.Waiting {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// commands are the console lines that show a welcome, in Java 26.3's syntax.
func (v welcome) commands() []string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	p := v.Name
	firework := func(dx, dz int, colors string) string {
		return fmt.Sprintf(`execute at %s run summon minecraft:firework_rocket ~%d ~1 ~%d {LifeTime:%d,FireworksItem:{id:"minecraft:firework_rocket",count:1,components:{"minecraft:fireworks":{flight_duration:1,explosions:[{shape:"large_ball",colors:[I;%s],has_trail:true,has_twinkle:true}]}}}}`,
			p, dx, dz, 25+abs(dx+dz)*3, colors)
	}
	return []string{
		fmt.Sprintf("title %s times 10 100 30", p),
		fmt.Sprintf(`title %s subtitle {"text":%s,"color":"aqua"}`, p, q(p)),
		fmt.Sprintf(`title %s title {"text":%s,"color":"gold","bold":true}`, p, q(v.Message)),
		fmt.Sprintf("execute at %s run playsound minecraft:ui.toast.challenge_complete master %s", p, p),
		firework(3, 0, "16766720,16711680"),
		firework(-3, 0, "65535,16777215"),
		firework(0, 3, "3407616,16766720"),
		firework(0, -3, "16711935,65535"),
		fmt.Sprintf(`tellraw @a {"text":%s,"color":"gold"}`, q(v.Message+", "+p+"!")),
	}
}

// show sends a welcome's commands once the player is in the world: Paper
// prints the join a moment before the player can see a title.
func (s *server) show(v *welcome) {
	time.Sleep(s.welcomeWait)
	for _, c := range v.commands() {
		s.console.sendQuiet(c)
	}
}

// welcomeAt sets up or drops a welcome: name, message, and drop=true.
func (a *admin) welcomeAt(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	name := strings.TrimSpace(r.PostFormValue("name"))
	if !playerName.MatchString(name) {
		a.answer(w, r, http.StatusBadRequest, "That is not a Minecraft name: 1 to 16 letters, digits and underscores.")
		return
	}
	if r.PostFormValue("drop") == "true" {
		a.s.welcomes.drop(name)
		a.answer(w, r, http.StatusOK, "No welcome for "+name+".")
		return
	}
	message := strings.TrimSpace(oneLine(r.PostFormValue("message")))
	if message == "" {
		message = defaultWelcome
	}
	if len(message) > 60 {
		a.answer(w, r, http.StatusBadRequest, "A welcome fits on a screen: 60 characters at most.")
		return
	}
	a.s.welcomes.set(name, message)
	a.answer(w, r, http.StatusOK, fmt.Sprintf("%s gets %q, fireworks and all, the next time they join.", name, message))
}
