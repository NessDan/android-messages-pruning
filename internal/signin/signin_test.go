package signin

import (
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
