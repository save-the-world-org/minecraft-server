package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatsReadTPSAndMSPT(t *testing.T) {
	s := newStats(filepath.Join(t.TempDir(), "stats.json"))
	now := time.Date(2026, 12, 16, 13, 43, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	// A person typed tps: the answer stays in the log.
	if s.read("[13:43:04 INFO]: TPS from last 1m, 5m, 15m: *20.0, 19.5, 18.25") {
		t.Error("an answer to a person's tps was left out of the log")
	}
	// This process asked: both answers are left out.
	s.asked = now
	for _, line := range []string{
		"[13:43:04 INFO]: TPS from last 1m, 5m, 15m: 20.0, 19.5, 18.25",
		"[13:43:08 INFO]: Server tick times (avg/min/max) from last 5s, 10s, 1m:",
		"[13:43:08 INFO]: ◴ 0.7/0.2/38.4, 0.5/0.2/38.4, 0.3/0.1/38.4",
	} {
		if !s.read(line) {
			t.Errorf("the server's own question showed in the log: %q", line)
		}
	}
	v := s.view()
	if len(v.TPS) != 3 || v.TPS[0] != 20 || v.TPS[2] != 18.25 || v.MSPT != 0.3 || v.MSPTMax != 38.4 {
		t.Errorf("view: %+v", v)
	}
	// Old numbers are not shown.
	now = now.Add(5 * time.Minute)
	if v := s.view(); v.TPS != nil {
		t.Errorf("five minutes on, tps is still shown: %v", v.TPS)
	}
	// A line that only looks like the tick times, not after the header, is
	// the log's.
	if s.read("[13:50:08 INFO]: ◴ 0.7/0.2/38.4, 0.5/0.2/38.4, 0.3/0.1/38.4") {
		t.Error("a stray line was taken for the tick times")
	}
}

func TestStatsPlayersAndUptime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	s := newStats(path)
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	// Minutes before the game first ran do not count.
	for range 5 {
		s.minute(false)
	}
	if u := s.uptime(time.Hour); u != -1 {
		t.Errorf("before the game ever ran, uptime is %v", u)
	}
	// Two hours of minutes: the first up, the second down.
	for range 60 {
		s.minute(true)
		now = now.Add(time.Minute)
	}
	for range 60 {
		s.minute(false)
		now = now.Add(time.Minute)
	}
	if u := s.uptime(24 * time.Hour); u < 0.49 || u > 0.51 {
		t.Errorf("uptime over two hours, one of them down: %v", u)
	}
	days := s.days(30)
	if len(days) != 30 || days[28].Share != -1 || days[29].Share < 0.49 || days[29].Share > 0.51 || days[29].Day != "2026-12-16" {
		t.Errorf("days: %v", days[27:])
	}

	s.read("[12:00:00 INFO]: Ada joined the game")
	s.read("[12:00:00 INFO]: Bob joined the game")
	if v := s.view(); v.Online != 2 || v.Peak != 2 {
		t.Errorf("two joined: %+v", v)
	}
	now = now.Add(30 * time.Minute)
	s.read("[12:30:00 INFO]: Ada left the game")
	s.read("[12:30:00 INFO]: <Ada> Bob left the game") // chat, not a leave
	now = now.Add(30 * time.Minute)
	v := s.view()
	if v.Online != 1 || v.Ever != 2 || v.Hours < 1.49 || v.Hours > 1.51 {
		t.Errorf("after Ada left: %+v", v)
	}
	// The public numbers carry no name.
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), "Ada") || strings.Contains(string(raw), "Bob") {
		t.Errorf("status.json names a player: %s", raw)
	}
	rows := s.players()
	if len(rows) != 2 || rows[0].Name != "Ada" || rows[0].Joins != 1 || rows[1].Name != "Bob" || !rows[1].Online {
		t.Errorf("rows: %+v", rows)
	}

	// Paper stopped: Bob's hour is kept, and it all outlives the process.
	s.gone()
	kept := newStats(path)
	kept.now = s.now
	if p := kept.Players["bob"]; p == nil || p.Seconds != 3600 || kept.Peak != 2 || len(kept.online) != 0 {
		t.Errorf("read back: %+v", kept.Players["bob"])
	}
	if u := kept.uptime(24 * time.Hour); u < 0.33 || u > 0.34 {
		t.Errorf("read back, uptime over three hours with one up: %v", u)
	}
}

func TestControlRoom(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	a.s.st.Paper = paperJar.name
	write(t, a.s.serverDir, "server.properties", "motd=\\u00A7aThe \\u00A7lGoat Town\n")
	t.Setenv("GAME_ADDRESS", "net.example.com")
	h := routes(a.s, a, "127.0.0.1:1")

	w := ask(h, "GET", "/")
	body := w.Body.String()
	for _, want := range []string{"<title>The Goat Town</title>", `id="addr">net.example.com<`, "Java Edition 26.3", "Book a call", `href="https://darkshift.io/book/"`, "Not an official Minecraft product", "players online", `src="/goat.svg"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the control room lacks %q", want)
		}
	}
	if w.Code != http.StatusOK {
		t.Errorf("a running server answered %d", w.Code)
	}
	if w := ask(h, "GET", "/goat.svg"); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "<?xml") {
		t.Errorf("goat.svg answered %d", w.Code)
	}

	// A game that has failed for good is down, for the platform too.
	a.s.st.set("failed", "gave up after 5 starts")
	if w := ask(h, "GET", "/"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "gave up after 5 starts") {
		t.Errorf("a failed server answered %d", w.Code)
	}

	t.Setenv("FUNNEL_URL", "off")
	if strings.Contains(ask(h, "GET", "/").Body.String(), "Book a call") {
		t.Error("FUNNEL_URL=off still shows the call to action")
	}
	os.Remove(filepath.Join(a.s.serverDir, "server.properties"))
	if !strings.Contains(ask(h, "GET", "/").Body.String(), "<title>A Minecraft server</title>") {
		t.Error("with no motd the title is not the default")
	}
}

func TestGameVersion(t *testing.T) {
	for jar, want := range map[string]string{"paper-26.3-263.jar": "26.3", "paper-26.4.1-12.jar": "26.4.1", "other.jar": ""} {
		if got := gameVersion(jar); got != want {
			t.Errorf("%s: %q", jar, got)
		}
	}
}

func TestStatsReadTheCgroup(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"v2": {"cpu.stat": "usage_usec 1000000\nuser_usec 1\n", "memory.current": "1048576\n", "memory.max": "3221225472\n", "cpu.max": "100000 100000\n"},
		"v1": {"cpuacct/cpuacct.usage": "1000000000\n", "memory/memory.usage_in_bytes": "1048576\n", "memory/memory.limit_in_bytes": "3221225472\n", "cpu/cpu.cfs_quota_us": "100000\n", "cpu/cpu.cfs_period_us": "100000\n"},
	} {
		dir := t.TempDir() + "/"
		for f, body := range files {
			write(t, dir, f, body)
		}
		s := newStats(filepath.Join(t.TempDir(), "stats.json"))
		now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return now }
		s.readContainer(dir)
		now = now.Add(10 * time.Second)
		if name == "v2" {
			write(t, dir, "cpu.stat", "usage_usec 6000000\n")
		} else {
			write(t, dir, "cpuacct/cpuacct.usage", "6000000000\n")
		}
		s.readContainer(dir)
		if v := s.view(); v.CPU != 0.5 || v.CPUMax != 1 || v.Memory != 1<<20 || v.MemoryMax != 3<<30 {
			t.Errorf("%s: %+v", name, v)
		}
	}
}
