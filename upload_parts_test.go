package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The platform's edge refuses a request body over 100 MB, so a large snapshot
// goes up in parts, each its own request.
func TestAdminTakesAnUploadInParts(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	b := a.s.backups
	snap, _ := os.ReadFile(snapshotOf(t, filepath.Join(t.TempDir(), "s.tar.gz"), file("world/level.dat", strings.Repeat("the world ", 500))))

	send := func(path string, body []byte) (*httptest.ResponseRecorder, map[string]any) {
		r := httptest.NewRequest("POST", "https://minecraft.example.com"+path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}
	id := "0123456789abcdef0123456789abcdef"
	at := 0
	for at < len(snap) {
		end := min(at+700, len(snap))
		w, out := send(fmt.Sprintf("/admin/upload/%s?offset=%d", id, at), snap[at:end])
		if w.Code != http.StatusOK || int(out["size"].(float64)) != end {
			t.Fatalf("the part at %d answered %d %s", at, w.Code, w.Body.String())
		}
		at = end
	}
	// A part that does not follow on is refused, and leaves the upload whole.
	if w, _ := send(fmt.Sprintf("/admin/upload/%s?offset=%d", id, 3), []byte("xx")); w.Code != http.StatusConflict {
		t.Fatalf("a part out of place answered %d %s", w.Code, w.Body.String())
	}
	w, out := send("/admin/upload/"+id+"/done", nil)
	name, _ := out["name"].(string)
	if w.Code != http.StatusCreated || !strings.HasSuffix(name, "-uploaded.tar.gz") {
		t.Fatalf("done answered %d %s", w.Code, w.Body.String())
	}
	if kept, _ := os.ReadFile(filepath.Join(b.dir, name)); !bytes.Equal(kept, snap) {
		t.Fatal("the snapshot kept is not the bytes sent")
	}
	if parts, _ := filepath.Glob(filepath.Join(b.dir, "*.partial")); len(parts) != 0 {
		t.Fatalf("left behind: %v", parts)
	}

	// What does not read as a snapshot is not kept, nor its parts.
	send("/admin/upload/"+id+"?offset=0", []byte("hello"))
	if w, _ := send("/admin/upload/"+id+"/done", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("done on a file that is not a snapshot answered %d", w.Code)
	}
	if parts, _ := filepath.Glob(filepath.Join(b.dir, "*.partial")); len(parts) != 0 {
		t.Fatalf("left behind: %v", parts)
	}
	// An id that is not one, a part with no start, and a done with nothing sent.
	for path, want := range map[string]int{
		"/admin/upload/..%2Fx?offset=0":      http.StatusBadRequest,
		"/admin/upload/" + id + "?offset=-1": http.StatusBadRequest,
		"/admin/upload/" + id:                http.StatusBadRequest,
		"/admin/upload/" + id + "?offset=9":  http.StatusConflict,
		"/admin/upload/" + id + "/done":      http.StatusNotFound,
	} {
		if w, _ := send(path, []byte("x")); w.Code != want {
			t.Errorf("%s answered %d, want %d: %s", path, w.Code, want, w.Body.String())
		}
	}
	// Without the password, nothing.
	r := httptest.NewRequest("POST", "https://minecraft.example.com/admin/upload/"+id+"?offset=0", strings.NewReader("x"))
	r.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	a.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a part without the password answered %d", w.Code)
	}
}

func TestAnUnfinishedUploadIsDroppedAfterAnHour(t *testing.T) {
	b := testBackups(t, 4)
	old, fresh := "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"
	for _, id := range []string{old, fresh} {
		if _, err := b.addPart(id, 0, strings.NewReader("part")); err != nil {
			t.Fatal(err)
		}
	}
	gone := b.now().Add(-2 * time.Hour)
	os.Chtimes(b.partPath(old), gone, gone)
	recent := b.now().Add(-time.Minute)
	os.Chtimes(b.partPath(fresh), recent, recent)
	if _, err := b.addPart("cccccccccccccccc", 0, strings.NewReader("part")); err != nil {
		t.Fatal(err)
	}
	if exists(b.dir, filepath.Base(b.partPath(old))) || !exists(b.dir, filepath.Base(b.partPath(fresh))) {
		t.Fatal("the hour-old upload should go and the recent one stay")
	}
}

// However many snapshots the schedule takes after a restore, the one taken
// before it stays, so the restore can be undone.
func TestTheLastRestoreCanAlwaysBeUndone(t *testing.T) {
	b := testBackups(t, 2)
	before, err := b.take(beforeRestore, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := b.take("", nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(b.dir, before) {
		t.Fatalf("the snapshot taken before the restore was pruned: %s", snapshotNames(b))
	}
}
