package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What BlueMap 5.31 prints for the command bluemap, a header line and then
// lines of its own with no time before them (the bullet may come out as ?):
//
//	[20:54:23 INFO]: BlueMap Status >
//	 • 3 render-threads are running
//
//	 • map world is currently being updated
//	 • progress: 36.883%
//	 • remaining time: 4 hours
//	 • updating region (8, 0)
//
// Paper's own lines can come between them, and the status has no last line:
// it is whole a few seconds after its header.
var (
	mapHeader    = regexp.MustCompile(`^\[[0-9:]+ INFO\]: BlueMap Status >\s*$`)
	mapThreads   = regexp.MustCompile(`([0-9]+) render-threads? (?:are|is) running`)
	mapPercent   = regexp.MustCompile(`progress: ([0-9.]+)%`)
	mapRemaining = regexp.MustCompile(`remaining time: (.+?)\s*$`)
	mapRegion    = regexp.MustCompile(`updating region \((-?[0-9]+), (-?[0-9]+)\)`)
)

// mapProgress is how far BlueMap is with drawing the map, from the answers to
// the command bluemap, which the server asks every 30 seconds while the map is
// on and the game runs.
type mapProgress struct {
	mu      sync.Mutex
	now     func() time.Time
	asked   time.Time // when this process last asked
	reading bool      // the lines of a status are coming
	started time.Time // when its header came
	cur     mapView   // the status being read
	last    mapView   // the last whole status
}

// mapView is the map's drawing, for the admin page and /admin/players.json.
type mapView struct {
	Threads   int       `json:"threads"`             // render threads running
	Drawing   bool      `json:"drawing"`             // a part of the map is being drawn now
	Percent   float64   `json:"percent"`             // of what is being drawn now
	Remaining string    `json:"remaining,omitempty"` // BlueMap's own estimate, such as "3 hours"
	Region    string    `json:"region,omitempty"`    // the region being drawn: 512 by 512 blocks
	RegionX   int       `json:"regionX"`
	RegionZ   int       `json:"regionZ"`
	At        time.Time `json:"at"`
}

// mapStatusTakes is how long after its header a status is taken as whole.
const mapStatusTakes = 3 * time.Second

func newMapProgress() *mapProgress { return &mapProgress{now: time.Now} }

// ask notes that this process is about to ask, so that the answer stays out
// of the admin page's console.
func (m *mapProgress) ask() {
	m.mu.Lock()
	m.asked = m.now()
	m.mu.Unlock()
}

// read takes one line of Paper's log. It returns true for a line of a status
// this process asked for; a person who types bluemap still sees the answer.
func (m *mapProgress) read(line string) (quiet bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ours := m.now().Sub(m.asked) < askedQuietFor
	if m.reading && m.now().Sub(m.started) > mapStatusTakes {
		m.finish()
	}
	if mapHeader.MatchString(line) {
		if m.reading {
			m.finish()
		}
		m.reading, m.cur, m.started = true, mapView{}, m.now()
		return ours
	}
	if !m.reading {
		return false
	}
	// Paper's own lines, such as the answer to tps asked at the same moment,
	// come between BlueMap's: they are not part of the status, nor its end.
	if strings.HasPrefix(line, "[") || strings.HasPrefix(line, ">") {
		return false
	}
	if strings.TrimSpace(line) == "" {
		return ours
	}
	if r := mapThreads.FindStringSubmatch(line); r != nil {
		m.cur.Threads, _ = strconv.Atoi(r[1])
	}
	if strings.Contains(line, "currently being updated") {
		m.cur.Drawing = true
	}
	if r := mapPercent.FindStringSubmatch(line); r != nil {
		m.cur.Percent, _ = strconv.ParseFloat(r[1], 64)
	}
	if r := mapRemaining.FindStringSubmatch(line); r != nil {
		m.cur.Remaining = r[1]
	}
	if r := mapRegion.FindStringSubmatch(line); r != nil {
		m.cur.RegionX, _ = strconv.Atoi(r[1])
		m.cur.RegionZ, _ = strconv.Atoi(r[2])
		m.cur.Region = r[1] + ", " + r[2]
	}
	return ours
}

func (m *mapProgress) finish() {
	m.reading = false
	m.cur.At = m.now()
	m.last = m.cur
}

// view is the last status, when it is recent; nil when there is none.
func (m *mapProgress) view() *mapView {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reading && m.now().Sub(m.started) > mapStatusTakes {
		m.finish()
	}
	if m.last.At.IsZero() || m.now().Sub(m.last.At) > 3*time.Minute {
		return nil
	}
	v := m.last
	return &v
}

// gone is told that Paper has stopped.
func (m *mapProgress) gone() {
	m.mu.Lock()
	m.reading, m.last = false, mapView{}
	m.mu.Unlock()
}

// forgetMap deletes what BlueMap has drawn, after a restore put another world
// in place: BlueMap redraws a region only when the world's file is newer than
// its drawing, and a restored world's files keep the times they were packed
// with, so the old world's drawing would stay where the new world is older.
// Its settings, in plugins/BlueMap, and the client file it downloaded stay.
func forgetMap(serverDir string) error {
	return os.RemoveAll(filepath.Join(serverDir, "bluemap", "web", "maps"))
}
