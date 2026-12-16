package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
)

// A Minecraft name: 1 to 16 letters, digits and underscores, after the dot
// Floodgate puts before a Bedrock player's name. Anything else is dropped,
// so a name can never carry a second console command.
var playerName = regexp.MustCompile(`^\.?[A-Za-z0-9_]{1,16}$`)

// names reads a comma-separated list of Minecraft names from an environment
// variable's value, in order, without repeats or names that cannot be one.
func names(v string) []string {
	var out []string
	for _, n := range strings.Split(v, ",") {
		n = strings.TrimSpace(n)
		if playerName.MatchString(n) && !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, n) }) {
			out = append(out, n)
		}
	}
	return out
}

// listedNames reads the names in a whitelist.json; none when it is missing
// or cannot be read.
func listedNames(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var entries []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if playerName.MatchString(e.Name) {
			out = append(out, e.Name)
		}
	}
	return out
}

// playerCommands are the console commands that bring the server's allow list
// to allow and make each of ops an operator, once the server is up. With
// manage false (ALLOW_PLAYERS unset) the allow list is left as it is. The
// server itself looks each name up with Mojang, so a name nobody holds is
// refused there, and nobody is removed from the operators here.
func playerCommands(manage bool, allow, listed, ops []string) []string {
	var out []string
	if manage {
		for _, n := range listed {
			if !slices.ContainsFunc(allow, func(a string) bool { return strings.EqualFold(a, n) }) {
				out = append(out, "whitelist remove "+n)
			}
		}
		for _, n := range allow {
			if !slices.ContainsFunc(listed, func(l string) bool { return strings.EqualFold(l, n) }) {
				out = append(out, "whitelist add "+n)
			}
		}
	}
	for _, n := range ops {
		out = append(out, "op "+n)
	}
	return out
}

// setProxyProtocol makes Paper's global configuration read, or not read, the
// PROXY protocol on the game port: proxies.proxy-protocol in
// config/paper-global.yml. With it on, the game port takes a connection only
// with the header a proxy sends first, which carries the player's own
// address. A file Paper has not written yet gets that one setting, and Paper
// fills in the rest; every other line of an existing file is kept.
func setProxyProtocol(path string, on bool) error {
	want := fmt.Sprintf("  proxy-protocol: %t", on)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if !on {
			return nil
		}
		if err := os.MkdirAll(dirOf(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("proxies:\n"+want+"\n"), 0o644)
	}
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	section := -1
	for i, line := range lines {
		switch {
		case line == "proxies:":
			section = i
		case section >= 0 && strings.HasPrefix(line, "  proxy-protocol:"):
			lines[i] = want
			return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		case section >= 0 && i > section && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#"):
			// The section ended without the setting: put it first in it.
			lines = slices.Insert(lines, section+1, want)
			return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		}
	}
	if section >= 0 {
		lines = slices.Insert(lines, section+1, want)
	} else {
		lines = append(lines, "proxies:", want)
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

func dirOf(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i]
	}
	return "."
}

// proxyHeader is the PROXY protocol line, version 1, that this process sends
// before a websocket player's bytes when the game port expects it: the
// player's address as the edge gave it (X-Forwarded-For), or the
// connection's own. UNKNOWN when neither reads as an address. The source
// port is 1, never 0: the player's own is not known behind the edge, and
// Paper's reader refuses a port of 0.
func proxyHeader(r *http.Request) string {
	src := ""
	if r != nil {
		src, _, _ = strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
		src = strings.TrimSpace(src)
		if src == "" {
			src, _, _ = net.SplitHostPort(r.RemoteAddr)
		}
	}
	ip := net.ParseIP(src)
	switch {
	case ip == nil:
		return "PROXY UNKNOWN\r\n"
	case ip.To4() != nil:
		return fmt.Sprintf("PROXY TCP4 %s 127.0.0.1 1 25565\r\n", ip.To4())
	default:
		return fmt.Sprintf("PROXY TCP6 %s ::1 1 25565\r\n", ip)
	}
}
