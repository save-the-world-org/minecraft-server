package main

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePaper stands in for Java and Paper: a shell script that says it is up,
// then reads console commands as Paper does. It notes each start and each
// command in the file $NOTES, answers save-all flush with the line Paper 26.3
// prints, keeps an allow list, and exits on stop.
const fakePaper = `
echo start >> "$NOTES"
echo '[14:05:00 INFO]: Done (0.1s)! For help, type "help"'
while IFS= read -r line; do
  echo "$line" >> "$NOTES"
  case "$line" in
    stop)
      [ -n "$DEAF" ] && continue
      echo '[14:05:09 INFO]: Stopping the server'
      [ -n "$SLOW_STOP" ] && sleep "$SLOW_STOP"
      exit 0 ;;
    save-off) echo '[14:05:01 INFO]: System chat: Automatic saving is now disabled' ;;
    "save-all flush")
      echo '[14:05:02 INFO]: System chat: Saving the game (this may take a moment!)'
      [ -z "$NO_SAVE" ] && echo '[14:05:02 INFO]: System chat: Saved the game' ;;
    save-on) echo '[14:05:03 INFO]: System chat: Automatic saving is now enabled' ;;
    "whitelist add "*)
      printf '[{"name":"%s"}]' "${line#whitelist add }" > whitelist.json
      echo "[14:05:04 INFO]: System chat: Added ${line#whitelist add } to the whitelist" ;;
  esac
done
`

// testServer is a server over a new data folder whose Paper is fakePaper,
// with the given extra environment for it.
func testServer(t *testing.T, env ...string) *server {
	t.Helper()
	t.Setenv("PROXY_PROTOCOL", "")
	os.Unsetenv("ALLOW_PLAYERS")
	os.Unsetenv("OP_PLAYERS")
	st := &status{DataDir: t.TempDir(), HeapMB: 256}
	s := newServer(st, 0, 4)
	s.stopWait, s.saveWait = 10*time.Second, 10*time.Second
	s.restartWait = 2 * time.Millisecond
	s.backups.free = func(string) (uint64, error) { return 1 << 40, nil }
	notes := filepath.Join(st.DataDir, "notes")
	s.command = func() *exec.Cmd {
		cmd := exec.Command("sh", "-c", fakePaper)
		cmd.Env = append(append(os.Environ(), "NOTES="+notes), env...)
		return cmd
	}
	return s
}

// notes is what fakePaper wrote down: each start and each command, in order.
func notes(s *server) string {
	raw, _ := os.ReadFile(filepath.Join(s.st.DataDir, "notes"))
	return strings.Join(strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(raw)), " ", "_")), " ")
}

// supervised runs the supervisor until the test ends, and waits for Paper to be up.
func supervised(t *testing.T, s *server) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.supervise(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	until(t, "the server to be running", func() bool { return phase(s) == "running" })
	return stop
}

func phase(s *server) string {
	p, _ := s.st.get()
	return p
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("waited 15 seconds for %s", what)
}

func TestSupervisorStopsPaperCleanly(t *testing.T) {
	s := testServer(t)
	if err := s.console.send("list"); !errors.Is(err, errNoServer) {
		t.Fatalf("a command with no server running: %v", err)
	}
	stop := supervised(t, s)
	if err := s.console.send("say one\r\nstop"); err != nil {
		t.Fatal(err)
	}
	until(t, "the command to arrive", func() bool { return strings.Contains(notes(s), "say_onestop") })
	stop()
	if p, detail := s.st.get(); p != "stopped" || detail != "" {
		t.Fatalf("after the context ended: %s %q", p, detail)
	}
	if got := notes(s); got != "start say_onestop stop" {
		t.Fatalf("Paper saw: %s", got)
	}
	if err := s.console.send("list"); !errors.Is(err, errNoServer) {
		t.Fatalf("a command after the server stopped: %v", err)
	}
	if !exists(s.serverDir, "eula.txt") || !strings.Contains(read(t, s.serverDir, "server.properties"), "server-port=25565") {
		t.Fatal("the server directory was not prepared before the start")
	}
}

func TestSupervisorKillsAPaperThatWillNotStop(t *testing.T) {
	s := testServer(t, "DEAF=1")
	s.stopWait = 200 * time.Millisecond
	stop := supervised(t, s)
	stop()
	if p, detail := s.st.get(); p != "stopped" || !strings.Contains(detail, "killed") {
		t.Fatalf("after the context ended: %s %q", p, detail)
	}
}

func TestSupervisorSaysWhenPaperExits(t *testing.T) {
	s := testServer(t)
	s.command = func() *exec.Cmd { return exec.Command("sh", "-c", "echo boom; exit 3") }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.supervise(ctx)
	until(t, "the phase failed", func() bool { return phase(s) == "failed" })
	if _, detail := s.st.get(); !strings.Contains(detail, "exit status 3") {
		t.Fatalf("the detail is %q", detail)
	}
	if got := s.logs.tail(); len(got) != s.maxStarts || got[0] != "boom" {
		t.Fatalf("the kept log lines: %q", got)
	}
}

// crashOnce is a Paper that comes up and exits with the watchdog's status
// the first time, and is fakePaper from then on.
const crashOnce = `
if [ ! -e crashed ]; then
  : > crashed
  echo '[14:05:00 INFO]: Done (0.1s)! For help, type "help"'
  exit 70
fi
` + fakePaper

func TestSupervisorStartsPaperAgainAfterACrash(t *testing.T) {
	s := testServer(t)
	notes := filepath.Join(s.st.DataDir, "notes")
	s.command = func() *exec.Cmd {
		cmd := exec.Command("sh", "-c", crashOnce)
		cmd.Env = append(os.Environ(), "NOTES="+notes)
		return cmd
	}
	stop := supervised(t, s)
	until(t, "the second Paper to be up", func() bool { return s.st.snapshot().Restarts == 1 && phase(s) == "running" })
	v := s.st.snapshot()
	if v.RestartsSince == nil || time.Since(*v.RestartsSince) > time.Minute || v.Detail != "" {
		t.Fatalf("after one crash: restarts since %v, detail %q", v.RestartsSince, v.Detail)
	}
	if !exists(s.serverDir, "crashed") {
		t.Fatal("the first Paper never ran")
	}
	// The one that runs now takes commands, and a stop asked for ends it.
	if err := s.console.send("list"); err != nil {
		t.Fatal(err)
	}
	stop()
	if got, p := s.st.snapshot().Restarts, phase(s); got != 1 || p != "stopped" {
		t.Fatalf("after the stop: %d restarts, phase %s", got, p)
	}
}

func TestSupervisorGivesUpAfterFiveStartsInTenMinutes(t *testing.T) {
	s := testServer(t)
	if s.maxStarts != 5 || s.startWindow != 10*time.Minute {
		t.Fatalf("the limit is %d starts in %s", s.maxStarts, s.startWindow)
	}
	started := filepath.Join(s.st.DataDir, "started")
	s.command = func() *exec.Cmd { return exec.Command("sh", "-c", `echo start >> "$0"; exit 70`, started) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.supervise(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	until(t, "the phase failed", func() bool { return phase(s) == "failed" })
	if _, detail := s.st.get(); !strings.Contains(detail, "gave up after 5 starts in 10m0s") || !strings.Contains(detail, "exit status 70") {
		t.Fatalf("the detail is %q", detail)
	}
	time.Sleep(50 * s.restartWait) // nothing starts it a sixth time
	raw, _ := os.ReadFile(started)
	if got := strings.Count(string(raw), "start"); got != 5 {
		t.Fatalf("Paper was started %d times", got)
	}
	if got := s.st.snapshot().Restarts; got != 4 {
		t.Fatalf("the status counts %d restarts", got)
	}
	if p := phase(s); p != "failed" {
		t.Fatalf("the phase became %s", p)
	}
}

func TestRestartWaitsLongerEachTimeAndForgetsOldStarts(t *testing.T) {
	s := testServer(t)
	s.restartWait = 5 * time.Second
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for n, want := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
		s.starts = append(s.starts, now)
		if wait, ok := s.restartIn(now); !ok || wait != want {
			t.Errorf("after %d starts: wait %s, %v, want %s", n+1, wait, ok, want)
		}
	}
	s.starts = append(s.starts, now)
	if _, ok := s.restartIn(now.Add(9 * time.Minute)); ok {
		t.Error("a sixth start within ten minutes was allowed")
	}
	if wait, ok := s.restartIn(now.Add(10 * time.Minute)); !ok || wait != 5*time.Second {
		t.Errorf("ten minutes later: wait %s, %v", wait, ok)
	}
}

func TestAStopThatWasAskedForIsNotACrash(t *testing.T) {
	s := testServer(t)
	stop := supervised(t, s)

	// A restore stops Paper and starts it again: once, and not as a restart.
	snap := "20261211T140500Z-uploaded.tar.gz"
	snapshotOf(t, filepath.Join(s.backups.dir, snap), file("world/level.dat", "a good world"))
	if err := s.requestRestore(snap); err != nil {
		t.Fatal(err)
	}
	until(t, "Paper to be started again", func() bool { return strings.Count(notes(s), "start") == 2 && phase(s) == "running" })
	time.Sleep(50 * s.restartWait)
	if got := notes(s); got != "start stop start" {
		t.Fatalf("Paper saw: %s", got)
	}

	// The shutdown stops it and leaves it stopped.
	stop()
	time.Sleep(50 * s.restartWait)
	if got := notes(s); got != "start stop start stop" {
		t.Fatalf("Paper saw: %s", got)
	}
	if v := s.st.snapshot(); v.Restarts != 0 || v.RestartsSince != nil || v.Phase != "stopped" {
		t.Fatalf("after two stops that were asked for: %d restarts, phase %s", v.Restarts, v.Phase)
	}
}

func TestSnapshotOfARunningServerSavesFirst(t *testing.T) {
	s := testServer(t)
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "the world")
	write(t, s.serverDir, "logs/latest.log", "not carried")

	take, err := s.snapshotStart()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.snapshotStart(); !errors.Is(err, errBusy) {
		t.Fatalf("a second snapshot while one is under way: %v", err)
	}
	name, err := take()
	if err != nil {
		t.Fatal(err)
	}
	until(t, "save-on to arrive", func() bool { return strings.HasSuffix(notes(s), "save-on") })
	if got := notes(s); got != "start save-off save-all_flush save-on" {
		t.Fatalf("Paper saw: %s", got)
	}
	names := strings.Join(archiveNames(t, filepath.Join(s.backups.dir, name)), " ")
	if !strings.Contains(names, "world/level.dat") || strings.Contains(names, "logs/") {
		t.Fatalf("the snapshot holds: %s", names)
	}
	v := s.backups.view()
	if v.Newest == nil || !strings.Contains(v.Note, "snapshot taken") {
		t.Fatalf("the status says: %+v", v)
	}
	if _, err := s.snapshotStart(); err != nil {
		t.Fatalf("a snapshot after the first is done: %v", err)
	}
	s.backups.setBusy("")
	s.backups.mu.Unlock()
}

func TestSnapshotFailsWhenPaperNeverSaysSaved(t *testing.T) {
	s := testServer(t, "NO_SAVE=1")
	s.saveWait = 150 * time.Millisecond
	supervised(t, s)
	take, err := s.snapshotStart()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := take(); err == nil || !strings.Contains(err.Error(), "saved") {
		t.Fatalf("a snapshot without the saved line: %v", err)
	}
	until(t, "save-on to arrive", func() bool { return strings.HasSuffix(notes(s), "save-on") })
	if len(s.backups.list()) != 0 {
		t.Fatal("a failed snapshot left a file")
	}
	if v := s.backups.view(); !strings.Contains(v.Note, "snapshot failed") {
		t.Fatalf("the status says: %+v", v)
	}
}

func TestSavedLineIsPapersOwn(t *testing.T) {
	for line, want := range map[string]bool{
		"[14:05:00 INFO]: System chat: Saved the game":                                     true,
		"[14:05:00 INFO]: System chat: Saving the game (this may take a moment!)":          false,
		"[14:05:00 INFO]: <Ada> System chat: Saved the game":                               false,
		"[14:05:00 INFO]: [Not Secure] <Ada> [14:05:00 INFO]: System chat: Saved the game": false,
		"> save-all flush": false,
	} {
		if got := savedLine.MatchString(line); got != want {
			t.Errorf("%q: %v", line, got)
		}
	}
}

func TestSnapshotOnlyInAPhaseThatCanTakeOne(t *testing.T) {
	s := testServer(t)
	for _, p := range []string{"fetching", "starting", "restoring", "stopping"} {
		s.st.set(p, "")
		var not *notNow
		if _, err := s.snapshotStart(); !errors.As(err, &not) {
			t.Errorf("a snapshot while %s: %v", p, err)
		}
	}
	// With Paper down the folder is archived as it is.
	s.st.set("failed", "")
	if _, err := s.snapshotStart(); err == nil {
		t.Error("a snapshot with no server directory")
	}
	write(t, s.serverDir, "world/level.dat", "x")
	take, err := s.snapshotStart()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := take(); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleTakesSnapshotsWhileRunning(t *testing.T) {
	s := testServer(t)
	s.backups.every = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.schedule(ctx)
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "x")
	until(t, "a scheduled snapshot", func() bool { return len(s.backups.list()) > 0 })
	if !strings.Contains(notes(s), "save-all_flush") {
		t.Fatalf("Paper saw: %s", notes(s))
	}
}

func TestRestoreStopsPaperReplacesTheWorldAndStartsItAgain(t *testing.T) {
	s := testServer(t, "SLOW_STOP=0.3")
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "one")
	write(t, s.serverDir, "logs/latest.log", "the log")
	take, _ := s.snapshotStart()
	name, err := take()
	if err != nil {
		t.Fatal(err)
	}
	write(t, s.serverDir, "world/level.dat", "two")
	write(t, s.serverDir, "world/griefed", "x")
	write(t, s.serverDir, "bluemap/web/maps/world/tiles/1/x0/z0.prbm", "the old world drawn")
	write(t, s.serverDir, "bluemap/web/index.html", "BlueMap's web app")

	if err := s.requestRestore("20200101T000000Z.tar.gz"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restoring a snapshot that is not there: %v", err)
	}
	if err := s.requestRestore(name); err != nil {
		t.Fatal(err)
	}
	until(t, "the phase restoring", func() bool { return phase(s) == "restoring" })
	if err := s.requestRestore(name); err == nil {
		t.Fatal("a second restore was taken while one is under way")
	}
	until(t, "the server to be running again", func() bool { return phase(s) == "running" })

	if got := read(t, s.serverDir, "world/level.dat"); got != "one" {
		t.Errorf("the world is %q", got)
	}
	if exists(s.serverDir, "world/griefed") {
		t.Error("what was built after the snapshot is still there")
	}
	if !exists(s.serverDir, "logs/latest.log") || exists(s.st.DataDir, "restore-aside") {
		t.Error("the logs are gone, or the set-aside contents were left behind")
	}
	// BlueMap draws the restored world from nothing; its web app stays.
	if exists(s.serverDir, "bluemap/web/maps") || !exists(s.serverDir, "bluemap/web/index.html") {
		t.Error("the old world's map is still there, or BlueMap's web app went with it")
	}
	if got := notes(s); got != "start save-off save-all_flush save-on stop start" {
		t.Errorf("Paper saw: %s", got)
	}
	// The state from before the restore is a snapshot too.
	var before string
	for _, snap := range s.backups.list() {
		if strings.Contains(snap.Name, beforeRestore) {
			before = snap.Name
		}
	}
	if before == "" {
		t.Fatalf("no snapshot from before the restore: %s", snapshotNames(s.backups))
	}
	out := t.TempDir()
	if err := extract(filepath.Join(s.backups.dir, before), out); err != nil || read(t, out, "world/level.dat") != "two" {
		t.Errorf("the snapshot from before the restore holds %q (%v)", read(t, out, "world/level.dat"), err)
	}
	s.backups.state.Lock()
	said := s.backups.restore
	s.backups.state.Unlock()
	if !strings.Contains(said, name+" restored") {
		t.Errorf("the restore note: %q", said)
	}
	// Commands reach the Paper started after the restore.
	if err := s.console.send("whitelist add Ada"); err != nil {
		t.Fatal(err)
	}
	until(t, "the new Paper to take a command", func() bool { return read(t, s.serverDir, "whitelist.json") == `[{"name":"Ada"}]` })
}

func TestRestoreWithoutFreeSpaceSaysSo(t *testing.T) {
	s := testServer(t)
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "one")
	take, _ := s.snapshotStart()
	name, err := take()
	if err != nil {
		t.Fatal(err)
	}
	write(t, s.serverDir, "world/level.dat", "two")
	s.backups.free = func(string) (uint64, error) { return 0, nil }
	if err := s.requestRestore(name); err != nil {
		t.Fatal(err)
	}
	said := func() string {
		s.backups.state.Lock()
		defer s.backups.state.Unlock()
		return s.backups.restore
	}
	until(t, "the restore", func() bool { return said() != "" && phase(s) == "running" })
	if !strings.Contains(said(), "without a snapshot of the state before it") || read(t, s.serverDir, "world/level.dat") != "one" {
		t.Fatalf("the restore note: %q; the world: %q", said(), read(t, s.serverDir, "world/level.dat"))
	}
	if got := snapshotNames(s.backups); got != name {
		t.Fatalf("the snapshots: %s", got)
	}
}

func TestRestoreOfABadSnapshotNeverStopsPaper(t *testing.T) {
	s := testServer(t)
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "the world")
	bad := "20261211T140500Z-uploaded.tar.gz"
	snapshotOf(t, filepath.Join(s.backups.dir, bad), file("world/level.dat", "x"),
		entry{hdr: tar.Header{Name: "world/link", Typeflag: tar.TypeSymlink, Linkname: "/etc"}})
	if err := s.requestRestore(bad); err != nil {
		t.Fatal(err)
	}
	said := func() string {
		s.backups.state.Lock()
		defer s.backups.state.Unlock()
		return s.backups.restore
	}
	until(t, "the restore to be refused", func() bool { return said() != "" && phase(s) == "running" })
	if !strings.Contains(said(), "was not restored") || notes(s) != "start" || read(t, s.serverDir, "world/level.dat") != "the world" {
		t.Fatalf("the restore note: %q; Paper saw: %s", said(), notes(s))
	}
}

func TestRestoreThatFailsPutsTheWorldBackAndStartsPaper(t *testing.T) {
	s := testServer(t)
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "the world as it was")
	// The snapshot reads as a good one, and cannot be extracted here: its
	// logs folder would be written through a link in the server directory.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.serverDir, "logs")); err != nil {
		t.Fatal(err)
	}
	snap := "20261211T140500Z-uploaded.tar.gz"
	snapshotOf(t, filepath.Join(s.backups.dir, snap), file("world/level.dat", "from the snapshot"), file("logs/x", "x"))
	if err := s.requestRestore(snap); err != nil {
		t.Fatal(err)
	}
	until(t, "Paper to be started again", func() bool { return notes(s) == "start stop start" && phase(s) == "running" })
	if got := read(t, s.serverDir, "world/level.dat"); got != "the world as it was" {
		t.Errorf("the world is %q", got)
	}
	if exists(outside, "x") || exists(s.st.DataDir, "restore-aside") {
		t.Error("a file was written outside, or the set-aside contents were left behind")
	}
	s.backups.state.Lock()
	said := s.backups.restore
	s.backups.state.Unlock()
	if !strings.Contains(said, "was not restored, and the earlier contents are back") {
		t.Errorf("the restore note: %q", said)
	}
}

func TestRestoreStartsAServerThatHadExited(t *testing.T) {
	s := testServer(t)
	real := s.command
	s.command = func() *exec.Cmd { return exec.Command("sh", "-c", "exit 1") }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.supervise(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	until(t, "the phase failed", func() bool { return phase(s) == "failed" })

	snap := "20261211T140500Z-uploaded.tar.gz"
	snapshotOf(t, filepath.Join(s.backups.dir, snap), file("world/level.dat", "a good world"))
	s.command = real
	if err := s.requestRestore(snap); err != nil {
		t.Fatal(err)
	}
	until(t, "the server to be running", func() bool { return phase(s) == "running" })
	if got := read(t, s.serverDir, "world/level.dat"); got != "a good world" {
		t.Errorf("the world is %q", got)
	}
}
