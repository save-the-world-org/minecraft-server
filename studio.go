package main

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The studio is the admin's place for things made from the world: today the
// showcase site, a website to share and keep, with the map, every territory
// and its story, the full flight through the world and a highlight reel.
//
// A person asks for a job here; a worker does it and says how far it is. The
// worker is the showcase factory (save-the-world-org/world-showcase), which
// runs where the world's footage and ffmpeg are, not in this process: the game
// comes first on this server's one CPU, and the film is recorded elsewhere.
// It claims a job with POST /admin/showcase/next, reports with POST
// /admin/showcase/status, and reads the world's map and pins from
// /admin/showcase/map.tar and /admin/showcase/pins.json.
//
// A studio is one queue of jobs of a few kinds, kept in a JSON file on the
// volume. Another section of the studio (scenarios in the world, say) is a
// second studio with kinds of its own.
type studio struct {
	mu    sync.Mutex
	path  string
	now   func() time.Time
	kinds []string

	Jobs   []*studioJob `json:"jobs"` // newest first
	Worker studioWorker `json:"worker"`
}

type studioWorker struct {
	Seen time.Time `json:"seen,omitzero"`
}

type studioJob struct {
	ID      string        `json:"id"`
	Kind    string        `json:"kind"`
	Asked   time.Time     `json:"asked"`
	State   string        `json:"state"` // queued, running, done or failed
	Step    string        `json:"step,omitempty"`
	Detail  string        `json:"detail,omitempty"`
	Percent float64       `json:"percent"`
	Steps   []studioStep  `json:"steps,omitempty"`
	Started time.Time     `json:"started,omitzero"`
	Updated time.Time     `json:"updated,omitzero"`
	Result  *studioResult `json:"result,omitempty"`
}

type studioStep struct {
	Step string `json:"step"`
	At   string `json:"at"`
}

type studioResult struct {
	URL string `json:"url,omitempty"`
	PR  string `json:"pr,omitempty"`
}

const (
	studioKeep   = 20               // jobs kept
	studioSilent = 2 * time.Hour    // a running job with no word for this long has failed
	workerRecent = 10 * time.Minute // a worker seen within this is "connected"
	maxStatus    = 64 << 10         // the largest status a worker may send
)

func newStudio(path string, kinds ...string) *studio {
	s := &studio{path: path, now: time.Now, kinds: kinds}
	if raw, err := os.ReadFile(path); err == nil {
		var kept studio
		if json.Unmarshal(raw, &kept) == nil {
			for _, j := range kept.Jobs {
				if j != nil && s.knows(j.Kind) {
					s.Jobs = append(s.Jobs, j)
				}
			}
			s.Worker = kept.Worker
		}
	}
	return s
}

func (s *studio) knows(kind string) bool {
	for _, k := range s.kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// save writes the queue beside the server's other state, atomically. The
// caller holds mu.
func (s *studio) save() {
	raw, err := json.Marshal(s)
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, append(raw, '\n'), 0o644) == nil {
		os.Rename(tmp, s.path)
	}
}

func newJobID(now time.Time) string {
	b := make([]byte, 4)
	rand.Read(b)
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// expire fails a running job the worker has gone quiet on. The caller holds mu.
func (s *studio) expire() bool {
	changed := false
	for _, j := range s.Jobs {
		last := j.Updated
		if last.IsZero() {
			last = j.Started
		}
		if j.State == "running" && s.now().Sub(last) > studioSilent {
			j.State, j.Detail, j.Updated = "failed", "the worker stopped answering", s.now()
			changed = true
		}
	}
	return changed
}

func (s *studio) add(j *studioJob) {
	s.Jobs = append([]*studioJob{j}, s.Jobs...)
	if len(s.Jobs) > studioKeep {
		s.Jobs = s.Jobs[:studioKeep]
	}
}

// ask queues a job of kind. It refuses while one of that kind is waiting or
// running, and a publish before any build has finished.
func (s *studio) ask(kind string) (*studioJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.knows(kind) {
		return nil, fmt.Errorf("there is no job called %s", kind)
	}
	s.expire()
	built := false
	for _, j := range s.Jobs {
		if j.Kind == kind && (j.State == "queued" || j.State == "running") {
			return nil, fmt.Errorf("a %s is already %s", kind, j.State)
		}
		if j.Kind == "build" && j.State == "done" {
			built = true
		}
	}
	if kind == "publish" && !built {
		return nil, fmt.Errorf("build the site first: there is nothing to publish yet")
	}
	j := &studioJob{ID: newJobID(s.now()), Kind: kind, Asked: s.now().UTC(), State: "queued"}
	s.add(j)
	s.save()
	return j, nil
}

// next gives the worker the oldest queued job, marked running, or nil.
func (s *studio) next() *studioJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	s.Worker.Seen = s.now().UTC()
	defer s.save()
	for i := len(s.Jobs) - 1; i >= 0; i-- {
		if j := s.Jobs[i]; j.State == "queued" {
			j.State, j.Started, j.Updated = "running", s.now().UTC(), s.now().UTC()
			c := *j
			return &c
		}
	}
	return nil
}

// workerStatus is what the worker reports.
type workerStatus struct {
	Job     string        `json:"job"`
	State   string        `json:"state"`
	Step    string        `json:"step"`
	Detail  string        `json:"detail"`
	Percent float64       `json:"percent"`
	Steps   []studioStep  `json:"steps"`
	Result  *studioResult `json:"result"`
}

func (w *workerStatus) check() error {
	switch w.State {
	case "running", "done", "failed":
	default:
		return fmt.Errorf("state must be running, done or failed")
	}
	if len(w.Job) > 64 || len(w.Step) > 64 || len(w.Detail) > 400 || len(w.Steps) > 50 {
		return fmt.Errorf("the status is too long")
	}
	for _, st := range w.Steps {
		if len(st.Step) > 64 || len(st.At) > 32 {
			return fmt.Errorf("a step is too long")
		}
	}
	if w.Percent < 0 || w.Percent > 100 {
		return fmt.Errorf("percent must be from 0 to 100")
	}
	if r := w.Result; r != nil {
		for _, u := range []string{r.URL, r.PR} {
			if len(u) > 300 || (u != "" && !strings.HasPrefix(u, "https://")) {
				return fmt.Errorf("a result link must be an https address")
			}
		}
	}
	return nil
}

// report takes the worker's status for its job. A status for no job it knows
// is a build run by hand, and is recorded as one.
func (s *studio) report(w workerStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Worker.Seen = s.now().UTC()
	var j *studioJob
	for _, x := range s.Jobs {
		if w.Job != "" && x.ID == w.Job {
			j = x
		}
	}
	if j == nil {
		id := w.Job
		if id == "" {
			id = newJobID(s.now())
		}
		j = &studioJob{ID: id, Kind: "build", Asked: s.now().UTC(), Started: s.now().UTC()}
		s.add(j)
	}
	j.State, j.Step, j.Detail, j.Percent, j.Steps, j.Updated = w.State, w.Step, w.Detail, w.Percent, w.Steps, s.now().UTC()
	if w.Result != nil {
		j.Result = w.Result
	}
	s.save()
}

type studioView struct {
	Jobs   []studioJob  `json:"jobs"`
	Worker studioWorker `json:"worker"`
	// For the page: the job in hand, the newest site, whether a worker is near.
	Current   *studioJob `json:"current,omitempty"`
	Published string     `json:"published,omitempty"`
	Connected bool       `json:"connected"`
}

func (s *studio) view() studioView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expire() {
		s.save()
	}
	v := studioView{Jobs: []studioJob{}, Worker: s.Worker,
		Connected: !s.Worker.Seen.IsZero() && s.now().Sub(s.Worker.Seen) < workerRecent}
	for _, j := range s.Jobs {
		c := *j
		v.Jobs = append(v.Jobs, c)
		if v.Current == nil && (j.State == "queued" || j.State == "running") {
			cc := c
			v.Current = &cc
		}
		if v.Published == "" && j.State == "done" && j.Result != nil && j.Result.URL != "" {
			v.Published = j.Result.URL
		}
	}
	return v
}

// The admin's routes for the showcase.

func (a *admin) showcaseJSON(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, a.s.showcase.view())
}

func (a *admin) showcaseAsk(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		j, err := a.s.showcase.ask(kind)
		if err != nil {
			a.answer(w, r, http.StatusConflict, sentence(err.Error()))
			return
		}
		what := "A build of the showcase site is"
		if kind == "publish" {
			what = "Publishing the showcase site is"
		}
		a.answer(w, r, http.StatusOK, what+" waiting for the factory to pick it up.", j.ID)
	}
}

func (a *admin) showcaseNext(w http.ResponseWriter, r *http.Request) {
	j := a.s.showcase.next()
	if j == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, j)
}

func (a *admin) showcaseStatus(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxStatus)
	var st workerStatus
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&st); err != nil {
		a.answer(w, r, http.StatusBadRequest, "The status could not be read: "+err.Error())
		return
	}
	if err := st.check(); err != nil {
		a.answer(w, r, http.StatusBadRequest, sentence(err.Error()))
		return
	}
	a.s.showcase.report(st)
	a.answer(w, r, http.StatusOK, "Noted.")
}

// showcaseMap streams BlueMap's rendered web map as a tar, its entries under
// web/, without holding it in memory: the factory keeps it as the site's
// static 3D map, which stays when this server is gone.
func (a *admin) showcaseMap(w http.ResponseWriter, r *http.Request) {
	root := filepath.Join(a.s.serverDir, "bluemap", "web")
	if !a.s.webMap.on {
		a.answer(w, r, http.StatusNotFound, "The map is off: set WEB_MAP=true to draw one.")
		return
	}
	if _, err := os.Stat(filepath.Join(root, "maps")); err != nil {
		a.answer(w, r, http.StatusNotFound, "The map has not been drawn yet.")
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", `attachment; filename="map.tar"`)
	tw := tar.NewWriter(w)
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || r.Context().Err() != nil {
			return r.Context().Err()
		}
		rel, _ := filepath.Rel(root, p)
		name := "web"
		if rel != "." {
			name = "web/" + filepath.ToSlash(rel)
		}
		info, err := d.Info()
		if err != nil {
			return nil // drawn over while we walked: skip it
		}
		switch {
		case d.IsDir():
			return tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: info.ModTime()})
		case info.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return nil
			}
			defer f.Close()
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
				return err
			}
			// A file BlueMap rewrites while it is read is cut or padded to the
			// size the header promised, so the tar stays whole.
			n, err := io.Copy(tw, io.LimitReader(f, info.Size()))
			if err != nil {
				return err
			}
			if n < info.Size() {
				_, err = io.CopyN(tw, zeros{}, info.Size()-n)
				return err
			}
		}
		return nil
	})
	tw.Close()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (a *admin) showcasePins(w http.ResponseWriter, r *http.Request) {
	raw, err := os.ReadFile(filepath.Join(a.s.serverDir, filepath.FromSlash(pinsFile)))
	if err != nil {
		a.answer(w, r, http.StatusNotFound, "The map has no pins yet.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}
