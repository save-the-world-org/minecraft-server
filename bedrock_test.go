package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeBedrockJars makes both pins files of known content in runtime.
func fakeBedrockJars(t *testing.T, runtime string) {
	t.Helper()
	realG, realF := geyserJar, floodgateJar
	t.Cleanup(func() { geyserJar, floodgateJar = realG, realF })
	for _, j := range []*pinned{&geyserJar, &floodgateJar} {
		body := []byte("jar " + j.name)
		sum := sha256.Sum256(body)
		*j = pinned{name: j.name, url: j.url, sha256: hex.EncodeToString(sum[:])}
		write(t, runtime, j.name, string(body))
	}
}

func TestBedrockPins(t *testing.T) {
	for _, j := range []pinned{geyserJar, floodgateJar} {
		if !strings.HasPrefix(j.url, "https://download.geysermc.org/v2/projects/") || len(j.sha256) != 64 {
			t.Errorf("%s: %s", j.name, j.url)
		}
	}
}

func TestBedrockApply(t *testing.T) {
	runtime, server := t.TempDir(), t.TempDir()
	fakeBedrockJars(t, runtime)
	write(t, server, "plugins/geyser-2.0.0-1.jar", "an older pin")
	write(t, server, "plugins/floodgate/key.pem", "kept")

	on := bedrock{on: true, runtime: runtime}
	if err := on.apply(server); err != nil {
		t.Fatal(err)
	}
	got, _ := filepath.Glob(filepath.Join(server, "plugins", "*.jar"))
	if len(got) != 2 || !slices.Contains(got, filepath.Join(server, "plugins", geyserJar.name)) || !slices.Contains(got, filepath.Join(server, "plugins", floodgateJar.name)) {
		t.Errorf("on, plugins/ holds %v", got)
	}
	env := strings.Join(on.env(), " ")
	for _, want := range []string{"GEYSER_BEDROCK_PORT=25565", "GEYSER_BEDROCK_TRANSPORT=both", "GEYSER_JAVA_AUTH_TYPE=floodgate", "GEYSER_BEDROCK_SIGNALING_MODE=builtin"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s: %s", want, env)
		}
	}
	if f := on.javaFlags(); len(f) != 1 || f[0] != "-DgeyserSignalingPort=19133" {
		t.Errorf("java flags: %v", f)
	}

	off := bedrock{runtime: runtime}
	if err := off.apply(server); err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.Glob(filepath.Join(server, "plugins", "*.jar")); len(got) != 0 {
		t.Errorf("off, plugins/ still holds %v", got)
	}
	if _, err := os.Stat(filepath.Join(server, "plugins", "floodgate", "key.pem")); err != nil {
		t.Error("turning Bedrock off removed Floodgate's key")
	}
	if off.env() != nil || off.javaFlags() != nil {
		t.Error("off still sets Geyser's settings")
	}
}

func TestQueryIsOffWhileBedrockIsOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.properties")
	if err := writeProps(path, false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Dir(path), "server.properties"); !strings.Contains(got, "enable-query=false\n") || strings.Contains(got, "enable-query=true") {
		t.Errorf("with Bedrock on:\n%s", got)
	}
	writeProps(path, true)
	if got := read(t, filepath.Dir(path), "server.properties"); !strings.Contains(got, "enable-query=true\n") || strings.Count(got, "enable-query") != 1 {
		t.Errorf("with Bedrock off:\n%s", got)
	}
}

func TestBedrockNamesAreNames(t *testing.T) {
	if !playerName.MatchString(".guerilla_1") || playerName.MatchString("..x") || playerName.MatchString(".a b") {
		t.Error("a Floodgate name with its dot")
	}
	g := newGuests(filepath.Join(t.TempDir(), "g.json"))
	g.setMode("adventure", nil)
	if got := g.saw("[10:00:00 INFO]: .Steve joined the game", nil); len(got) != 1 || got[0] != "gamemode adventure .Steve" {
		t.Errorf("a Bedrock player joined: %v", got)
	}
}
