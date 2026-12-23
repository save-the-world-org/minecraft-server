package main

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func showcaseView(t *testing.T, a *admin) studioView {
	t.Helper()
	w := call(a, "GET", "/admin/showcase.json", nil, "Bearer")
	if w.Code != 200 {
		t.Fatalf("showcase.json: %d %s", w.Code, w.Body)
	}
	var v studioView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func postStatus(a *admin, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "https://minecraft.example.com/admin/showcase/status", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

func TestShowcaseRoutesNeedSigningIn(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	for _, rt := range [][2]string{{"GET", "/admin/showcase.json"}, {"POST", "/admin/showcase/build"}, {"POST", "/admin/showcase/publish"},
		{"POST", "/admin/showcase/next"}, {"POST", "/admin/showcase/status"}, {"GET", "/admin/showcase/map.tar"}, {"GET", "/admin/showcase/pins.json"}} {
		if w := call(a, rt[0], rt[1], nil, "Accept: application/json"); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: %d", rt[0], rt[1], w.Code)
		}
	}
}

func TestShowcaseBuildIsQueuedClaimedReportedAndPublished(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	if w := call(a, "POST", "/admin/showcase/publish", nil, "Bearer", "Accept: application/json"); w.Code != http.StatusConflict {
		t.Fatalf("publish before any build: %d", w.Code)
	}
	// A person asks for a build from the page: a redirect back to the section.
	w := call(a, "POST", "/admin/showcase/build", nil, "Bearer")
	if w.Code != http.StatusSeeOther || !strings.HasSuffix(w.Header().Get("Location"), "#showcase") {
		t.Fatalf("build: %d %s", w.Code, w.Header().Get("Location"))
	}
	if w := call(a, "POST", "/admin/showcase/build", nil, "Bearer", "Accept: application/json"); w.Code != http.StatusConflict {
		t.Fatalf("a second build while one waits: %d", w.Code)
	}
	v := showcaseView(t, a)
	if len(v.Jobs) != 1 || v.Jobs[0].State != "queued" || v.Current == nil || v.Connected {
		t.Fatalf("after asking: %+v", v)
	}
	// The worker claims it.
	w = call(a, "POST", "/admin/showcase/next", nil, "Bearer")
	if w.Code != 200 {
		t.Fatalf("next: %d", w.Code)
	}
	var job studioJob
	json.Unmarshal(w.Body.Bytes(), &job)
	if job.Kind != "build" || job.State != "running" || job.Started.IsZero() {
		t.Fatalf("claimed: %+v", job)
	}
	if w := call(a, "POST", "/admin/showcase/next", nil, "Bearer"); w.Code != http.StatusNoContent {
		t.Fatalf("next with nothing queued: %d", w.Code)
	}
	// It reports progress, then the end.
	if w := postStatus(a, `{"job":"`+job.ID+`","state":"running","step":"media","detail":"Encoding","percent":40,"steps":[{"step":"catalog","at":"10:00:00"}]}`); w.Code != 200 {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	v = showcaseView(t, a)
	if !v.Connected || v.Current == nil || v.Current.Step != "media" || v.Current.Percent != 40 {
		t.Fatalf("progress: %+v", v.Current)
	}
	postStatus(a, `{"job":"`+job.ID+`","state":"done","step":"publish","percent":100,"result":{"url":"https://my-world.example.org/"}}`)
	v = showcaseView(t, a)
	if v.Current != nil || v.Published != "https://my-world.example.org/" || v.Jobs[0].State != "done" {
		t.Fatalf("done: %+v", v)
	}
	// Now publishing is allowed, and the page shows the section and the site.
	if w := call(a, "POST", "/admin/showcase/publish", nil, "Bearer", "Accept: application/json"); w.Code != 200 {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	page := call(a, "GET", "/admin", nil, "Bearer")
	for _, want := range []string{`id="showcase"`, "Showcase site", "https://my-world.example.org/", "Build the site", "Publish"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// It is all still there after a restart.
	again := newStudio(a.s.showcase.path, "build", "publish")
	if len(again.Jobs) != 2 || again.Jobs[1].Result == nil {
		t.Fatalf("after a restart: %+v", again.Jobs)
	}
}

func TestShowcaseStatusFromAHandRunIsRecordedAndBadOnesRefused(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	if w := postStatus(a, `{"state":"running","step":"catalog","percent":0}`); w.Code != 200 {
		t.Fatalf("hand run: %d", w.Code)
	}
	if v := showcaseView(t, a); len(v.Jobs) != 1 || v.Jobs[0].Kind != "build" || v.Jobs[0].State != "running" {
		t.Fatalf("hand run not recorded: %+v", v.Jobs)
	}
	for _, bad := range []string{`{"state":"exploded"}`, `{"state":"running","percent":140}`, `not json`,
		`{"state":"done","result":{"url":"javascript:alert(1)"}}`, `{"state":"running","detail":"` + strings.Repeat("x", 500) + `"}`} {
		if w := postStatus(a, bad); w.Code != http.StatusBadRequest {
			t.Errorf("%.40s: %d", bad, w.Code)
		}
	}
	if w := postStatus(a, `{"state":"running","detail":"`+strings.Repeat("x", maxStatus)+`"}`); w.Code != http.StatusBadRequest {
		t.Errorf("an oversized status: %d", w.Code)
	}
}

func TestShowcaseJobTheWorkerLeftFails(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	now := time.Now()
	a.s.showcase.now = func() time.Time { return now }
	call(a, "POST", "/admin/showcase/build", nil, "Bearer", "Accept: application/json")
	call(a, "POST", "/admin/showcase/next", nil, "Bearer")
	now = now.Add(studioSilent + time.Minute)
	v := showcaseView(t, a)
	if v.Jobs[0].State != "failed" || v.Jobs[0].Detail != "the worker stopped answering" || v.Connected {
		t.Fatalf("silent job: %+v", v.Jobs[0])
	}
	if w := call(a, "POST", "/admin/showcase/build", nil, "Bearer", "Accept: application/json"); w.Code != 200 {
		t.Fatalf("a new build after a failed one: %d", w.Code)
	}
}

func TestShowcaseKeepsTheNewestJobs(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	for i := 0; i < studioKeep+5; i++ {
		postStatus(a, `{"state":"done"}`)
	}
	if v := showcaseView(t, a); len(v.Jobs) != studioKeep {
		t.Fatalf("kept %d jobs", len(v.Jobs))
	}
}

func TestShowcaseMapIsATarOfTheDrawnMap(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	if w := call(a, "GET", "/admin/showcase/map.tar", nil, "Bearer", "Accept: application/json"); w.Code != http.StatusNotFound {
		t.Fatalf("map off: %d", w.Code)
	}
	a.s.webMap.on = true
	if w := call(a, "GET", "/admin/showcase/map.tar", nil, "Bearer", "Accept: application/json"); w.Code != http.StatusNotFound {
		t.Fatalf("map not drawn: %d", w.Code)
	}
	write(t, a.s.serverDir, "bluemap/web/index.html", "BlueMap's web app")
	write(t, a.s.serverDir, "bluemap/web/maps/world/tiles/1/x0/z0.png", "a tile")
	w := call(a, "GET", "/admin/showcase/map.tar", nil, "Bearer")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/x-tar" {
		t.Fatalf("map.tar: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	got := map[string]string{}
	tr := tar.NewReader(w.Body)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	if got["web/index.html"] != "BlueMap's web app" || got["web/maps/world/tiles/1/x0/z0.png"] != "a tile" {
		t.Fatalf("tar holds %v", got)
	}
}

func TestShowcasePinsAreTheStoredFile(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	if w := call(a, "GET", "/admin/showcase/pins.json", nil, "Bearer", "Accept: application/json"); w.Code != http.StatusNotFound {
		t.Fatalf("no pins: %d", w.Code)
	}
	write(t, a.s.serverDir, filepath.ToSlash(pinsFile), `[{"id":"places","pins":[]}]`)
	w := call(a, "GET", "/admin/showcase/pins.json", nil, "Bearer")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"places"`) {
		t.Fatalf("pins: %d %s", w.Code, w.Body)
	}
}

func TestShowcaseSetupLinkUntilASiteIsPublished(t *testing.T) {
	t.Setenv("SHOWCASE_SETUP_URL", "https://hub.example.org/installs/acme/my-world#site")
	a, _ := testAdmin(t, testToken)
	page := call(a, "GET", "/admin", nil, "Bearer").Body.String()
	if !strings.Contains(page, `id="sc-setup"`) || !strings.Contains(page, "https://hub.example.org/installs/acme/my-world#site") {
		t.Fatal("a world with no site should link to where it gets one")
	}
	job, err := a.s.showcase.ask("build")
	if err != nil {
		t.Fatal(err)
	}
	postStatus(a, `{"job":"`+job.ID+`","state":"done","step":"publish","percent":100,"result":{"url":"https://my-world.example.org/"}}`)
	if page := call(a, "GET", "/admin", nil, "Bearer").Body.String(); strings.Contains(page, `id="sc-setup"`) {
		t.Error("a world with a site should not offer another")
	}
}

func TestShowcaseSetupLinkIsHTTPSOnly(t *testing.T) {
	for _, v := range []string{"", "http://hub.example.org/", "javascript:alert(1)"} {
		t.Setenv("SHOWCASE_SETUP_URL", v)
		if got := siteSetupURL(); got != "" {
			t.Errorf("%q gave %q", v, got)
		}
	}
}
