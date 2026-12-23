package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHeapMB(t *testing.T) {
	for limit, want := range map[string]int{
		"":           1024,
		"junk":       1024,
		"3221225472": 2150, // 3 GiB
		"268435456":  256,  // 256 MiB: never below 256
	} {
		if got := heapMB(limit); got != want {
			t.Errorf("heapMB(%q) = %d, want %d", limit, got, want)
		}
	}
}

func TestFetchChecksTheChecksum(t *testing.T) {
	body := []byte("a server jar")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	dir := t.TempDir()

	good := filepath.Join(dir, "good.jar")
	if err := fetch(pinned{name: "good", url: srv.URL, sha256: hex.EncodeToString(sum[:])}, good); err != nil {
		t.Fatalf("a matching download: %v", err)
	}
	if got, _ := os.ReadFile(good); !bytes.Equal(got, body) {
		t.Fatalf("the file holds %q", got)
	}

	bad := filepath.Join(dir, "bad.jar")
	err := fetch(pinned{name: "bad", url: srv.URL, sha256: strings.Repeat("0", 64)}, bad)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("a download with the wrong checksum: %v", err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatal("a download with the wrong checksum was kept")
	}
}

func tarGz(t *testing.T, entries ...tar.Header) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		content := []byte("x")
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(content))
		}
		h.Mode = 0o755
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write(content)
		}
	}
	tw.Close()
	gz.Close()
	path := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestUntarAndFindJava(t *testing.T) {
	archive := tarGz(t,
		tar.Header{Name: "jdk/", Typeflag: tar.TypeDir},
		tar.Header{Name: "jdk/bin/java", Typeflag: tar.TypeReg},
	)
	dest := filepath.Join(t.TempDir(), "jre")
	if err := untar(archive, dest); err != nil {
		t.Fatal(err)
	}
	java, err := findJava(dest)
	if err != nil || !strings.HasSuffix(java, filepath.Join("jdk", "bin", "java")) {
		t.Fatalf("findJava = %q, %v", java, err)
	}
}

func TestUntarRefusesToLeaveItsFolder(t *testing.T) {
	for name, h := range map[string]tar.Header{
		"a file above":  {Name: "../escaped", Typeflag: tar.TypeReg},
		"a link above":  {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"},
		"a rooted link": {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
	} {
		if err := untar(tarGz(t, h), filepath.Join(t.TempDir(), "out")); err == nil {
			t.Errorf("%s was unpacked", name)
		}
	}
}

func TestWriteProps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.properties")
	if err := writeProps(path, true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if !strings.Contains(string(got), "server-ip=\n") || !strings.Contains(string(got), "server-port=25565\n") {
		t.Fatalf("a new file should listen on every address, port 25565:\n%s", got)
	}
	// A world made by an earlier version: loopback only, with a line of the server's own.
	os.WriteFile(path, []byte("difficulty=hard\nserver-ip=127.0.0.1\nserver-port=25565\nenable-query=false\n"), 0o644)
	if err := writeProps(path, true); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	if strings.Contains(string(got), "127.0.0.1") || strings.Contains(string(got), "enable-query=false") {
		t.Fatalf("server-ip=127.0.0.1 and enable-query=false should be gone:\n%s", got)
	}
	for _, want := range []string{"difficulty=hard\n", "server-ip=\n", "server-port=25565\n", "enable-query=true\n", "query.port=25565\n"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestNames(t *testing.T) {
	got := names(" Ada, bob_2 ,ada,bad name,stop\nop x,, ")
	if strings.Join(got, "|") != "Ada|bob_2" {
		t.Fatalf("names: %v", got)
	}
}

func TestPlayerCommands(t *testing.T) {
	got := playerCommands(true, []string{"Ada", "Bob"}, []string{"ada", "Eve"}, []string{"Ada"})
	if strings.Join(got, "|") != "whitelist remove Eve|whitelist add Bob|op Ada" {
		t.Fatalf("commands: %v", got)
	}
	if got := playerCommands(false, nil, []string{"Eve"}, nil); len(got) != 0 {
		t.Fatalf("ALLOW_PLAYERS unset should leave the list alone: %v", got)
	}
	if got := playerCommands(true, nil, []string{"Eve"}, nil); strings.Join(got, "|") != "whitelist remove Eve" {
		t.Fatalf("set and empty should allow nobody: %v", got)
	}
}

func TestSetProxyProtocol(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "paper-global.yml")
	if err := setProxyProtocol(path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("off, with no file, should write nothing")
	}
	if err := setProxyProtocol(path, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "proxies:\n  proxy-protocol: true\n" {
		t.Fatalf("a new file:\n%s", got)
	}
	for in, want := range map[string]string{
		"a: 1\nproxies:\n  bungee-cord:\n    online-mode: true\n  proxy-protocol: false\n  velocity:\n    enabled: false\nz: 2\n": "a: 1\nproxies:\n  bungee-cord:\n    online-mode: true\n  proxy-protocol: true\n  velocity:\n    enabled: false\nz: 2\n",
		"a: 1\nproxies:\n  velocity:\n    enabled: false\nz: 2\n":                                                                 "a: 1\nproxies:\n  proxy-protocol: true\n  velocity:\n    enabled: false\nz: 2\n",
		"a: 1\n": "a: 1\nproxies:\n  proxy-protocol: true\n",
	} {
		os.WriteFile(path, []byte(in), 0o644)
		if err := setProxyProtocol(path, true); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Fatalf("from\n%s\ngot\n%s\nwant\n%s", in, got, want)
		}
	}
}

func TestProxyHeader(t *testing.T) {
	r := httptest.NewRequest("GET", "/ws", nil)
	r.RemoteAddr = "10.0.0.9:4000"
	if got := proxyHeader(r); got != "PROXY TCP4 10.0.0.9 127.0.0.1 1 25565\r\n" {
		t.Fatalf("from the connection: %q", got)
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	if got := proxyHeader(r); got != "PROXY TCP4 203.0.113.7 127.0.0.1 1 25565\r\n" {
		t.Fatalf("from the edge: %q", got)
	}
	r.Header.Set("X-Forwarded-For", "2001:db8::1")
	if got := proxyHeader(r); got != "PROXY TCP6 2001:db8::1 ::1 1 25565\r\n" {
		t.Fatalf("an IPv6 player: %q", got)
	}
	if got := proxyHeader(nil); got != "PROXY UNKNOWN\r\n" {
		t.Fatalf("no request: %q", got)
	}
}

func TestDataDirIsAbsolute(t *testing.T) {
	// Paper runs in a folder of its own, so a relative DATA_DIR, as make run
	// gives, must not stay relative.
	t.Chdir(t.TempDir())
	got := dataDir("./data")
	if !filepath.IsAbs(got) || filepath.Base(got) != "data" {
		t.Fatalf("dataDir(./data) = %q", got)
	}
	if _, err := os.Stat(filepath.Join("data")); err != nil {
		t.Fatalf("the folder was not made here: %v", err)
	}
}

func TestWorldNameIsTheMotd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.properties")
	t.Setenv("WORLD_NAME", "  Crème   Island\nlevel-seed=1  ")
	if err := writeProps(path, true); err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Dir(path), "server.properties")
	if strings.Count(got, "motd=") != 1 || strings.Contains(got, "\nlevel-seed") || !strings.Contains(got, `motd=Cr\u00e8me Island level-seed=1`+"\n") {
		t.Fatalf("WORLD_NAME should be the one motd, escaped, on one line:\n%s", got)
	}
	if title := motd(path); title != "Crème Island level-seed=1" {
		t.Errorf("the control room's title is %q", title)
	}
	// A person's own motd is replaced while WORLD_NAME is set, and kept once it is not.
	os.WriteFile(path, []byte("motd=Theirs\ndifficulty=hard\n"), 0o644)
	writeProps(path, true)
	if got := read(t, filepath.Dir(path), "server.properties"); strings.Contains(got, "Theirs") || !strings.Contains(got, "difficulty=hard") {
		t.Errorf("with WORLD_NAME set:\n%s", got)
	}
	t.Setenv("WORLD_NAME", "")
	os.WriteFile(path, []byte("motd=Theirs\n"), 0o644)
	writeProps(path, true)
	if title := motd(path); title != "Theirs" {
		t.Errorf("without WORLD_NAME the motd is a person's: %q", title)
	}
}
