package main

import (
	_ "embed"
	"fmt"
	"html/template"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// The Darkshift goat, the brand kit's white sign, unchanged.
//
//go:embed assets/darkshift-goat-sign-white.svg
var goatSVG []byte

// brandStyle is the look the control room and the admin page share:
// Darkshift's colours, used lightly.
const brandStyle = `<style>
:root{--dark:#011C26;--panel:#062a35;--line:#174450;--teal:#1B5258;--light:#D9F5F3;--muted:#8fb3b4;--green:#3DA992;--red:#FF4549}
*{box-sizing:border-box}
body{font:16px/1.55 system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;background:var(--dark);color:var(--light)}
main{max-width:58rem;margin:0 auto;padding:1.6rem 1rem 4rem}
.brand{display:flex;align-items:center;gap:.6rem;color:var(--muted);font-size:.8rem;letter-spacing:.18em;text-transform:uppercase}
h1,h2{font-family:Syncopate,system-ui,sans-serif;text-transform:uppercase;letter-spacing:.04em}
h1{font-size:clamp(1.3rem,4vw,2rem);margin:.8rem 0 0;line-height:1.2}
h2{font-size:1rem;margin:2rem 0 .6rem}h3{font-size:1rem;margin:1.2rem 0 .2rem}
a{color:var(--green)}
.muted,small{color:var(--muted)}
.phase{display:inline-block;padding:.15rem .7rem;border-radius:1rem;background:var(--teal);font-weight:700}
.running{background:var(--green);color:var(--dark)}.failed{background:var(--red);color:var(--dark)}
.note{background:var(--panel);border-left:3px solid var(--red);padding:.5rem .8rem;margin:.8rem 0}
dl{display:grid;grid-template-columns:auto 1fr;gap:.4rem 1.2rem;margin:1rem 0}
dt{color:var(--muted)}dd{margin:0;overflow-wrap:anywhere}
table{border-collapse:collapse;width:100%}td,th{text-align:left;padding:.35rem .8rem .35rem 0;vertical-align:middle;border-bottom:1px solid var(--line)}
th{color:var(--muted);font-weight:400}
button{font:inherit;padding:.35rem .9rem;border-radius:.4rem;border:1px solid var(--line);background:var(--teal);color:var(--light);cursor:pointer}
button:disabled{opacity:.45;cursor:default}
button.danger{border-color:var(--red)}
footer{margin-top:3rem;color:var(--muted);font-size:.8rem}
</style>`

var viewFuncs = template.FuncMap{
	"bytes": func(n int64) string {
		switch {
		case n <= 0:
			return "–"
		case n >= 1<<30:
			return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
		default:
			return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
		}
	},
	"pct": func(f float64) string {
		switch {
		case f < 0:
			return "–"
		case f >= 1:
			return "100%"
		case f >= 0.995:
			return fmt.Sprintf("%.2f%%", f*100)
		default:
			return fmt.Sprintf("%.1f%%", f*100)
		}
	},
}

// A colour or format code in a message of the day: §a, or its escape.
var motdCodes = regexp.MustCompile(`(?i)(§|\\u00a7).`)

// A character written as an escape, as WORLD_NAME writes anything past ASCII.
var motdEscapes = regexp.MustCompile(`\\u[0-9a-fA-F]{4}`)

// motd is the server's message of the day, from server.properties, as the
// control room's title. A server with none is "A Minecraft server".
func motd(path string) string {
	raw, _ := os.ReadFile(path)
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r", ""), "\n") {
		if v, ok := strings.CutPrefix(line, "motd="); ok {
			v = strings.ReplaceAll(motdCodes.ReplaceAllString(v, ""), `\n`, " ")
			v = motdEscapes.ReplaceAllStringFunc(v, func(e string) string {
				n, _ := strconv.ParseUint(e[2:], 16, 32)
				return string(rune(n))
			})
			v = strings.ReplaceAll(v, `\\`, `\`)
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
	}
	return "A Minecraft server"
}

// gameVersion is the Minecraft version in a Paper jar's name:
// paper-26.3-263.jar is 26.3.
func gameVersion(jar string) string {
	parts := strings.Split(strings.TrimSuffix(jar, ".jar"), "-")
	if len(parts) == 3 && parts[0] == "paper" {
		return parts[1]
	}
	return ""
}

// funnelURL is where "Run your own world" leads: FUNNEL_URL, Darkshift's
// booking page unless it is set, and nowhere when it is off.
func funnelURL() string {
	switch v := strings.TrimSpace(os.Getenv("FUNNEL_URL")); {
	case v == "off":
		return ""
	case strings.HasPrefix(v, "https://"):
		return v
	default:
		return "https://darkshift.io/book/"
	}
}

// siteSetupURL is SHOWCASE_SETUP_URL: where a world with no showcase site yet
// gets one, an https:// address. The stack hub that installed this server
// sets it to the install's page, which makes the site's repo and Product in
// the person's own org with their own Infrared sign-in: this server holds no
// Infrared credential. Anything else, or nothing, shows no link.
func siteSetupURL() string {
	if v := strings.TrimSpace(os.Getenv("SHOWCASE_SETUP_URL")); strings.HasPrefix(v, "https://") {
		return v
	}
	return ""
}
