package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAdminAllowsABedrockPlayerThroughFloodgate(t *testing.T) {
	a, sent := testAdmin(t, testToken)
	a.s.bedrock.on = true
	call(a, "POST", "/admin/players/allow", url.Values{"name": {"Sky Goat 7"}, "edition": {"bedrock"}}, "Bearer")
	call(a, "POST", "/admin/players/remove", url.Values{"name": {".Sky_Goat_7"}}, "Bearer")
	call(a, "POST", "/admin/players/allow", url.Values{"name": {"Ada"}, "edition": {"java"}}, "Bearer")
	if got := sent.String(); got != "fwhitelist add Sky_Goat_7\nfwhitelist remove Sky_Goat_7\nwhitelist add Ada\n" {
		t.Fatalf("the server was sent %q", got)
	}
	a.s.bedrock.on = false
	sent.Reset()
	call(a, "POST", "/admin/players/allow", url.Values{"name": {"Ada"}, "edition": {"bedrock"}}, "Bearer")
	if got := sent.String(); got != "whitelist add Ada\n" {
		t.Fatalf("with Bedrock off, the server was sent %q", got)
	}
}

func TestAdminSaysWhatAChangeDid(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	w := call(a, "POST", "/admin/guests", url.Values{"mode": {"adventure"}}, "Bearer")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin?after=1#guests" {
		t.Fatalf("a guest mode change answered %d to %s", w.Code, w.Header().Get("Location"))
	}
	var c *http.Cookie
	for _, k := range w.Result().Cookies() {
		if k.Name == saidCookie {
			c = k
		}
	}
	if c == nil || !c.HttpOnly || !c.Secure || c.Path != "/" || c.Domain != "" || c.MaxAge <= 0 || c.MaxAge > 60 {
		t.Fatalf("the message cookie: %+v", c)
	}
	html := call(a, "GET", "/admin", nil, "Bearer", "Cookie: "+c.Name+"="+c.Value).Body.String()
	if !strings.Contains(html, `<p class="done" role="status">Kept.`) {
		t.Error("the page does not say what the change did")
	}
	if html := call(a, "GET", "/admin", nil, "Bearer", "Cookie: "+saidCookie+"=%3Cscript%3E").Body.String(); strings.Contains(html, "<script>alert") || strings.Contains(html, `role="status"><script>`) {
		t.Error("the message is not escaped")
	}
}

func TestAdminShowsWhenEachSnapshotWasTaken(t *testing.T) {
	a, _ := testAdmin(t, testToken)
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	view := adminView{Backups: backupList{Schedule: true, Every: "6h0m0s", Keep: 4, Snapshots: []snapshotInfo{
		{Name: "20261216T120000Z.tar.gz", Time: at, Size: 5 << 20},
		{Name: "20261215T120000Z-before-restore.tar.gz", Time: at.Add(-24 * time.Hour), Size: 5 << 20},
	}}}
	var b strings.Builder
	if err := adminPage.Execute(&b, view); err != nil {
		t.Fatal(err)
	}
	html := b.String()
	for _, want := range []string{
		`<time datetime="2026-12-16T12:00:00Z" data-ago>Wed 16 Dec 2026, 12:00 UTC</time>`,
		"Snapshot · 20261216T120000Z.tar.gz", "Taken before a restore · 20261215T120000Z-before-restore.tar.gz",
		"every 6 hours", `<span class="pill">newest</span>`, "Newest snapshot:",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	_ = a
}

func TestEveryText(t *testing.T) {
	for in, want := range map[string]string{"6h0m0s": "6 hours", "1h0m0s": "1 hour", "30m0s": "30 minutes", "1m0s": "1 minute", "90s": "1m30s", "junk": "junk"} {
		if got := everyText(in); got != want {
			t.Errorf("everyText(%q) = %q, want %q", in, got, want)
		}
	}
}
