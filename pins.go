package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Pins are points of interest on the web map, in sets a viewer can turn on
// and off: the signs found in a world, the places its players built. They are
// kept in plugins/BlueMap/minecraft-server-pins.json, so a snapshot carries
// them with the world they belong to, and written into BlueMap's map file as
// its marker-sets on every start.
const pinsFile = "plugins/BlueMap/minecraft-server-pins.json"

type pinSet struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Hidden bool   `json:"hidden,omitempty"` // off until a viewer turns it on
	Far    int    `json:"far,omitempty"`    // seen from up to this many blocks away; 0 for BlueMap's own
	Pins   []pin  `json:"pins"`
}

type pin struct {
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"` // plain text; a new line starts a line
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Z      int    `json:"z"`
}

const (
	maxPinSets = 10
	maxPins    = 5000
	maxPinText = 2000
)

var pinSetID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

var errPins = errors.New("pins are sets of up to 5000 in all, each set with an id of lower case letters, digits and dashes and a label, each pin with a label and x, y, z")

// readPins checks pins sent to the admin API.
func readPins(raw []byte) ([]pinSet, error) {
	var sets []pinSet
	if err := json.Unmarshal(raw, &sets); err != nil {
		return nil, fmt.Errorf("%w: %v", errPins, err)
	}
	if len(sets) > maxPinSets {
		return nil, errPins
	}
	n, seen := 0, map[string]bool{}
	for _, s := range sets {
		if !pinSetID.MatchString(s.ID) || seen[s.ID] || strings.TrimSpace(s.Label) == "" || len(s.Label) > 100 {
			return nil, errPins
		}
		seen[s.ID] = true
		for _, p := range s.Pins {
			if strings.TrimSpace(p.Label) == "" || len(p.Label)+len(p.Detail) > maxPinText ||
				max(abs(p.X), abs(p.Z)) > 30_000_000 || p.Y < -2048 || p.Y > 2048 {
				return nil, errPins
			}
		}
		n += len(s.Pins)
	}
	if n > maxPins {
		return nil, errPins
	}
	return sets, nil
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// loadPins reads the server's pins; none when there is no file.
func loadPins(serverDir string) []pinSet {
	raw, err := os.ReadFile(filepath.Join(serverDir, filepath.FromSlash(pinsFile)))
	if err != nil {
		return nil
	}
	sets, _ := readPins(raw)
	return sets
}

func savePins(serverDir string, sets []pinSet) error {
	path := filepath.Join(serverDir, filepath.FromSlash(pinsFile))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(sets, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// markerSets is the pins as BlueMap 5.31's marker-sets setting, in HOCON:
// every string is a JSON string, which HOCON reads as written, and a pin's
// detail, which BlueMap shows as HTML, is escaped.
func markerSets(sets []pinSet) []string {
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	lines := []string{"marker-sets: {"}
	for i, s := range sets {
		lines = append(lines, fmt.Sprintf("  %s: {", q(s.ID)),
			"    label: "+q(s.Label),
			"    toggleable: true",
			fmt.Sprintf("    default-hidden: %t", s.Hidden),
			fmt.Sprintf("    sorting: %d", i),
			"    markers: {")
		for j, p := range s.Pins {
			lines = append(lines, fmt.Sprintf("      %s: {", q(fmt.Sprintf("%s-%d", s.ID, j))),
				`        type: "poi"`,
				fmt.Sprintf("        position: { x: %d.5, y: %d, z: %d.5 }", p.X, p.Y, p.Z),
				"        label: "+q(p.Label))
			detail := "<b>" + html.EscapeString(p.Label) + "</b>"
			if p.Detail != "" {
				detail += "<br>" + strings.ReplaceAll(html.EscapeString(p.Detail), "\n", "<br>")
			}
			lines = append(lines, "        detail: "+q(detail))
			if s.Far > 0 {
				lines = append(lines, fmt.Sprintf("        max-distance: %d", s.Far))
			}
			lines = append(lines, "      }")
		}
		lines = append(lines, "    }", "  }")
	}
	return append(lines, "}")
}

// pinsAt reads the pins sent: a JSON list of sets, replacing those there.
// They are written to BlueMap's map file now and show once BlueMap reads it
// again: on the next start, or the console command bluemap reload light.
func (a *admin) pinsAt(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		a.answer(w, r, http.StatusBadRequest, "The pins could not be read: "+err.Error())
		return
	}
	sets, err := readPins(raw)
	if err != nil {
		a.answer(w, r, http.StatusBadRequest, sentence(err.Error()))
		return
	}
	if err := savePins(a.s.serverDir, sets); err != nil {
		a.problem(w, r, err)
		return
	}
	if a.s.webMap.on {
		if err := a.s.webMap.writeSettings(a.s.serverDir); err != nil {
			a.problem(w, r, err)
			return
		}
	}
	n := 0
	for _, s := range sets {
		n += len(s.Pins)
	}
	a.answer(w, r, http.StatusOK, fmt.Sprintf("Saved %d pins in %d sets. They show on the map after the next start, or now with the console command: bluemap reload light", n, len(sets)))
}
