package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An idle world needs no second snapshot: once one exists, the schedule
// takes another only after a player came or went, or a restore.
func TestTheScheduleSkipsAnIdleWorld(t *testing.T) {
	b := testBackups(t, 4)
	if b.idle(false) {
		t.Fatal("with no snapshot yet, the world is never idle")
	}
	if _, err := b.take("", nil, ""); err != nil {
		t.Fatal(err)
	}
	if !b.idle(false) {
		t.Fatal("nobody has played since the snapshot: idle")
	}
	if b.idle(true) {
		t.Fatal("someone online: not idle")
	}
	b.now = func() time.Time { return time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC) }
	b.markPlayed()
	if b.idle(false) {
		t.Fatal("a player came or went after the snapshot: not idle")
	}
}

func TestScheduleNotesAnIdleWorldAndTakesNothing(t *testing.T) {
	s := testServer(t)
	s.backups.every = 20 * time.Millisecond
	supervised(t, s)
	write(t, s.serverDir, "world/level.dat", "x")
	take, _ := s.snapshotStart()
	if _, err := take(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.schedule(ctx)
	until(t, "the note", func() bool { return strings.Contains(s.backups.view().Note, "nobody has played") })
	if n := len(s.backups.list()); n != 1 {
		t.Fatalf("%d snapshots of an idle world", n)
	}
}

func TestBackupSettingsFromThePageOutliveARestart(t *testing.T) {
	b := testBackups(t, 4)
	for range 5 {
		b.take("", nil, "")
	}
	if err := b.setSettings(24*time.Hour, 2); err != nil {
		t.Fatal(err)
	}
	if n := len(b.list()); n != 2 {
		t.Fatalf("keeping 2 left %d", n)
	}
	for every, keep := range map[time.Duration]int{time.Hour: 2, 6 * time.Hour: 0, 12 * time.Hour: 11} {
		if err := b.setSettings(every, keep); err == nil {
			t.Errorf("every %s keep %d was taken", every, keep)
		}
	}
	again := newBackups(filepath.Dir(b.dir), 6*time.Hour, 4)
	if every, keep := again.settings(); every != 24*time.Hour || keep != 2 || !again.set {
		t.Fatalf("after a restart: every %s keep %d", every, keep)
	}
	if err := b.setSettings(0, 3); err != nil {
		t.Fatal(err)
	}
	if every, _ := newBackups(filepath.Dir(b.dir), 6*time.Hour, 4).settings(); every != 0 {
		t.Fatalf("off did not last: %s", every)
	}
}

func TestARestoredUploadIsCoveredOnceANewerSnapshotIsTaken(t *testing.T) {
	b := testBackups(t, 10)
	write(t, b.dir, "20261211T120000Z-uploaded.tar.gz", "the world brought")
	write(t, b.dir, "20261211T120500Z-uploaded.tar.gz", "never restored")
	b.now = func() time.Time { return time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC) }
	b.markRestored("20261211T120000Z-uploaded.tar.gz")
	if len(b.covered()) != 0 {
		t.Fatal("covered before any snapshot after the restore")
	}
	b.now = func() time.Time { return time.Date(2026, 12, 11, 19, 0, 0, 0, time.UTC) }
	if _, err := b.take("", nil, ""); err != nil {
		t.Fatal(err)
	}
	if c := b.covered(); len(c) != 1 || c[0].Name != "20261211T120000Z-uploaded.tar.gz" {
		t.Fatalf("covered: %+v", c)
	}
	// The record outlives a restart.
	if c := newBackups(filepath.Dir(b.dir), time.Hour, 10).covered(); len(c) != 1 {
		t.Fatalf("after a restart, covered: %+v", c)
	}
	n, _, err := b.tidy()
	if err != nil || n != 1 || exists(b.dir, "20261211T120000Z-uploaded.tar.gz") || !exists(b.dir, "20261211T120500Z-uploaded.tar.gz") {
		t.Fatalf("tidy deleted %d: %v", n, err)
	}
}

func TestTheAdminPageSaysWhatBackupsCostAndSetsTheSchedule(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	a.s.stats.diskUsed = 3 << 30
	page := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	for _, want := range []string{"What backups cost", "3.0 GB", "about <b>$8 a month</b>", "Keep your own copy", `action="/admin/backups/settings"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
	if c := costOfCopies(100 << 20); c.Dollars != copyMinimum {
		t.Errorf("a small disk costs %v, want the minimum", c.Dollars)
	}
	w := call(a, "POST", "/admin/backups/settings", url.Values{"every": {"24h0m0s"}, "keep": {"3"}}, "Bearer", "Accept: application/json")
	var out answer
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != http.StatusOK || !strings.Contains(out.Message, "every 24 hours") {
		t.Fatalf("settings answered %d %s", w.Code, w.Body.String())
	}
	if w := call(a, "POST", "/admin/backups/settings", url.Values{"every": {"1h"}, "keep": {"3"}}, "Bearer", "Accept: application/json"); w.Code != http.StatusBadRequest {
		t.Fatalf("an hourly schedule answered %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(a.s.st.DataDir, "backup-settings.json")); err != nil {
		t.Fatal(err)
	}
}
