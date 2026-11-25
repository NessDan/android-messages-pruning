// Package signin gets the Google sign-in cookies that Google-account pairing needs (the way
// messages.google.com pairs today). Two ways:
//
//   - Browser: open a fresh, temporary browser window at Google's sign-in page. The person signs
//     in; msgprune reads the resulting cookies over the browser's local debugging connection,
//     closes the window and deletes the temporary profile. The password only ever goes to Google.
//   - Paste: the person copies a request to messages.google.com from their own browser's
//     developer tools ("Copy as cURL") and pastes it; msgprune takes the cookies from it.
package signin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// LoginURL signs in and lands on messages.google.com's config endpoint (not the web app, so the
// browser doesn't start a pairing of its own).
const LoginURL = "https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config"

type cookieSpec struct{ name, domain string }

var (
	required = []cookieSpec{{"SID", ".google.com"}, {"HSID", ".google.com"}, {"SSID", ".google.com"},
		{"APISID", ".google.com"}, {"SAPISID", ".google.com"}, {"OSID", "messages.google.com"}}
	optional = []cookieSpec{{"__Secure-1PSIDTS", ".google.com"}}
)

// FindBrowser returns a Chromium-based browser to open the sign-in window in.
func FindBrowser() (path, name string, ok bool) {
	type cand struct{ path, name string }
	var cands []cand
	switch runtime.GOOS {
	case "darwin":
		for _, n := range []string{"Google Chrome", "Chromium", "Microsoft Edge", "Brave Browser"} {
			cands = append(cands, cand{"/Applications/" + n + ".app/Contents/MacOS/" + n, n})
			if home, err := os.UserHomeDir(); err == nil {
				cands = append(cands, cand{filepath.Join(home, "Applications", n+".app", "Contents", "MacOS", n), n})
			}
		}
	case "windows":
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")} {
			if base == "" {
				continue
			}
			cands = append(cands,
				cand{filepath.Join(base, `Google\Chrome\Application\chrome.exe`), "Google Chrome"},
				cand{filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`), "Microsoft Edge"},
				cand{filepath.Join(base, `BraveSoftware\Brave-Browser\Application\brave.exe`), "Brave"})
		}
	default:
		for _, n := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
			"microsoft-edge", "brave-browser"} {
			if p, err := exec.LookPath(n); err == nil {
				cands = append(cands, cand{p, n})
			}
		}
	}
	for _, c := range cands {
		if st, err := os.Stat(c.path); err == nil && !st.IsDir() {
			return c.path, c.name, true
		}
	}
	return "", "", false
}

// WithBrowser opens a temporary browser window for the person to sign in and returns the
// cookies once they have. waiting is called once the window is open.
func WithBrowser(ctx context.Context, browser string, waiting func()) (map[string]string, error) {
	cleanStaleProfiles()
	profile, err := os.MkdirTemp("", "msgprune-signin-")
	if err != nil {
		return nil, err
	}
	defer removeProfile(profile)
	cmd := exec.Command(browser,
		"--user-data-dir="+profile,
		"--remote-debugging-port=0",
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
		LoginURL,
	)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("couldn't open %s: %w", browser, err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := func() {
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}

	wsURL, err := waitForDevTools(ctx, profile, exited)
	if err != nil {
		_ = cmd.Process.Kill()
		<-exited
		return nil, err
	}
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		_ = cmd.Process.Kill()
		<-exited
		return nil, fmt.Errorf("couldn't talk to the browser window: %w", err)
	}
	conn.SetReadLimit(64 << 20)
	defer conn.CloseNow()
	if waiting != nil {
		waiting()
	}

	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	for id := 1; ; id++ {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			<-exited
			return nil, ctx.Err()
		case <-exited:
			return nil, errors.New("the sign-in window was closed before signing in finished")
		case <-tick.C:
		}
		all, err := browserCookies(ctx, conn, id)
		if err != nil {
			select {
			case <-exited:
				return nil, errors.New("the sign-in window was closed before signing in finished")
			default:
			}
			return nil, fmt.Errorf("couldn't read cookies from the browser window: %w", err)
		}
		if got, missing := pick(all); len(missing) == 0 {
			_ = send(ctx, conn, id+1, "Browser.close") // closes the window; the profile is deleted after
			stop()
			return got, nil
		}
	}
}

// removeProfile deletes the temporary browser profile (it holds a Google sign-in). Browser helper
// processes can keep writing for a moment after the window closes, so it retries briefly.
func removeProfile(profile string) {
	for i := 0; i < 20; i++ {
		_ = os.RemoveAll(profile)
		time.Sleep(250 * time.Millisecond)
		if _, err := os.Stat(profile); errors.Is(err, os.ErrNotExist) {
			return
		}
	}
}

// cleanStaleProfiles removes sign-in profiles left behind by a run that was killed.
func cleanStaleProfiles() {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "msgprune-signin-*"))
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.IsDir() && time.Since(st.ModTime()) > 10*time.Minute {
			_ = os.RemoveAll(m)
		}
	}
}

func waitForDevTools(ctx context.Context, profile string, exited <-chan struct{}) (string, error) {
	deadline := time.After(30 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) >= 2 {
				return "ws://127.0.0.1:" + strings.TrimSpace(lines[0]) + strings.TrimSpace(lines[1]), nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-exited:
			return "", errors.New("the browser closed straight away (is another copy stuck? try again)")
		case <-deadline:
			return "", errors.New("the browser window didn't become reachable; try `msgprune pair --paste` instead")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

type cdpCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

func send(ctx context.Context, conn *websocket.Conn, id int, method string) error {
	msg, _ := json.Marshal(map[string]any{"id": id, "method": method})
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, msg)
}

func browserCookies(ctx context.Context, conn *websocket.Conn, id int) ([]cdpCookie, error) {
	if err := send(ctx, conn, id, "Storage.getCookies"); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		_, data, err := conn.Read(rctx)
		if err != nil {
			return nil, err
		}
		var resp struct {
			ID     int `json:"id"`
			Result struct {
				Cookies []cdpCookie `json:"cookies"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &resp) != nil || resp.ID != id {
			continue // an event, or an answer to something else
		}
		if resp.Error != nil {
			return nil, errors.New(resp.Error.Message)
		}
		return resp.Result.Cookies, nil
	}
}

func domainMatches(have, want string) bool {
	have = strings.ToLower(have)
	return have == want || have == "."+strings.TrimPrefix(want, ".")
}

// pick takes the cookies pairing needs; missing lists the required ones not found.
func pick(all []cdpCookie) (map[string]string, []string) {
	got := map[string]string{}
	for _, spec := range append(append([]cookieSpec{}, required...), optional...) {
		for _, c := range all {
			if c.Name == spec.name && c.Value != "" && domainMatches(c.Domain, spec.domain) {
				got[spec.name] = c.Value
				break
			}
		}
	}
	var missing []string
	for _, spec := range required {
		if _, ok := got[spec.name]; !ok {
			missing = append(missing, spec.name)
		}
	}
	return got, missing
}

var (
	curlCookieFlag   = regexp.MustCompile(`(?is)(?:^|\s)(?:-b|--cookie)\s+(?:\$?'([^']*)'|"([^"]*)")`)
	curlCookieHeader = regexp.MustCompile(`(?is)(?:-H|--header)\s+(?:\$?'cookie:\s*([^']*)'|"cookie:\s*([^"]*)")`)
	rawCookieHeader  = regexp.MustCompile(`(?im)^\s*cookie:\s*(.+)$`)
)

// FromPaste takes the cookies out of a pasted "Copy as cURL" command, a raw Cookie header, or a
// plain "name=value; name=value" list.
func FromPaste(text string) (map[string]string, error) {
	header := ""
	for _, re := range []*regexp.Regexp{curlCookieFlag, curlCookieHeader} {
		if m := re.FindStringSubmatch(text); m != nil {
			header = m[1] + m[2]
			break
		}
	}
	if header == "" {
		if m := rawCookieHeader.FindStringSubmatch(text); m != nil {
			header = m[1]
		} else if strings.Contains(text, "=") && !strings.Contains(text, "curl ") {
			header = text
		}
	}
	if header == "" {
		return nil, errors.New("couldn't find any cookies in what was pasted (copy a request to messages.google.com as cURL)")
	}
	var all []cdpCookie
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		domain := ".google.com"
		if name == "OSID" {
			domain = "messages.google.com"
		}
		all = append(all, cdpCookie{Name: name, Value: strings.TrimSpace(value), Domain: domain})
	}
	got, missing := pick(all)
	if len(missing) > 0 {
		return nil, fmt.Errorf("the pasted request is missing the %s cookie(s); copy a request to messages.google.com "+
			"while signed in (reload https://messages.google.com/web/config first)", strings.Join(missing, ", "))
	}
	return got, nil
}

// ReadPaste reads a pasted block from stdin, up to a blank line or end of input.
func ReadPaste() (string, error) {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	var b strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" && b.Len() > 0 {
			break
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String(), sc.Err()
}
