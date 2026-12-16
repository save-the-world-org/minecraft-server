package main

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// The game modes a guest can be held in. A guest is anyone who is not an
// operator and not a builder.
var guestModes = []string{"adventure", "spectator"}

// guests is what a person who is not an operator may do in the world, kept
// in a file on the volume so it outlives a restart: the mode every guest is
// put in when they join ("" leaves the game's own mode alone), and the
// builders, who are put in survival instead. It also knows who is online,
// from Paper's log, so a change reaches the people already playing.
type guests struct {
	mu       sync.Mutex
	path     string
	Mode     string            `json:"mode"`
	Builders []string          `json:"builders"`
	online   map[string]string // lower case name to the name as Paper spells it
}

func newGuests(path string) *guests {
	g := &guests{path: path, online: map[string]string{}}
	if raw, err := os.ReadFile(path); err == nil {
		var kept guests
		if json.Unmarshal(raw, &kept) == nil {
			if slices.Contains(guestModes, kept.Mode) {
				g.Mode = kept.Mode
			}
			for _, n := range kept.Builders {
				if playerName.MatchString(n) {
					g.Builders = append(g.Builders, n)
				}
			}
		}
	}
	return g
}

func (g *guests) save() error {
	raw, err := json.Marshal(struct {
		Mode     string   `json:"mode"`
		Builders []string `json:"builders"`
	}{g.Mode, g.Builders})
	if err != nil {
		return err
	}
	return os.WriteFile(g.path, append(raw, '\n'), 0o644)
}

// What Paper 26.3 prints when a player comes and goes:
//
//	[09:36:50 INFO]: Ada joined the game
//	[09:40:02 INFO]: Ada left the game
//
// A chat line starts with the speaker in angle brackets, so nobody can type
// one of these.
var cameOrWent = regexp.MustCompile(`^\[[0-9:]+ INFO\]: (\.?[A-Za-z0-9_]{1,16}) (joined|left) the game$`)

func has(list []string, name string) bool {
	return slices.ContainsFunc(list, func(n string) bool { return strings.EqualFold(n, name) })
}

// modeFor is the console command that puts one player in the mode the
// setting gives them, or "" when they are left alone: an operator always,
// and everyone while no mode is set.
func (g *guests) modeFor(name string, ops []string) string {
	switch {
	case g.Mode == "" || has(ops, name):
		return ""
	case has(g.Builders, name):
		return "gamemode survival " + name
	default:
		return "gamemode " + g.Mode + " " + name
	}
}

// saw reads one line of Paper's log and returns the console commands it
// calls for: the mode of a player who just joined.
func (g *guests) saw(line string, ops []string) []string {
	m := cameOrWent.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if m[2] == "left" {
		delete(g.online, strings.ToLower(m[1]))
		return nil
	}
	g.online[strings.ToLower(m[1])] = m[1]
	if c := g.modeFor(m[1], ops); c != "" {
		return []string{c}
	}
	return nil
}

// nobody forgets who was online: Paper has stopped.
func (g *guests) nobody() {
	g.mu.Lock()
	g.online = map[string]string{}
	g.mu.Unlock()
}

func (g *guests) names() []string {
	var out []string
	for _, n := range g.online {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// view is the setting and who is online, for the page.
func (g *guests) view() (mode string, builders, online []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.Mode, append([]string{}, g.Builders...), append([]string{}, g.names()...)
}

var errGuestMode = errors.New("a guest mode is adventure, spectator or off")

// setMode keeps the mode and returns the commands that bring the players
// online to it. Turning it off puts the guests online back in survival; a
// player who joins later keeps the mode they last had.
func (g *guests) setMode(mode string, ops []string) ([]string, error) {
	if mode == "off" {
		mode = ""
	}
	if mode != "" && !slices.Contains(guestModes, mode) {
		return nil, errGuestMode
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Mode = mode
	if err := g.save(); err != nil {
		return nil, err
	}
	var out []string
	for _, n := range g.names() {
		switch c := g.modeFor(n, ops); {
		case c != "":
			out = append(out, c)
		case mode == "" && !has(ops, n):
			out = append(out, "gamemode survival "+n)
		}
	}
	return out, nil
}

// setBuilder adds a name to the builders or takes it off, and returns the
// command that changes that player's mode now, when they are online.
func (g *guests) setBuilder(name string, on bool, ops []string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Builders = slices.DeleteFunc(g.Builders, func(n string) bool { return strings.EqualFold(n, name) })
	if on {
		g.Builders = append(g.Builders, name)
	}
	if err := g.save(); err != nil {
		return nil, err
	}
	if spelled, here := g.online[strings.ToLower(name)]; here {
		if c := g.modeFor(spelled, ops); c != "" {
			return []string{c}, nil
		}
	}
	return nil, nil
}
