package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Geyser lets Bedrock players (phones, tablets, Windows, consoles) join this
// Java server, and Floodgate lets them in without a Java account. Both from
// https://download.geysermc.org/v2/projects/<geyser|floodgate>/versions/latest/builds/latest:
// to move on, change a jar's name, url and SHA-256 together. Geyser 2.12.2
// and Floodgate 2.2.5 both run on Minecraft 26.3.
var (
	geyserJar = pinned{
		name:   "geyser-2.12.2-1338.jar",
		url:    "https://download.geysermc.org/v2/projects/geyser/versions/2.12.2/builds/1338/downloads/spigot",
		sha256: "d9fc8d9a4af0e06727bead3e86cead1c4f9375e5ddfa022008e1bce2e0a55b5b",
	}
	floodgateJar = pinned{
		name:   "floodgate-2.2.5-141.jar",
		url:    "https://download.geysermc.org/v2/projects/floodgate/versions/2.2.5/builds/141/downloads/spigot",
		sha256: "21570aff9ce17d6983928e8552777760e1ede5050026b04c686b0ae112e6fd7e",
	}
)

// The UDP port Bedrock players connect to over RakNet: the game's own port
// number, which the zone already claims as UDP for the query protocol. The
// query protocol is turned off while Bedrock is on, as both cannot listen
// there.
const bedrockPort = 25565

// NetherNet, Bedrock's newer transport, listens here, on this machine only
// until a zone claims the port as TCP and UDP. Its signaling runs on the same
// number over TCP, here too, so Geyser never registers the server with an
// outside signaling service.
const netherNetPort = 19133

// bedrock is the Bedrock settings, read from the environment.
type bedrock struct {
	on      bool
	runtime string // where the checked jars are kept, beside Paper's
}

func readBedrock(runtimeDir string) bedrock {
	return bedrock{on: os.Getenv("BEDROCK") == "true", runtime: runtimeDir}
}

func (b bedrock) jars() []pinned { return []pinned{geyserJar, floodgateJar} }

// fetch downloads both plugins beside Paper's jar, checked like it, when
// Bedrock is on.
func (b bedrock) fetch() error {
	if !b.on {
		return nil
	}
	for _, j := range b.jars() {
		if err := fetch(j, filepath.Join(b.runtime, j.name)); err != nil {
			return err
		}
	}
	return nil
}

// apply brings plugins/ to what the setting says before Paper starts: both
// jars there when on, neither when off. Every plugins/geyser-*.jar and
// plugins/floodgate-*.jar is this process's own. The plugins' folders, with
// Floodgate's key, stay either way.
func (b bedrock) apply(serverDir string) error {
	plugins := filepath.Join(serverDir, "plugins")
	for _, j := range b.jars() {
		prefix, _, _ := strings.Cut(j.name, "-")
		want := filepath.Join(plugins, j.name)
		old, _ := filepath.Glob(filepath.Join(plugins, prefix+"-*.jar"))
		for _, p := range old {
			if b.on && p == want {
				continue
			}
			if err := os.Remove(p); err != nil {
				return err
			}
		}
		if !b.on {
			continue
		}
		if sum, err := fileSHA256(want); err != nil || sum != j.sha256 {
			if err := os.MkdirAll(plugins, 0o755); err != nil {
				return err
			}
			if err := copyChecked(filepath.Join(b.runtime, j.name), want, j.sha256); err != nil {
				return fmt.Errorf("the Bedrock plugin %s: %w", j.name, err)
			}
		}
	}
	return nil
}

// env is Geyser's settings, as the environment variables it reads over its
// own file (GEYSER_ and the setting's path), so its file is never edited.
func (b bedrock) env() []string {
	if !b.on {
		return nil
	}
	return []string{
		fmt.Sprintf("GEYSER_BEDROCK_PORT=%d", bedrockPort),
		"GEYSER_BEDROCK_TRANSPORT=both",
		fmt.Sprintf("GEYSER_BEDROCK_WEBRTC_PORT=%d", netherNetPort),
		"GEYSER_BEDROCK_SIGNALING_MODE=builtin",
		"GEYSER_JAVA_AUTH_TYPE=floodgate",
		"GEYSER_MOTD_PASSTHROUGH_MOTD=true",
		"GEYSER_MOTD_PASSTHROUGH_PLAYER_COUNTS=true",
	}
}

// javaFlags are the JVM's: built-in signaling's TCP port, which Geyser reads
// only as a system property.
func (b bedrock) javaFlags() []string {
	if !b.on {
		return nil
	}
	return []string{fmt.Sprintf("-DgeyserSignalingPort=%d", netherNetPort)}
}
