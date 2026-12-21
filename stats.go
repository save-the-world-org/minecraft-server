package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// stats is what the control room shows beyond the phase: how the game is
// keeping up, what the container uses, how big the world is, how long the
// server has been up and who has played. The uptime and the players are kept
// on the volume, in stats.json, so they outlive a restart; the rest is read
// again.
type stats struct {
	mu   sync.Mutex
	path string
	now  func() time.Time

	// Kept on the volume.
	First   time.Time                `json:"first"`   // the first minute the game was seen running
	Hours   map[string]int           `json:"hours"`   // "2006-01-02T15" UTC: minutes the game was running
	Players map[string]*playerRecord `json:"players"` // by lower case name
	Peak    int                      `json:"peak"`    // the most players online at once
	PeakAt  time.Time                `json:"peakAt"`

	// Read while the process runs.
	online    map[string]time.Time // lower case name: when they joined
	tps       [3]float64           // 1, 5 and 15 minutes
	mspt      [2]float64           // the average and the most over the last minute
	measured  time.Time            // when tps and mspt were read
	asked     time.Time            // when this process last asked Paper for them
	wantMSPT  bool                 // the next line Paper prints is the tick times
	cpu       float64              // the container's CPU use, in cores
	memory    int64                // the container's memory in use, in bytes
	memoryMax int64
	cpuMax    float64
	lastCPU   int64 // cpu.stat usage_usec at lastAt
	lastAt    time.Time
	world     int64 // the bytes of the world's folders
	diskUsed  int64
	diskTotal int64
}

type playerRecord struct {
	Name    string    `json:"name"`
	First   time.Time `json:"first"`
	Last    time.Time `json:"last"`
	Joins   int       `json:"joins"`
	Seconds int64     `json:"seconds"`
}

func newStats(path string) *stats {
	s := &stats{path: path, now: time.Now, Hours: map[string]int{}, Players: map[string]*playerRecord{}, online: map[string]time.Time{}}
	if raw, err := os.ReadFile(path); err == nil {
		var kept stats
		if json.Unmarshal(raw, &kept) == nil {
			s.First, s.Peak, s.PeakAt = kept.First, kept.Peak, kept.PeakAt
			if kept.Hours != nil {
				s.Hours = kept.Hours
			}
			for k, p := range kept.Players {
				if p != nil && playerName.MatchString(p.Name) {
					s.Players[k] = p
				}
			}
		}
	}
	return s
}

func (s *stats) save() {
	raw, err := json.Marshal(s)
	if err == nil {
		tmp := s.path + ".tmp"
		if os.WriteFile(tmp, append(raw, '\n'), 0o644) == nil {
			os.Rename(tmp, s.path)
		}
	}
}

// What Paper 26.3 prints for tps and mspt:
//
//	[13:43:04 INFO]: TPS from last 1m, 5m, 15m: 20.0, 20.0, 20.0
//	[13:43:08 INFO]: Server tick times (avg/min/max) from last 5s, 10s, 1m:
//	[13:43:08 INFO]: ◴ 0.7/0.2/38.4, 0.5/0.2/38.4, 0.3/0.1/38.4
var (
	tpsLine       = regexp.MustCompile(`^\[[0-9:]+ INFO\]: TPS from last 1m, 5m, 15m: \*?([0-9.]+), \*?([0-9.]+), \*?([0-9.]+)$`)
	msptHeader    = regexp.MustCompile(`^\[[0-9:]+ INFO\]: Server tick times \(avg/min/max\) from last 5s, 10s, 1m:$`)
	msptLine      = regexp.MustCompile(`^\[[0-9:]+ INFO\]: \S* ?[0-9.]+/[0-9.]+/[0-9.]+, [0-9.]+/[0-9.]+/[0-9.]+, ([0-9.]+)/[0-9.]+/([0-9.]+)$`)
	askedQuietFor = 10 * time.Second
)

// read takes one line of Paper's log. It returns true for a line that
// answers this process's own question, which the admin page's log leaves
// out; a person who types tps in the console still sees the answer.
func (s *stats) read(line string) (quiet bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ours := s.now().Sub(s.asked) < askedQuietFor
	if m := tpsLine.FindStringSubmatch(line); m != nil {
		for i := range 3 {
			s.tps[i], _ = strconv.ParseFloat(m[i+1], 64)
		}
		s.measured = s.now()
		return ours
	}
	if msptHeader.MatchString(line) {
		s.wantMSPT = true
		return ours
	}
	if s.wantMSPT {
		s.wantMSPT = false
		if m := msptLine.FindStringSubmatch(line); m != nil {
			s.mspt[0], _ = strconv.ParseFloat(m[1], 64)
			s.mspt[1], _ = strconv.ParseFloat(m[2], 64)
			s.measured = s.now()
			return ours
		}
	}
	if m := cameOrWent.FindStringSubmatch(line); m != nil {
		s.cameOrWent(m[1], m[2] == "joined")
	}
	return false
}

func (s *stats) cameOrWent(name string, joined bool) {
	now := s.now().UTC()
	key := strings.ToLower(name)
	p := s.Players[key]
	if p == nil {
		p = &playerRecord{Name: name, First: now}
		s.Players[key] = p
	}
	p.Name, p.Last = name, now
	if joined {
		p.Joins++
		s.online[key] = now
		if len(s.online) > s.Peak {
			s.Peak, s.PeakAt = len(s.online), now
		}
	} else if at, ok := s.online[key]; ok {
		p.Seconds += int64(now.Sub(at).Seconds())
		delete(s.online, key)
	}
	s.save()
}

// gone is told that Paper has stopped: everyone online has left.
func (s *stats) gone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	for key, at := range s.online {
		if p := s.Players[key]; p != nil {
			p.Seconds += int64(now.Sub(at).Seconds())
			p.Last = now
		}
	}
	s.online = map[string]time.Time{}
	s.tps, s.mspt, s.measured = [3]float64{}, [2]float64{}, time.Time{}
	s.save()
}

// minute records one minute: up when the game was running.
func (s *stats) minute(up bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	// The count starts with the first minute the game ran: a new server's
	// first fetch and boot are not downtime.
	if s.First.IsZero() {
		if !up {
			return
		}
		s.First = now.Truncate(time.Minute)
	}
	if up {
		key := now.Format("2006-01-02T15")
		s.Hours[key] = min(s.Hours[key]+1, 60)
	}
	cut := now.Add(-31 * 24 * time.Hour).Format("2006-01-02T15")
	for k := range s.Hours {
		if k < cut {
			delete(s.Hours, k)
		}
	}
	s.save()
}

// uptime is the share of the minutes in the last window that the game was
// running, counted from the first minute sampled. A minute with no sample,
// because this process was not running, counts as down. -1 when there is
// nothing to count yet.
func (s *stats) uptime(window time.Duration) float64 {
	now := s.now().UTC()
	from := now.Add(-window)
	if s.First.After(from) {
		from = s.First
	}
	want := now.Sub(from).Minutes()
	if s.First.IsZero() || want < 1 {
		return -1
	}
	up := 0
	first := from.Truncate(time.Hour).Format("2006-01-02T15")
	for k, m := range s.Hours {
		if k >= first {
			up += m
		}
	}
	return min(float64(up)/want, 1)
}

// days is the uptime of each of the last n days, oldest first; -1 for a day
// before the first sample.
func (s *stats) days(n int) []dayUp {
	now := s.now().UTC()
	today := now.Truncate(24 * time.Hour)
	var out []dayUp
	for i := n - 1; i >= 0; i-- {
		start := today.Add(-time.Duration(i) * 24 * time.Hour)
		end := start.Add(24 * time.Hour)
		if now.Before(end) {
			end = now
		}
		if s.First.After(start) {
			start = s.First
		}
		d := dayUp{Day: today.Add(-time.Duration(i) * 24 * time.Hour).Format("2006-01-02"), Share: -1}
		if want := end.Sub(start).Minutes(); !s.First.IsZero() && want >= 1 {
			up := 0
			for h := range 24 {
				up += s.Hours[d.Day+"T"+twoDigits(h)]
			}
			d.Share = min(float64(up)/want, 1)
		}
		out = append(out, d)
	}
	return out
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

type dayUp struct {
	Day   string  `json:"day"`
	Share float64 `json:"share"` // 0 to 1; -1 before the server was sampled
}

// statsView is the public part, for the status page and /status.json:
// counts, never a player's name.
type statsView struct {
	TPS        []float64 `json:"tps,omitempty"`      // 1, 5 and 15 minutes
	MSPT       float64   `json:"msptAvg,omitempty"`  // the average tick over the last minute, in ms
	MSPTMax    float64   `json:"msptMax,omitempty"`  // the longest tick over the last minute, in ms
	CPU        float64   `json:"cpuCores"`           // in cores
	CPUMax     float64   `json:"cpuLimit,omitempty"` // in cores
	Memory     int64     `json:"memoryBytes"`        // the container's
	MemoryMax  int64     `json:"memoryLimit,omitempty"`
	World      int64     `json:"worldBytes"`
	DiskUsed   int64     `json:"diskUsedBytes"`
	DiskTotal  int64     `json:"diskBytes"`
	Online     int       `json:"playersOnline"`
	Ever       int       `json:"playersEver"`
	Hours      float64   `json:"hoursPlayed"`
	Peak       int       `json:"peakOnline"`
	Uptime24h  float64   `json:"uptime24h"`
	Uptime7d   float64   `json:"uptime7d"`
	Uptime30d  float64   `json:"uptime30d"`
	Days       []dayUp   `json:"days"`
	SampledFor string    `json:"sampledSince,omitempty"`
}

func (s *stats) view() statsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	v := statsView{CPU: s.cpu, CPUMax: s.cpuMax, Memory: s.memory, MemoryMax: s.memoryMax, World: s.world,
		DiskUsed: s.diskUsed, DiskTotal: s.diskTotal, Online: len(s.online), Ever: len(s.Players), Peak: s.Peak,
		Uptime24h: s.uptime(24 * time.Hour), Uptime7d: s.uptime(7 * 24 * time.Hour), Uptime30d: s.uptime(30 * 24 * time.Hour),
		Days: s.days(30)}
	if !s.First.IsZero() {
		v.SampledFor = s.First.Format(time.RFC3339)
	}
	if !s.measured.IsZero() && now.Sub(s.measured) < 3*time.Minute {
		v.TPS = s.tps[:]
		v.MSPT, v.MSPTMax = s.mspt[0], s.mspt[1]
	}
	var secs int64
	for key, p := range s.Players {
		secs += p.Seconds
		if at, ok := s.online[key]; ok {
			secs += int64(now.Sub(at).Seconds())
		}
	}
	v.Hours = float64(secs) / 3600
	return v
}

// playerRow is one player, for the admin page alone.
type playerRow struct {
	Name   string
	First  time.Time
	Last   time.Time
	Joins  int
	Hours  float64
	Online bool
}

func (s *stats) players() []playerRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	var out []playerRow
	for key, p := range s.Players {
		secs := p.Seconds
		at, on := s.online[key]
		if on {
			secs += int64(now.Sub(at).Seconds())
		}
		out = append(out, playerRow{Name: p.Name, First: p.First, Last: p.Last, Joins: p.Joins, Hours: float64(secs) / 3600, Online: on})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out
}

// sample keeps the stats current until ctx ends: the uptime every minute,
// tps and mspt (and how far the map is drawn, when it is on) every 30
// seconds while the game runs, the container every 15
// seconds and the world's size every 10 minutes.
func (srv *server) sample(ctx context.Context) {
	s := srv.stats
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	n := 0
	for {
		running := srv.running()
		if n%2 == 0 && running {
			s.mu.Lock()
			s.asked = s.now()
			s.mu.Unlock()
			srv.console.sendQuiet("tps")
			srv.console.sendQuiet("mspt")
			if srv.webMap.on {
				srv.mapDrawn.ask()
				srv.console.sendQuiet("bluemap")
			}
		}
		if n%4 == 0 {
			s.minute(running)
		}
		if n%40 == 0 {
			world := dirBytes(srv.serverDir, func(rel string) bool { return strings.HasPrefix(rel, "world") })
			used, total := disk(srv.st.DataDir)
			s.mu.Lock()
			s.world, s.diskUsed, s.diskTotal = world, used, total
			s.mu.Unlock()
		}
		s.container()
		n++
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (srv *server) running() bool {
	phase, _ := srv.st.get()
	return phase == "running"
}

// container reads the container's own CPU and memory from its cgroup: v2,
// or v1 where that is what there is, as under gVisor. Where there is
// neither, as on a laptop, it reads nothing.
func (s *stats) container() {
	s.readContainer("/sys/fs/cgroup/")
}

func (s *stats) readContainer(cg string) {
	mem, memMax, usage, cpuMax := cgroupV2(cg)
	if usage < 0 {
		mem, memMax, usage, cpuMax = cgroupV1(cg)
	}
	if memMax >= 1<<60 {
		memMax = 0 // no limit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.memory, s.memoryMax, s.cpuMax = mem, memMax, cpuMax
	if usage >= 0 {
		if !s.lastAt.IsZero() && usage >= s.lastCPU {
			if secs := now.Sub(s.lastAt).Seconds(); secs > 0 {
				s.cpu = float64(usage-s.lastCPU) / 1e6 / secs
			}
		}
		s.lastCPU, s.lastAt = usage, now
	}
}

// cgroupV2 reads memory in bytes, CPU used in microseconds and the CPU limit
// in cores; usage is -1 when there is no v2 cgroup.
func cgroupV2(cg string) (mem, memMax, usage int64, cpuMax float64) {
	usage = -1
	raw, err := os.ReadFile(cg + "cpu.stat")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "usage_usec "); ok {
			usage, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	mem, _ = readInt(cg + "memory.current")
	memMax, _ = readInt(cg + "memory.max")
	if raw, err := os.ReadFile(cg + "cpu.max"); err == nil {
		if q, p, ok := strings.Cut(strings.TrimSpace(string(raw)), " "); ok && q != "max" {
			qn, _ := strconv.ParseFloat(q, 64)
			pn, _ := strconv.ParseFloat(p, 64)
			if pn > 0 {
				cpuMax = qn / pn
			}
		}
	}
	return
}

// cgroupV1 reads the same from v1's files; usage is -1 when there are none.
func cgroupV1(cg string) (mem, memMax, usage int64, cpuMax float64) {
	usage = -1
	if ns, err := readInt(cg + "cpuacct/cpuacct.usage"); err == nil {
		usage = ns / 1000
	}
	mem, _ = readInt(cg + "memory/memory.usage_in_bytes")
	memMax, _ = readInt(cg + "memory/memory.limit_in_bytes")
	quota, err1 := readInt(cg + "cpu/cpu.cfs_quota_us")
	period, err2 := readInt(cg + "cpu/cpu.cfs_period_us")
	if err1 == nil && err2 == nil && quota > 0 && period > 0 {
		cpuMax = float64(quota) / float64(period)
	}
	return
}

func readInt(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}

// dirBytes adds up the files under dir whose path, relative to dir, keep
// says yes to.
func dirBytes(dir string, keep func(rel string) bool) int64 {
	var n int64
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if d.IsDir() {
			if rel != "." && !keep(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err == nil {
			n += info.Size()
		}
		return nil
	})
	return n
}

// disk is the volume's bytes in use and its size.
func disk(dir string) (used, total int64) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, 0
	}
	total = int64(st.Blocks) * int64(st.Bsize)
	return total - int64(st.Bfree)*int64(st.Bsize), total
}
