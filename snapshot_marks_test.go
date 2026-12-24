package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// A pinned snapshot is never deleted by the schedule and does not count
// toward how many are kept.
func TestPinnedSnapshotsOutliveTheSchedule(t *testing.T) {
	b := testBackups(t, 2)
	first, _ := b.take("", nil, "")
	if err := b.setMark(first, nil, ptr(true)); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := b.take("", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	all := b.list()
	if len(all) != 3 || all[0].Name != first || !all[0].Pinned {
		t.Fatalf("after five snapshots, keeping 2 and one pinned: %s", snapshotNames(b))
	}
	// Unpinned, it is the oldest again, and goes with the next one.
	if err := b.setMark(first, nil, ptr(false)); err != nil {
		t.Fatal(err)
	}
	b.take("", nil, "")
	if strings.Contains(snapshotNames(b), first) || len(b.list()) != 2 {
		t.Fatalf("unpinned, the oldest stayed: %s", snapshotNames(b))
	}
	// Lowering keep on the page spares pinned snapshots too.
	newest := b.list()[1].Name
	b.setMark(newest, nil, ptr(true))
	if err := b.setSettings(0, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snapshotNames(b), newest) {
		t.Fatalf("keeping 1 deleted the pinned one: %s", snapshotNames(b))
	}
}

// A name belongs to one snapshot, survives a restart, finds the snapshot,
// and goes with it.
func TestNamedSnapshots(t *testing.T) {
	b := testBackups(t, 4)
	one, _ := b.take("", nil, "")
	two, _ := b.take("", nil, "")
	if err := b.setMark(one, ptr("  Christmas   2026 "), nil); err != nil {
		t.Fatal(err)
	}
	var taken *errLabelTaken
	if err := b.setMark(two, ptr("christmas 2026"), nil); !errors.As(err, &taken) {
		t.Fatalf("a second snapshot took the same name: %v", err)
	}
	for _, bad := range []string{"a/b", "bell\x07", strings.Repeat("x", 61), "20261211T140100Z.tar.gz"} {
		if err := b.setMark(two, &bad, nil); err != errLabel {
			t.Errorf("the name %q was taken: %v", bad, err)
		}
	}
	if got, ok := b.find("CHRISTMAS 2026"); !ok || got != one {
		t.Fatalf("the name found %q %v", got, ok)
	}
	if got, ok := b.find(two); !ok || got != two {
		t.Fatalf("the file name found %q %v", got, ok)
	}

	again := newBackups(filepath.Dir(b.dir), b.every, 4)
	if s := again.list()[0]; s.Label != "Christmas 2026" {
		t.Fatalf("after a restart the name is %q", s.Label)
	}

	// Taking the name away frees it for another snapshot.
	if err := b.setMark(one, ptr(""), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.setMark(two, ptr("Christmas 2026"), nil); err != nil {
		t.Fatalf("a freed name could not be used: %v", err)
	}
	// A deleted snapshot's name is free again.
	if err := b.remove(two); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.find("Christmas 2026"); ok {
		t.Fatal("a deleted snapshot's name still finds something")
	}
	if err := b.setMark(one, ptr("Christmas 2026"), nil); err != nil {
		t.Fatalf("a deleted snapshot's name could not be used: %v", err)
	}
}

func TestDownloadName(t *testing.T) {
	for label, want := range map[string]string{
		"":                       "20261224T120000Z.tar.gz",
		"Christmas 2026":         "christmas-2026-20261224T120000Z.tar.gz",
		"Before the gift, Elle!": "before-the-gift-elle-20261224T120000Z.tar.gz",
		"!!!":                    "20261224T120000Z.tar.gz",
		"Café \"quote\"":         "caf-quote-20261224T120000Z.tar.gz",
	} {
		if got := downloadName("20261224T120000Z.tar.gz", label); got != want {
			t.Errorf("%q downloads as %q, want %q", label, got, want)
		}
	}
}

// On the admin page: back up now with a name and a pin, rename, address a
// snapshot by its name, and no deleting a pinned one.
func TestAdminPinsAndNames(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	b := a.s.backups
	a.s.st.set("failed", "")
	write(t, a.s.serverDir, "world/level.dat", "the world")

	if w := call(a, "POST", "/admin/backups/now", url.Values{"name": {"Before the gift"}, "pin": {"on"}}, "Bearer", "Accept: application/json"); w.Code != http.StatusAccepted {
		t.Fatalf("back up now answered %d %s", w.Code, w.Body.String())
	}
	until(t, "the named snapshot", func() bool { l := b.list(); return len(l) == 1 && l[0].Pinned })
	var list backupList
	json.Unmarshal(call(a, "GET", "/admin/backups.json", nil, "Bearer").Body.Bytes(), &list)
	s := list.Snapshots[0]
	if s.Label != "Before the gift" || !s.Pinned || list.Pinned != 1 {
		t.Fatalf("backups.json: %+v", list)
	}

	// A second one may not take the name.
	if w := call(a, "POST", "/admin/backups/now", url.Values{"name": {"before the GIFT"}}, "Bearer"); w.Code != http.StatusBadRequest {
		t.Errorf("a taken name answered %d", w.Code)
	}

	// The name stands for the snapshot in every address.
	byName := "/admin/backups/" + url.PathEscape("Before the gift")
	w := call(a, "GET", byName, nil, "Bearer")
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Disposition"), "before-the-gift-"+s.Name) {
		t.Fatalf("download by name answered %d %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	if w := call(a, "POST", byName+"/delete", url.Values{}, "Bearer"); w.Code != http.StatusConflict || !exists(b.dir, s.Name) {
		t.Fatalf("delete of a pinned snapshot answered %d", w.Code)
	}
	if w := call(a, "POST", byName+"/name", url.Values{"name": {"Christmas Eve"}}, "Bearer"); w.Code != http.StatusSeeOther {
		t.Fatalf("rename answered %d", w.Code)
	}
	if w := call(a, "POST", "/admin/backups/"+url.PathEscape("Christmas Eve")+"/unpin", url.Values{}, "Bearer"); w.Code != http.StatusSeeOther {
		t.Fatalf("unpin answered %d", w.Code)
	}
	if l := b.list(); l[0].Pinned || l[0].Label != "Christmas Eve" {
		t.Fatalf("after rename and unpin: %+v", l[0])
	}

	// The page shows the name, and pin rather than delete for a pinned one.
	page := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	if !strings.Contains(page, "<b>Christmas Eve</b>") || !strings.Contains(page, s.Name+"/pin") || !strings.Contains(page, s.Name+"/delete") {
		t.Fatal("the page does not show the name, Pin and Delete")
	}
	b.setMark(s.Name, nil, ptr(true))
	page = call(a, "GET", "/admin", nil, "Bearer").Body.String()
	if !strings.Contains(page, s.Name+"/unpin") || strings.Contains(page, s.Name+"/delete") {
		t.Fatal("a pinned snapshot shows Delete, or no Unpin")
	}

	// Unpinned, it deletes, and its name goes with it.
	b.setMark(s.Name, nil, ptr(false))
	if w := call(a, "POST", "/admin/backups/"+url.PathEscape("Christmas Eve")+"/delete", url.Values{}, "Bearer"); w.Code != http.StatusSeeOther || exists(b.dir, s.Name) {
		t.Fatalf("delete answered %d", w.Code)
	}
	raw, _ := os.ReadFile(b.kept)
	if strings.Contains(string(raw), "Christmas Eve") {
		t.Fatalf("the deleted snapshot's name is still kept: %s", raw)
	}
}
