package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// write makes the file dir/rel, and the folders above it, holding content.
func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(raw)
}

func exists(dir, rel string) bool {
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel)))
	return err == nil
}

// entry is one entry of an archive a test makes by hand.
type entry struct {
	hdr  tar.Header
	body string
}

func file(name, body string) entry {
	return entry{tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}, body}
}

// snapshotOf writes a .tar.gz of the entries to path.
func snapshotOf(t *testing.T, path string, entries ...entry) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&e.hdr); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// archiveNames lists what a .tar.gz holds.
func archiveNames(t *testing.T, path string) []string {
	t.Helper()
	var out []string
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		out = append(out, hdr.Name)
	}
	slices.Sort(out)
	return out
}

func TestArchiveRoundTripLeavesOutWhatPaperMakesAgain(t *testing.T) {
	src := t.TempDir()
	keep := map[string]string{
		"world/level.dat":            "the world",
		"world/region/r.0.0.mca":     strings.Repeat("chunk", 5000),
		"world/logs/kept.txt":        "a logs folder that is not at the top",
		"world_nether/level.dat":     "the nether",
		"whitelist.json":             `[{"name":"Ada"}]`,
		"ops.json":                   `[]`,
		"banned-players.json":        `[]`,
		"banned-ips.json":            `[]`,
		"server.properties":          "motd=hello\n",
		"config/paper-global.yml":    "a: 1\n",
		"plugins/thing.jar":          "a plugin",
		"plugins/thing/config.yml":   "b: 2\n",
		"plugins/empty-file":         "",
		"plugins/BlueMap/core.conf":  "accept-download: true\n",
		"world/bluemap/kept.txt":     "a bluemap folder that is not at the top",
		"world/data/.hidden-is-fine": "x",
	}
	drop := []string{
		"logs/latest.log", "cache/mojang.jar", "libraries/a/b.jar", "versions/26.3/server.jar",
		"plugins/.paper-remapped/thing.jar", "world/.paper-remapped/x",
		// What BlueMap 5.31 renders and downloads, which it makes again.
		"bluemap/web/maps/world/tiles/0/x0/z0.prbm", "bluemap/web/index.html", "bluemap/minecraft-client-26.3.jar",
	}
	for rel, content := range keep {
		write(t, src, rel, content)
	}
	for _, rel := range drop {
		write(t, src, rel, "not carried")
	}
	if err := os.Symlink("/etc", filepath.Join(src, "a-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "world", "empty-folder"), 0o755); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "20261211T140500Z.tar.gz")
	if err := archive(src, dest); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Dir(dest), filepath.Base(dest)+".partial") {
		t.Fatal("the .partial file is still there")
	}
	if err := verifyArchive(dest); err != nil {
		t.Fatalf("our own snapshot does not verify: %v", err)
	}
	for _, name := range archiveNames(t, dest) {
		for _, gone := range []string{"logs/", "cache/", "libraries/", "versions/", "bluemap/", "a-link"} {
			if strings.HasPrefix(name, gone) {
				t.Errorf("the snapshot carries %s", name)
			}
		}
		if strings.Contains(name, ".paper-remapped") {
			t.Errorf("the snapshot carries %s", name)
		}
	}

	out := t.TempDir()
	if err := extract(dest, out); err != nil {
		t.Fatal(err)
	}
	for rel, content := range keep {
		if got := read(t, out, rel); got != content {
			t.Errorf("%s came back as %.40q", rel, got)
		}
	}
	for _, rel := range append(drop, "a-link", "logs", "cache", "libraries", "versions", "bluemap") {
		if exists(out, rel) {
			t.Errorf("%s came back", rel)
		}
	}
	if !exists(out, "world/empty-folder") {
		t.Error("an empty folder did not come back")
	}
}

func TestHostileArchivesAreRefused(t *testing.T) {
	link := func(name, to string, kind byte) entry {
		return entry{hdr: tar.Header{Name: name, Typeflag: kind, Linkname: to, Mode: 0o644}}
	}
	cases := map[string][]entry{
		"an absolute path":         {file("/tmp/minecraft-test-escape", "x")},
		"a path above":             {file("../escaped", "x")},
		"a path above, further in": {file("world/../../escaped", "x")},
		"a folder above":           {{hdr: tar.Header{Name: "../folder/", Typeflag: tar.TypeDir, Mode: 0o755}}},
		"a symbolic link":          {link("world", "/etc", tar.TypeSymlink)},
		"a link inside":            {link("world/link", "level.dat", tar.TypeSymlink)},
		"a hard link":              {file("a", "x"), link("b", "a", tar.TypeLink)},
		"a character device":       {{hdr: tar.Header{Name: "dev", Typeflag: tar.TypeChar, Mode: 0o644}}},
		"a block device":           {{hdr: tar.Header{Name: "dev", Typeflag: tar.TypeBlock, Mode: 0o644}}},
		"a pipe":                   {{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}}},
	}
	for name, entries := range cases {
		parent := t.TempDir()
		dest := filepath.Join(parent, "server")
		os.MkdirAll(dest, 0o755)
		path := snapshotOf(t, filepath.Join(t.TempDir(), "a.tar.gz"), entries...)
		if err := verifyArchive(path); err == nil {
			t.Errorf("%s: verified", name)
		}
		if err := extract(path, dest); err == nil {
			t.Errorf("%s: extracted", name)
		}
		if exists(parent, "escaped") || exists(parent, "folder") || exists("/tmp", "minecraft-test-escape") {
			t.Errorf("%s: something was written outside the server directory", name)
		}
		for _, e := range entries {
			if e.hdr.Typeflag != tar.TypeReg && exists(dest, e.hdr.Name) {
				t.Errorf("%s: %s was made", name, e.hdr.Name)
			}
		}
	}

	// Not gzip, gzip that is not tar, and an archive of nothing.
	dir := t.TempDir()
	write(t, dir, "plain", "hello")
	if err := verifyArchive(filepath.Join(dir, "plain")); err == nil {
		t.Error("a file that is not gzip verified")
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.Write([]byte(strings.Repeat("not a tar archive ", 200)))
	gz.Close()
	write(t, dir, "gz", buf.String())
	if err := verifyArchive(filepath.Join(dir, "gz")); err == nil {
		t.Error("gzip that is not tar verified")
	}
	if err := verifyArchive(snapshotOf(t, filepath.Join(dir, "empty.tar.gz"))); err == nil {
		t.Error("an empty archive verified")
	}

	// A link that is already in the server directory is not written through.
	parent := t.TempDir()
	dest, outside := filepath.Join(parent, "server"), filepath.Join(parent, "outside")
	os.MkdirAll(dest, 0o755)
	os.MkdirAll(outside, 0o755)
	if err := os.Symlink(outside, filepath.Join(dest, "logs")); err != nil {
		t.Fatal(err)
	}
	path := snapshotOf(t, filepath.Join(dir, "through.tar.gz"), file("logs/x", "x"))
	if err := extract(path, dest); err == nil || exists(outside, "x") {
		t.Errorf("a file was written through a link in the server directory: %v", err)
	}
}

// testBackups is a backups over a new data folder, with a clock that moves a
// minute on every look and plenty of free space.
func testBackups(t *testing.T, keep int) *backups {
	t.Helper()
	b := newBackups(t.TempDir(), time.Hour, keep)
	at := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	b.now = func() time.Time { at = at.Add(time.Minute); return at }
	b.free = func(string) (uint64, error) { return 1 << 40, nil }
	write(t, b.serverDir, "world/level.dat", "the world")
	return b
}

func snapshotNames(b *backups) string {
	var names []string
	for _, s := range b.list() {
		names = append(names, s.Name)
	}
	return strings.Join(names, " ")
}

func TestSnapshotsAreNamedByStampAndTheOldestGo(t *testing.T) {
	b := testBackups(t, 2)
	first, err := b.take("", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if first != "20261211T140100Z.tar.gz" || !snapshotName.MatchString(first) {
		t.Fatalf("the first snapshot is called %s", first)
	}
	for range 3 {
		if _, err := b.take("", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := snapshotNames(b); got != "20261211T140300Z.tar.gz 20261211T140400Z.tar.gz" {
		t.Fatalf("with BACKUP_KEEP=2, after four snapshots: %s", got)
	}
	// The one a restore is about to read is spared, whatever its age.
	if _, err := b.take(beforeRestore, nil, "20261211T140300Z.tar.gz"); err != nil {
		t.Fatal(err)
	}
	if got := snapshotNames(b); got != "20261211T140300Z.tar.gz 20261211T140500Z-before-restore.tar.gz" {
		t.Fatalf("sparing the one to restore: %s", got)
	}
	// Two in the same second do not write over each other.
	b.keep = 10
	b.now = func() time.Time { return time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC) }
	one, _ := b.take("", nil, "")
	two, _ := b.take("", nil, "")
	if one == two || !exists(b.dir, one) || !exists(b.dir, two) {
		t.Fatalf("two snapshots in one second: %s and %s", one, two)
	}
}

func TestSnapshotIsSkippedWithoutFreeSpace(t *testing.T) {
	b := testBackups(t, 4)
	free := uint64(minFree - 1)
	b.free = func(string) (uint64, error) { return free, nil }

	var skipped errNoRoom
	if _, err := b.take("", nil, ""); !errors.As(err, &skipped) {
		t.Fatalf("under 200 MB free and no snapshot yet: %v", err)
	}
	if len(b.list()) != 0 {
		t.Fatal("a skipped snapshot left a file")
	}
	free = minFree
	name, err := b.take("", nil, "")
	if err != nil {
		t.Fatalf("with 200 MB free: %v", err)
	}
	// From now on the room wanted is twice the newest snapshot's size.
	size := uint64(b.list()[0].Size)
	free = 2*size - 1
	if _, err := b.take("", nil, ""); !errors.As(err, &skipped) {
		t.Fatalf("under twice the newest snapshot's size: %v", err)
	}
	if got := snapshotNames(b); got != name {
		t.Fatalf("after a skip: %s", got)
	}
	free = 2 * size
	if _, err := b.take("", nil, ""); err != nil {
		t.Fatalf("with twice the newest snapshot's size: %v", err)
	}
	// A skipped snapshot never asks the server to stop saving.
	free = 0
	asked := false
	b.take("", func() (func(), error) { asked = true; return nil, nil }, "")
	if asked {
		t.Fatal("a skipped snapshot still told the server to stop saving")
	}
}

func TestTakeAlwaysTurnsSavingOnAgain(t *testing.T) {
	b := testBackups(t, 4)
	released := 0
	_, err := b.take("", func() (func(), error) { return func() { released++ }, errors.New("no answer") }, "")
	if err == nil || released != 1 || len(b.list()) != 0 {
		t.Fatalf("a snapshot whose save failed: err %v, released %d, %d snapshots", err, released, len(b.list()))
	}
	if _, err := b.take("", func() (func(), error) { return func() { released++ }, nil }, ""); err != nil || released != 2 {
		t.Fatalf("a snapshot that worked: err %v, released %d", err, released)
	}
}

func TestRestoreIntoReplacesWhatASnapshotCarries(t *testing.T) {
	data := t.TempDir()
	server, aside := filepath.Join(data, "server"), filepath.Join(data, "restore-aside")
	write(t, server, "world/level.dat", "new world")
	write(t, server, "world/built-since", "x")
	write(t, server, "whitelist.json", "[]")
	write(t, server, "logs/latest.log", "the log")
	write(t, server, "libraries/a.jar", "a library")
	snap := snapshotOf(t, filepath.Join(data, "s.tar.gz"), file("world/level.dat", "old world"), file("ops.json", "[]"))

	if err := restoreInto(server, aside, snap); err != nil {
		t.Fatal(err)
	}
	if got := read(t, server, "world/level.dat"); got != "old world" {
		t.Errorf("the world is %q", got)
	}
	for _, gone := range []string{"world/built-since", "whitelist.json"} {
		if exists(server, gone) {
			t.Errorf("%s outlived the restore", gone)
		}
	}
	for _, kept := range []string{"ops.json", "logs/latest.log", "libraries/a.jar"} {
		if !exists(server, kept) {
			t.Errorf("%s is gone", kept)
		}
	}
	if exists(data, "restore-aside") {
		t.Error("the set-aside contents were left behind")
	}
}

func TestRestoreIntoPutsContentsBackWhenExtractFails(t *testing.T) {
	data := t.TempDir()
	server, aside := filepath.Join(data, "server"), filepath.Join(data, "restore-aside")
	write(t, server, "world/level.dat", "the world as it was")
	write(t, server, "whitelist.json", `[{"name":"Ada"}]`)
	write(t, server, "logs/latest.log", "the log")
	// Good entries first, so the failure comes after files were written.
	snap := snapshotOf(t, filepath.Join(data, "s.tar.gz"),
		file("world/level.dat", "from the snapshot"),
		file("from-the-snapshot.txt", "x"),
		entry{hdr: tar.Header{Name: "world/link", Typeflag: tar.TypeSymlink, Linkname: "/etc"}})

	if err := restoreInto(server, aside, snap); err == nil {
		t.Fatal("a snapshot with a link in it was restored")
	}
	if got := read(t, server, "world/level.dat"); got != "the world as it was" {
		t.Errorf("the world is %q", got)
	}
	if got := read(t, server, "whitelist.json"); got != `[{"name":"Ada"}]` {
		t.Errorf("the allow list is %q", got)
	}
	if exists(server, "from-the-snapshot.txt") || exists(server, "world/link") {
		t.Error("part of the snapshot was left in the server directory")
	}
	if !exists(server, "logs/latest.log") {
		t.Error("the logs are gone")
	}
	if exists(data, "restore-aside") {
		t.Error("the set-aside contents were left behind")
	}
}

func TestPutBackUndoesARestoreCutShort(t *testing.T) {
	// Stopped while extracting: everything was set aside, part of the snapshot is in place.
	data := t.TempDir()
	server, aside := filepath.Join(data, "server"), filepath.Join(data, "restore-aside")
	write(t, server, "world/level.dat", "as it was")
	write(t, server, "logs/latest.log", "the log")
	if err := setAside(server, aside); err != nil {
		t.Fatal(err)
	}
	write(t, server, "world/level.dat", "half a snapshot")
	write(t, server, "extra", "x")
	if err := putBack(server, aside); err != nil {
		t.Fatal(err)
	}
	if got := read(t, server, "world/level.dat"); got != "as it was" || exists(server, "extra") || exists(data, "restore-aside") || !exists(server, "logs/latest.log") {
		t.Fatalf("after putting back: world %q, extra %v, aside %v", got, exists(server, "extra"), exists(data, "restore-aside"))
	}

	// Stopped while setting aside: some is moved, the rest never left.
	write(t, aside, "contents/world/level.dat", "moved already")
	write(t, server, "whitelist.json", "never moved")
	os.RemoveAll(filepath.Join(server, "world"))
	if err := putBack(server, aside); err != nil {
		t.Fatal(err)
	}
	if read(t, server, "world/level.dat") != "moved already" || read(t, server, "whitelist.json") != "never moved" {
		t.Fatal("a restore stopped while setting aside lost contents")
	}
	// Nothing set aside: nothing to do.
	if err := putBack(server, aside); err != nil || read(t, server, "whitelist.json") != "never moved" {
		t.Fatalf("with nothing set aside: %v", err)
	}
}

func TestScheduleIsDueByTheNewestSnapshot(t *testing.T) {
	b := testBackups(t, 4)
	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	if !b.due(now) {
		t.Error("with no snapshot yet, one is due")
	}
	b.lastTry = now.Add(-time.Minute)
	if b.due(now) {
		t.Error("a try a minute ago, skipped or failed, is not tried again within the interval")
	}
	b.lastTry = time.Time{}
	write(t, b.dir, now.Add(-30*time.Minute).Format(stampLayout)+".tar.gz", "x")
	if b.due(now) {
		t.Error("a snapshot 30 minutes old, every hour: not due")
	}
	if !b.due(now.Add(31 * time.Minute)) {
		t.Error("a snapshot 61 minutes old, every hour: due")
	}
	// An uploaded snapshot says nothing about when this world was last saved.
	os.Remove(filepath.Join(b.dir, now.Add(-30*time.Minute).Format(stampLayout)+".tar.gz"))
	write(t, b.dir, now.Add(-time.Minute).Format(stampLayout)+"-uploaded.tar.gz", "x")
	if !b.due(now) {
		t.Error("an upload counted as a snapshot of this world")
	}
	b.every = 0
	if b.due(now) || b.view().Schedule {
		t.Error("with the schedule off, nothing is due")
	}
}

func TestBackupSettings(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 6 * time.Hour, "0": 0, "off": 0, "30m": 30 * time.Minute, "junk": 6 * time.Hour, "-1h": 0} {
		if got := backupEvery(in); got != want {
			t.Errorf("BACKUP_EVERY=%q is %v, want %v", in, got, want)
		}
	}
	for in, want := range map[string]int{"": 4, "7": 7, "0": 4, "-2": 4, "junk": 4} {
		if got := backupKeep(in); got != want {
			t.Errorf("BACKUP_KEEP=%q is %d, want %d", in, got, want)
		}
	}
}

func TestSnapshotNamesAreStrict(t *testing.T) {
	b := testBackups(t, 4)
	write(t, b.dir, "20261211T140500Z.tar.gz", "x")
	write(t, b.dir, "notes.txt", "x")
	write(t, filepath.Dir(b.dir), "secret.tar.gz", "x")
	for _, bad := range []string{"", "notes.txt", "../secret.tar.gz", "..", "20261211T140500Z.tar.gz/..", "/etc/passwd",
		"20261211T140500Z.tar.gz.partial", "20261211T140500Z-other.tar.gz", "x20261211T140500Z.tar.gz", "20261211T140501Z.tar.gz"} {
		if p, ok := b.path(bad); ok {
			t.Errorf("%q was taken for a snapshot at %s", bad, p)
		}
	}
	if _, ok := b.path("20261211T140500Z.tar.gz"); !ok {
		t.Error("a snapshot that is there was not found")
	}
	if got := snapshotNames(b); got != "20261211T140500Z.tar.gz" {
		t.Errorf("the list holds %s", got)
	}
}
