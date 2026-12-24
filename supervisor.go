package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// server is the whole of it: the Paper process and what stands around it.
type server struct {
	st        *status
	serverDir string
	console   *console
	logs      *logLines
	backups   *backups
	webMap    webMap
	bedrock   bedrock
	guests    *guests
	stats     *stats
	mapDrawn  *mapProgress
	welcomes  *welcomes
	showcase  *studio // the showcase site's jobs, done by the factory

	command     func() *exec.Cmd // the Paper process to start; a test puts its own here
	restores    chan string      // a snapshot's name, for the supervisor to restore
	stopWait    time.Duration    // how long Paper gets to stop before it is killed
	saveWait    time.Duration    // how long Paper gets to say the world is saved
	welcomeWait time.Duration    // from a join to its welcome

	// A Paper that exits by itself is started again: at most maxStarts
	// starts within startWindow, the first after restartWait and each
	// further one after twice the wait before it.
	maxStarts   int
	startWindow time.Duration
	restartWait time.Duration
	starts      []time.Time // when Paper was started, the newest last; the supervisor's own
}

func newServer(st *status, every time.Duration, keep int) *server {
	logs := newLogLines(200)
	return &server{
		st:        st,
		serverDir: filepath.Join(st.DataDir, "server"),
		console:   &console{echo: logs.add},
		logs:      logs,
		backups:   newBackups(st.DataDir, every, keep),
		guests:    newGuests(filepath.Join(st.DataDir, "guests.json")),
		stats:     newStats(filepath.Join(st.DataDir, "stats.json")),
		mapDrawn:  newMapProgress(),
		welcomes:  newWelcomes(filepath.Join(st.DataDir, "welcome.json")),
		showcase:  newStudio(filepath.Join(st.DataDir, "showcase.json"), "build", "publish"),
		restores:  make(chan string),
		// Paper saves the world on stop. Kubernetes gives a pod 30 seconds.
		stopWait:    25 * time.Second,
		saveWait:    60 * time.Second,
		welcomeWait: 3 * time.Second,

		maxStarts:   5,
		startWindow: 10 * time.Minute,
		restartWait: 5 * time.Second,
	}
}

// What Paper 26.3 prints when "save-all flush" is done:
//
//	[14:05:00 INFO]: System chat: Saved the game
var savedLine = regexp.MustCompile(`^\[[0-9:]+ INFO\]: System chat: Saved the game$`)

// The colours Paper puts in its console lines.
var ansi = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// run fetches what the server needs and then keeps Paper running until ctx
// ends. It returns early when Paper cannot be started at all; the status
// page keeps serving either way, so the reason can be read.
func (s *server) run(ctx context.Context) {
	st := s.st
	began := time.Now()
	st.set("fetching", "the Java runtime")
	runtimeDir := filepath.Join(st.DataDir, "runtime")
	java, err := ensureJava(runtimeDir)
	if err != nil {
		st.set("failed", err.Error())
		return
	}
	st.mu.Lock()
	st.Java = java
	st.mu.Unlock()
	st.set("fetching", paperJar.name)
	jar := filepath.Join(runtimeDir, paperJar.name)
	if err := fetch(paperJar, jar); err != nil {
		st.set("failed", err.Error())
		return
	}
	if s.bedrock.on {
		st.set("fetching", "Geyser and Floodgate")
		if err := s.bedrock.fetch(); err != nil {
			st.set("failed", err.Error())
			return
		}
	}
	if s.webMap.on {
		st.set("fetching", bluemapJar.name)
		if err := s.webMap.fetch(); err != nil {
			st.set("failed", err.Error())
			return
		}
	}
	st.mu.Lock()
	st.FetchSecs = time.Since(began).Seconds()
	st.mu.Unlock()

	// Minecraft's End User License Agreement is the operator's to accept:
	// https://aka.ms/MinecraftEULA. Nothing starts until EULA=true says so.
	if os.Getenv("EULA") != "true" {
		st.set("waiting", "set the environment variable EULA=true to accept Minecraft's EULA (https://aka.ms/MinecraftEULA)")
		return
	}
	// A restore that a restart cut short is undone: the world is the one
	// from before it.
	if err := putBack(s.serverDir, s.backups.aside); err != nil {
		st.set("failed", "undoing a restore that did not finish: "+err.Error())
		return
	}
	s.backups.clean()

	heap := strconv.Itoa(st.HeapMB) + "M"
	s.command = func() *exec.Cmd {
		args := append([]string{"-Xms" + heap, "-Xmx" + heap, "-XX:+UseG1GC", "-Djava.io.tmpdir=" + os.TempDir()}, s.bedrock.javaFlags()...)
		cmd := exec.Command(java, append(args, "-jar", jar, "--nogui")...)
		if env := s.bedrock.env(); env != nil {
			cmd.Env = append(os.Environ(), env...)
		}
		return cmd
	}
	go s.schedule(ctx)
	go s.sample(ctx)
	s.supervise(ctx)
}

// child is one run of the Paper process.
type child struct {
	cmd    *exec.Cmd
	exited chan struct{} // closed when the process is gone
	err    error         // how it ended, once exited is closed
}

// supervise starts Paper and waits: for it to exit, for ctx to end, which
// stops it cleanly, or for a restore, which stops it, changes the world and
// starts it again. A Paper that exits by itself, a crash or its own watchdog
// stopping it, is started again after a short wait. After maxStarts starts
// within startWindow the supervisor gives up, and the server stays down
// until a restore. A stop this process asked for is not a crash: it is
// waited for where it was asked, and never comes by here.
func (s *server) supervise(ctx context.Context) {
	c := s.startChild()
	var again <-chan time.Time // when to start Paper again after it exited
	for {
		var exited <-chan struct{}
		if c != nil {
			exited = c.exited
		}
		select {
		case <-exited:
			why := fmt.Sprintf("the server exited: %v", c.err)
			c = nil
			if wait, ok := s.restartIn(time.Now()); ok {
				s.st.set("restarting", fmt.Sprintf("%s; starting it again in %s", why, wait.Round(time.Millisecond)))
				again = time.After(wait)
			} else {
				s.st.set("failed", fmt.Sprintf("gave up after %d starts in %s: %s", s.maxStarts, s.startWindow, why))
			}
		case <-again:
			again = nil
			if c = s.startChild(); c != nil {
				s.st.restarted(time.Now())
			}
		case <-ctx.Done():
			if c != nil {
				s.st.set("stopping", "saving the world")
				s.st.set("stopped", s.stopChild(c))
			} else if again != nil {
				s.st.set("stopped", "")
			}
			return
		case name := <-s.restores:
			phase, detail := s.st.get()
			s.st.set("restoring", name)
			if stopped := s.restore(c, name); stopped {
				// A start a person asked for: the count begins again.
				again, s.starts = nil, nil
				c = s.startChild()
			} else {
				s.st.set(phase, detail)
			}
		}
	}
}

// restartIn says how long to wait before starting a Paper that exited by
// itself, and false when it has been started maxStarts times within
// startWindow already.
func (s *server) restartIn(now time.Time) (time.Duration, bool) {
	recent := 0
	for _, at := range s.starts {
		if now.Sub(at) < s.startWindow {
			recent++
		}
	}
	if recent >= s.maxStarts {
		return 0, false
	}
	return s.restartWait << max(recent-1, 0), true
}

// startChild writes what this process owns in the server directory and
// starts Paper there. It returns nil, with the phase failed, when it cannot.
func (s *server) startChild() *child {
	s.starts = append(s.starts[max(len(s.starts)-s.maxStarts, 0):], time.Now())
	c, err := s.start()
	if err != nil {
		s.st.set("failed", err.Error())
		return nil
	}
	return c
}

func (s *server) start() (*child, error) {
	if err := os.MkdirAll(s.serverDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.serverDir, "eula.txt"), []byte("eula=true\n"), 0o644); err != nil {
		return nil, err
	}
	if err := writeProps(filepath.Join(s.serverDir, "server.properties"), !s.bedrock.on); err != nil {
		return nil, err
	}
	if err := setProxyProtocol(filepath.Join(s.serverDir, "config", "paper-global.yml"), proxyProtocol()); err != nil {
		return nil, err
	}
	if err := s.webMap.apply(s.serverDir); err != nil {
		return nil, err
	}
	if err := s.bedrock.apply(s.serverDir); err != nil {
		return nil, err
	}
	cmd := s.command()
	cmd.Dir = s.serverDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	booted := time.Now()
	s.st.set("starting", "Paper")
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s.console.attach(stdin)
	c := &child{cmd: cmd, exited: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			fmt.Println(line)
			line = ansi.ReplaceAllString(line, "")
			quiet := s.stats.read(line)
			if s.mapDrawn.read(line) {
				quiet = true
			}
			if !quiet {
				s.logs.add(line)
			}
			// A player coming or going may change the world: the next
			// scheduled snapshot is needed.
			if cameOrWent.MatchString(line) {
				s.backups.markPlayed()
			}
			// A player with a welcome waiting gets it.
			if v := s.welcomes.saw(line, time.Now()); v != nil {
				go s.show(v)
			}
			// A guest who joins is put in the mode the admin page set.
			for _, c := range s.guests.saw(line, listedNames(filepath.Join(s.serverDir, "ops.json"))) {
				s.console.send(c)
			}
			if strings.Contains(line, "Done (") && strings.Contains(line, "For help") && s.st.setIf("starting", "running", "") {
				s.st.mu.Lock()
				s.st.BootSecs = time.Since(booted).Seconds()
				s.st.mu.Unlock()
				// The allow list and the operators, as the environment says.
				allow, manage := os.LookupEnv("ALLOW_PLAYERS")
				for _, line := range playerCommands(manage, names(allow), listedNames(filepath.Join(s.serverDir, "whitelist.json")), names(os.Getenv("OP_PLAYERS"))) {
					s.console.send(line)
				}
			}
		}
		s.console.detach()
		s.guests.nobody()
		s.stats.gone()
		s.mapDrawn.gone()
		c.err = cmd.Wait()
		close(c.exited)
	}()
	return c, nil
}

// stopChild tells Paper to stop, which saves the world, and kills it when
// that takes longer than stopWait. It returns a note for the status page.
func (s *server) stopChild(c *child) string {
	s.console.send("stop")
	select {
	case <-c.exited:
		return ""
	case <-time.After(s.stopWait):
		c.cmd.Process.Kill()
		<-c.exited
		return fmt.Sprintf("killed after %.0f seconds", s.stopWait.Seconds())
	}
}

var errBusy = errors.New("a snapshot or a restore is under way: try again when it is done")

// notNow is a command, snapshot or restore asked for in a phase that cannot
// take it.
type notNow struct{ phase string }

func (e *notNow) Error() string {
	return fmt.Sprintf("the server is %s: try again when it is running", e.phase)
}

// snapshotStart gets ready to take a snapshot now, or says why not. The
// function it returns takes it, and reports how in the backups' note.
func (s *server) snapshotStart() (func() (string, error), error) {
	b := s.backups
	if !b.mu.TryLock() {
		return nil, errBusy
	}
	var quiesce func() (func(), error)
	switch phase, _ := s.st.get(); phase {
	case "running":
		quiesce = s.quiesce
	case "failed", "stopped", "waiting":
		if _, err := os.Stat(s.serverDir); err != nil {
			b.mu.Unlock()
			return nil, errors.New("there is no server directory yet")
		}
	default:
		b.mu.Unlock()
		return nil, &notNow{phase}
	}
	b.setBusy("a snapshot is being taken")
	return func() (string, error) {
		defer b.mu.Unlock()
		defer b.setBusy("")
		name, err := b.take("", quiesce, "")
		var skipped errNoRoom
		switch {
		case errors.As(err, &skipped):
			b.setNote("snapshot skipped: %v", err)
		case err != nil:
			b.setNote("snapshot failed: %v", err)
		default:
			b.setNote("snapshot taken")
		}
		return name, err
	}, nil
}

// quiesce makes the running Paper write the whole world to disk and leave it
// alone: save-off, then save-all flush, then the log line that says the save
// is done. What it returns turns saving on again, and is to be called
// whatever happened.
func (s *server) quiesce() (func(), error) {
	lines, cancel := s.logs.subscribe()
	defer cancel()
	if err := s.console.send("save-off"); err != nil {
		return nil, err
	}
	release := func() { s.console.send("save-on") }
	if err := s.console.send("save-all flush"); err != nil {
		return release, err
	}
	if !waitFor(lines, savedLine.MatchString, s.saveWait) {
		return release, fmt.Errorf("Paper did not say the world was saved within %.0f seconds", s.saveWait.Seconds())
	}
	return release, nil
}

// schedule takes a snapshot of the running server whenever the newest one is
// older than the schedule (BACKUP_EVERY, or what the admin page set), unless
// nobody has played since it: an idle world needs no second copy, and every
// snapshot is copied again by Infrared's copies of the volume.
func (s *server) schedule(ctx context.Context) {
	b := s.backups
	for {
		tick := time.Minute
		if every, _ := b.settings(); every > 0 {
			tick = min(max(every/10, time.Second), time.Minute)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(tick):
		}
		if phase, _ := s.st.get(); phase != "running" || !b.due(b.now()) {
			continue
		}
		if _, _, online := s.guests.view(); b.idle(len(online) > 0) {
			b.state.Lock()
			b.lastTry = b.now()
			b.state.Unlock()
			b.setNote("no snapshot needed: nobody has played since the newest one")
			continue
		}
		take, err := s.snapshotStart()
		if err != nil {
			continue
		}
		b.state.Lock()
		b.lastTry = b.now()
		b.state.Unlock()
		take()
	}
}

// requestRestore hands a snapshot's name to the supervisor, which restores
// it. It returns once the supervisor has taken it, not when it is done.
func (s *server) requestRestore(ref string) error {
	name, ok := s.backups.find(ref)
	if !ok {
		return os.ErrNotExist
	}
	if phase, _ := s.st.get(); phase != "running" && phase != "failed" && phase != "restarting" {
		return &notNow{phase}
	}
	select {
	case s.restores <- name:
		return nil
	case <-time.After(2 * time.Second):
		phase, _ := s.st.get()
		return &notNow{phase}
	}
}

// restore puts the snapshot called name in place of the world: it stops
// Paper, takes a snapshot of the current state, sets the current contents
// aside and extracts the snapshot. It reports whether Paper was stopped, and
// so is to be started again; how it went is in the backups' restore note.
func (s *server) restore(c *child, name string) (stopped bool) {
	b := s.backups
	b.mu.Lock() // waits for a snapshot under way
	defer b.mu.Unlock()
	b.setBusy("restoring " + name)
	defer b.setBusy("")

	src, ok := b.path(name)
	if !ok {
		b.setRestore("%s was not restored: it is not there any more", name)
		return false
	}
	s.st.set("restoring", "checking "+name)
	if err := verifyArchive(src); err != nil {
		b.setRestore("%s was not restored: %v", name, err)
		return false
	}
	if c != nil {
		s.st.set("restoring", "stopping Paper")
		s.stopChild(c)
	}
	s.st.set("restoring", "taking a snapshot of the current state")
	without := ""
	var skipped errNoRoom
	if _, err := b.take(beforeRestore, nil, name); errors.As(err, &skipped) {
		without = fmt.Sprintf(", without a snapshot of the state before it (%v)", err)
	} else if err != nil {
		b.setRestore("%s was not restored: the snapshot of the current state failed: %v", name, err)
		return true
	}
	s.st.set("restoring", "extracting "+name)
	if err := restoreInto(s.serverDir, b.aside, src); err != nil {
		b.setRestore("%s was not restored, and the earlier contents are back: %v", name, err)
		return true
	}
	// Another world: what BlueMap drew of the old one goes, and it draws
	// this one from nothing when Paper starts.
	if err := forgetMap(s.serverDir); err != nil {
		without += fmt.Sprintf(", but the old world's map could not be deleted (%v)", err)
	}
	b.setRestore("%s restored%s", name, without)
	b.markRestored(name)
	b.markPlayed() // another world: the next scheduled snapshot is needed
	return true
}
