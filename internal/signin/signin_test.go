package signin

import (
	"slices"
	"strings"
	"testing"
)

const allCookies = "SID=sid1; HSID=hsid1; SSID=ssid1; APISID=api1; SAPISID=sapi1; OSID=osid1; __Secure-1PSIDTS=ts1; NID=other"

func TestFromPasteFormats(t *testing.T) {
	cases := map[string]string{
		"chrome curl -b":  "curl 'https://messages.google.com/web/config' \\\n  -H 'accept: */*' \\\n  -b '" + allCookies + "' \\\n  -H 'user-agent: X'",
		"firefox curl -H": "curl 'https://messages.google.com/web/config' -H 'User-Agent: X' -H 'Cookie: " + allCookies + "'",
		"windows curl":    `curl "https://messages.google.com/web/config" -b "` + allCookies + `"`,
		"raw header":      "Cookie: " + allCookies,
		"bare list":       allCookies,
	}
	for name, text := range cases {
		got, err := FromPaste(text)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got["SAPISID"] != "sapi1" || got["OSID"] != "osid1" || got["__Secure-1PSIDTS"] != "ts1" {
			t.Fatalf("%s: got %v", name, got)
		}
		if _, ok := got["NID"]; ok {
			t.Fatalf("%s: kept a cookie pairing doesn't need", name)
		}
	}
}

func TestFromPasteReportsMissing(t *testing.T) {
	_, err := FromPaste("Cookie: SID=a; HSID=b")
	if err == nil || !strings.Contains(err.Error(), "OSID") || !strings.Contains(err.Error(), "SAPISID") {
		t.Fatalf("want a missing-cookie error naming them, got %v", err)
	}
	if _, err := FromPaste("hello"); err == nil {
		t.Fatal("accepted text without cookies")
	}
}

func TestPickUsesTheRightDomains(t *testing.T) {
	all := []cdpCookie{
		{"SID", "youtube-sid", ".youtube.com"}, {"SID", "google-sid", ".google.com"},
		{"HSID", "h", ".google.com"}, {"SSID", "s", ".google.com"}, {"APISID", "a", ".google.com"},
		{"SAPISID", "sa", ".google.com"}, {"OSID", "wrong", "mail.google.com"},
	}
	got, missing := pick(all)
	if got["SID"] != "google-sid" {
		t.Fatalf("picked SID from the wrong domain: %v", got)
	}
	if len(missing) != 1 || missing[0] != "OSID" {
		t.Fatalf("OSID from mail.google.com must not count; missing=%v", missing)
	}
	all = append(all, cdpCookie{"OSID", "right", "messages.google.com"})
	if got, missing = pick(all); len(missing) != 0 || got["OSID"] != "right" {
		t.Fatalf("got %v missing %v", got, missing)
	}
}

func TestFromPasteWindowsCmdFormat(t *testing.T) {
	text := "curl ^\"https://messages.google.com/web/config^\" ^\n  -H ^\"accept: */*^\" ^\n  -b ^\"" + allCookies + "^\""
	got, err := FromPaste(text)
	if err != nil || got["SID"] != "sid1" || got["OSID"] != "osid1" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestFromPasteCopyAllPicksTheRequestWithCookies(t *testing.T) {
	text := "curl 'https://messages.google.com/favicon.ico' \\\n  -b 'NID=x' \\\n  -H 'accept: image/*'\n" +
		"curl 'https://messages.google.com/web/config' \\\n  -b '" + allCookies + "' \\\n  -H 'accept: */*'\n"
	got, err := FromPaste(text)
	if err != nil || got["OSID"] != "osid1" || got["SAPISID"] != "sapi1" {
		t.Fatalf("got %v, %v", got, err)
	}
	// Only partial cookies anywhere: the error names what's missing from the best one.
	_, err = FromPaste("curl 'https://a' -b 'SID=1'\ncurl 'https://b' -b 'SID=1; HSID=2; SSID=3; APISID=4; SAPISID=5'")
	if err == nil || !strings.Contains(err.Error(), "OSID") || strings.Contains(err.Error(), "HSID") {
		t.Fatalf("want only OSID reported missing, got %v", err)
	}
}

func TestFromCookiesKeepsOnlyWhatPairingUses(t *testing.T) {
	all := map[string]string{"SID": "sid1", "HSID": "hsid1", "SSID": "ssid1", "APISID": "api1", "SAPISID": "sapi1/x_y-z",
		"OSID": "osid1", "__Secure-1PSIDTS": "ts1", "NID": "other"}
	got, err := FromCookies(all)
	if err != nil || len(got) != 7 || got["SAPISID"] != "sapi1/x_y-z" || got["__Secure-1PSIDTS"] != "ts1" {
		t.Fatalf("got %v, %v", got, err)
	}
	delete(all, "__Secure-1PSIDTS") // not every account has it
	if got, err = FromCookies(all); err != nil || len(got) != 6 {
		t.Fatalf("without the optional cookie: %v, %v", got, err)
	}
	delete(all, "OSID")
	if _, err = FromCookies(all); err == nil || !strings.Contains(err.Error(), "OSID") {
		t.Fatalf("want an error naming OSID, got %v", err)
	}
	all["OSID"] = "a; injected=1" // not a cookie value: it would add a cookie of its own
	if _, err = FromCookies(all); err == nil {
		t.Fatal("accepted a value that isn't a cookie value")
	}
	all["OSID"] = "line\nbreak"
	if _, err = FromCookies(all); err == nil {
		t.Fatal("accepted a value with a line break")
	}
}

func TestOptionalCookiesAccepted(t *testing.T) {
	wantExtra := []string{
		"__Secure-1PSIDTS",
		"__Secure-3PSIDTS",
		"__Secure-1PSID",
		"__Secure-3PSID",
		"SIDCC",
		"__Secure-1PSIDCC",
		"__Secure-3PSIDCC",
	}
	_, extra := Names()
	for _, name := range wantExtra {
		if !slices.Contains(extra, name) {
			t.Fatalf("Names() extra %v missing %s", extra, name)
		}
	}

	all := map[string]string{
		"SID": "s", "HSID": "h", "SSID": "ss", "APISID": "a", "SAPISID": "sa", "OSID": "o",
		"__Secure-1PSIDTS": "v1", "__Secure-3PSIDTS": "v2", "__Secure-1PSID": "v3",
		"__Secure-3PSID": "v4", "SIDCC": "v5", "__Secure-1PSIDCC": "v6", "__Secure-3PSIDCC": "v7",
		"NID": "ignored",
	}
	got, err := FromCookies(all)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6+len(wantExtra) {
		t.Fatalf("got %d cookies (%v), want %d", len(got), got, 6+len(wantExtra))
	}
	if _, ok := got["NID"]; ok {
		t.Fatal("NID should not be kept")
	}
	for _, name := range wantExtra {
		if got[name] != all[name] {
			t.Fatalf("got[%s] = %q, want %q", name, got[name], all[name])
		}
	}
}

func TestWindowsBrowserCandidatesAndLaunchArgs(t *testing.T) {
	env := map[string]string{
		"ProgramFiles":      `C:\Program Files (x86)`,
		"ProgramW6432":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`, // duplicate should be skipped
		"LocalAppData":      `C:\Users\alice\AppData\Local`,
	}
	cands := windowsBrowserCandidates(func(k string) string { return env[k] })
	if len(cands) != 15 { // 3 unique bases * 5 browsers
		t.Fatalf("len(cands) = %d, want 15", len(cands))
	}
	var hasW6432Chrome, hasChromium, hasVivaldi bool
	for _, c := range cands {
		if strings.HasPrefix(c.path, `C:\Program Files`) && !strings.HasPrefix(c.path, `C:\Program Files (x86)`) && c.name == "Google Chrome" {
			hasW6432Chrome = true
		}
		if c.name == "Chromium" && strings.HasSuffix(c.path, "chrome.exe") {
			hasChromium = true
		}
		if c.name == "Vivaldi" && strings.HasSuffix(c.path, "vivaldi.exe") {
			hasVivaldi = true
		}
	}
	if !hasW6432Chrome || !hasChromium || !hasVivaldi {
		t.Fatalf("missing expected browser candidates: w6432=%v chromium=%v vivaldi=%v", hasW6432Chrome, hasChromium, hasVivaldi)
	}

	args := browserLaunchArgs("/tmp/profile")
	if !slices.Contains(args, LoginURL) {
		t.Fatalf("browserLaunchArgs missing LoginURL %s: %v", LoginURL, args)
	}
	if !slices.Contains(args, "--window-size=560,720") {
		t.Fatalf("browserLaunchArgs missing --window-size=560,720: %v", args)
	}
	if slices.Contains(args, "--app="+LoginURL) {
		t.Fatalf("browserLaunchArgs must not use --app= (hides HTTPS address bar and can bounce cross-origin redirects): %v", args)
	}
}
