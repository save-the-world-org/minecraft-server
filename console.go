package main

import (
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

// errNoServer is what a command gets when no Paper process is there to take it.
var errNoServer = errors.New("the server is not running")

// console is Paper's standard input, shared by the supervisor, the admin page
// and the backups: one line at a time, and an error when no server runs.
type console struct {
	mu   sync.Mutex
	w    io.Writer
	echo func(line string) // told each line sent, when set
}

// attach makes w the running server's input; detach when it has exited.
func (c *console) attach(w io.Writer) {
	c.mu.Lock()
	c.w = w
	c.mu.Unlock()
}

func (c *console) detach() {
	c.mu.Lock()
	c.w = nil
	c.mu.Unlock()
}

// send writes one console command. A carriage return or line feed in it is
// dropped, so one call is never two commands.
func (c *console) send(line string) error {
	line = oneLine(line)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.w == nil {
		return errNoServer
	}
	if c.echo != nil {
		c.echo("> " + line)
	}
	_, err := io.WriteString(c.w, line+"\n")
	return err
}

// sendQuiet writes one console command without showing it in the log: the
// server's own questions, such as the stats' tps.
func (c *console) sendQuiet(line string) error {
	line = oneLine(line)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.w == nil {
		return errNoServer
	}
	_, err := io.WriteString(c.w, line+"\n")
	return err
}

func oneLine(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// logLines keeps the newest lines of Paper's log in memory, for the admin
// page, and hands each new line to whoever is waiting for one.
type logLines struct {
	mu    sync.Mutex
	keep  int
	lines []string
	subs  map[chan string]struct{}
}

func newLogLines(keep int) *logLines {
	return &logLines{keep: keep, subs: map[chan string]struct{}{}}
}

func (l *logLines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if over := len(l.lines) - l.keep; over > 0 {
		l.lines = append(l.lines[:0], l.lines[over:]...)
	}
	for ch := range l.subs {
		select {
		case ch <- line:
		default: // a reader that fell behind misses the line; it has a timeout
		}
	}
}

// tail returns a copy of the kept lines, oldest first.
func (l *logLines) tail() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.lines...)
}

// subscribe returns a channel of the lines added from now on, and a function
// that ends it.
func (l *logLines) subscribe() (<-chan string, func()) {
	ch := make(chan string, 256)
	l.mu.Lock()
	l.subs[ch] = struct{}{}
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, ch)
		l.mu.Unlock()
	}
}

// waitFor reads lines from a subscription until match says yes, and reports
// false when that takes longer than timeout.
func waitFor(lines <-chan string, match func(string) bool, timeout time.Duration) bool {
	limit := time.NewTimer(timeout)
	defer limit.Stop()
	for {
		select {
		case line := <-lines:
			if match(line) {
				return true
			}
		case <-limit.C:
			return false
		}
	}
}
