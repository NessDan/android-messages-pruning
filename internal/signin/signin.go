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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

// LoginURL signs in and lands on messages.google.com's config endpoint (not the web app, so the
// browser doesn't start a pairing of its own).
const LoginURL = "https://accounts.google.com/AccountChooser?continue=https://messages.google.com/web/config"

type cookieSpec struct{ name, domain string }

var (
	required = []cookieSpec{{"SID", ".google.com"}, {"HSID", ".google.com"}, {"SSID", ".google.com"},
		{"APISID", ".google.com"}, {"SAPISID", ".google.com"}, {"OSID", "messages.google.com"}}
	optional = []cookieSpec{
		{"__Secure-1PSIDTS", ".google.com"},
		{"__Secure-3PSIDTS", ".google.com"},
		{"__Secure-1PSID", ".google.com"},
		{"__Secure-3PSID", ".google.com"},
		{"SIDCC", ".google.com"},
		{"__Secure-1PSIDCC", ".google.com"},
		{"__Secure-3PSIDCC", ".google.com"},
	}
)

type browserCandidate struct{ path, name string }

func windowsBrowserCandidates(getenv func(string) string) []browserCandidate {
	var cands []browserCandidate
	seen := map[string]bool{}
	for _, base := range []string{
		getenv("ProgramFiles"),
		getenv("ProgramW6432"),
		getenv("ProgramFiles(x86)"),
		getenv("LocalAppData"),
	} {
		if base == "" || seen[base] {
			continue
		}
		seen[base] = true
		cands = append(cands,
			browserCandidate{filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"), "Google Chrome"},
			browserCandidate{filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"), "Microsoft Edge"},
			browserCandidate{filepath.Join(base, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"), "Brave"},
			browserCandidate{filepath.Join(base, "Chromium", "Application", "chrome.exe"), "Chromium"},
			browserCandidate{filepath.Join(base, "Vivaldi", "Application", "vivaldi.exe"), "Vivaldi"},
		)
	}
	return cands
}

// FindBrowser returns a Chromium-based browser to open the sign-in window in.
func FindBrowser() (path, name string, ok bool) {
	var cands []browserCandidate
	switch runtime.GOOS {
	case "darwin":
		for _, n := range []string{"Google Chrome", "Chromium", "Microsoft Edge", "Brave Browser"} {
			cands = append(cands, browserCandidate{"/Applications/" + n + ".app/Contents/MacOS/" + n, n})
			if home, err := os.UserHomeDir(); err == nil {
				cands = append(cands, browserCandidate{filepath.Join(home, "Applications", n+".app", "Contents", "MacOS", n), n})
			}
		}
	case "windows":
		cands = windowsBrowserCandidates(os.Getenv)
	default:
		for _, n := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
			"microsoft-edge", "brave-browser"} {
			if p, err := exec.LookPath(n); err == nil {
				cands = append(cands, browserCandidate{p, n})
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

func browserLaunchArgs(profile string) []string {
	return []string{
		"--user-data-dir=" + profile,
		"--remote-debugging-port=0",
		"--no-first-run",
		"--no-default-browser-check",
		"--new-window",
		"--window-size=560,720",
		LoginURL,
	}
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
	cmd := exec.Command(browser, browserLaunchArgs(profile)...)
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
			// Give the final config?pli=1 redirect a brief beat to commit optional rotation cookies
			// (__Secure-1PSIDTS, SIDCC, etc.) before closing the temporary window.
			select {
			case <-ctx.Done():
				_ = cmd.Process.Kill()
				<-exited
				return nil, ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
			if settled, err := browserCookies(ctx, conn, id+1); err == nil {
				if got2, missing2 := pick(settled); len(missing2) == 0 {
					got = got2
				}
			}
			_ = send(ctx, conn, id+2, "Browser.close") // closes the window; the profile is deleted after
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

// Names lists the cookies pairing uses: the ones it needs, then the ones it takes if they're
// there. The browser extension reads the same ones.
func Names() (needed, extra []string) {
	for _, spec := range required {
		needed = append(needed, spec.name)
	}
	for _, spec := range optional {
		extra = append(extra, spec.name)
	}
	return needed, extra
}

// FromCookies takes the cookies pairing uses from a list of names and values, which is what the
// browser extension sends. Anything else in the list is dropped.
func FromCookies(all map[string]string) (map[string]string, error) {
	got := map[string]string{}
	var missing []string
	for _, spec := range required {
		if v := all[spec.name]; cookieValueOK(v) {
			got[spec.name] = v
		} else {
			missing = append(missing, spec.name)
		}
	}
	for _, spec := range optional {
		if v := all[spec.name]; cookieValueOK(v) {
			got[spec.name] = v
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the sign-in is missing the %s cookie(s)", strings.Join(missing, ", "))
	}
	return got, nil
}

// cookieValueOK reports whether v can be a cookie's value (RFC 6265), so it can't smuggle
// anything else into a request.
func cookieValueOK(v string) bool {
	if v == "" || len(v) > 4096 {
		return false
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case c <= ' ', c >= 0x7f, c == '"', c == ',', c == ';', c == '\\':
			return false
		}
	}
	return true
}

var (
	curlCookieFlag   = regexp.MustCompile(`(?is)(?:^|\s)(?:-b|--cookie)\s+(?:\$?'([^']*)'|"([^"]*)")`)
	curlCookieHeader = regexp.MustCompile(`(?is)(?:-H|--header)\s+(?:\$?'cookie:\s*([^']*)'|"cookie:\s*([^"]*)")`)
	rawCookieHeader  = regexp.MustCompile(`(?im)^\s*cookie:\s*(.+)$`)
)

// FromPaste takes the cookies out of a pasted "Copy as cURL" (or "Copy all as cURL", which holds
// several requests), a raw Cookie header, or a plain "name=value; name=value" list. With several
// requests it uses the first one carrying everything pairing needs.
func FromPaste(text string) (map[string]string, error) {
	if strings.Contains(text, `^"`) { // Windows "Copy as cURL (cmd)" escapes with carets
		text = strings.NewReplacer(`^"`, `"`, "^\r\n", "\n", "^\n", "\n", "^^", "^", "^%", "%").Replace(text)
	}
	text = stripPasteMarkers(text)
	var headers []string
	for _, re := range []*regexp.Regexp{curlCookieFlag, curlCookieHeader, rawCookieHeader} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			headers = append(headers, strings.Join(m[1:], ""))
		}
	}
	if len(headers) == 0 && strings.Contains(text, "=") && !strings.Contains(text, "curl ") {
		headers = append(headers, text)
	}
	if len(headers) == 0 {
		return nil, errors.New("couldn't find any cookies in what was copied. In the Network tab, tick " +
			"\"Disable cache\", reload, and copy again (or use Copy > Copy all as cURL)")
	}
	var bestMissing []string
	for _, header := range headers {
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
		if len(missing) == 0 {
			return got, nil
		}
		if bestMissing == nil || len(missing) < len(bestMissing) {
			bestMissing = missing
		}
	}
	return nil, fmt.Errorf("the copied request is missing the %s cookie(s). Copy a request to messages.google.com "+
		"while signed in (reload https://messages.google.com/web/config with the Network tab open)",
		strings.Join(bestMissing, ", "))
}

// ----- using the person's own browser -----------------------------------------------------------

// ErrCancelled is returned when the person presses Ctrl-C while pasting.
var ErrCancelled = errors.New("cancelled")

// ErrNoClipboard means no clipboard tool was found (Linux without wl-paste/xclip/xsel).
var ErrNoClipboard = errors.New("no clipboard tool found")

// OpenURL opens url in the default browser, as a normal tab.
func OpenURL(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}

type clipMode int

const (
	clipRead clipMode = iota
	clipWrite
	clipClear
)

func clipboardCommand(mode clipMode) (*exec.Cmd, error) {
	switch runtime.GOOS {
	case "darwin":
		if mode == clipRead {
			return exec.Command("pbpaste"), nil
		}
		return exec.Command("pbcopy"), nil
	case "windows":
		script := map[clipMode]string{clipRead: "Get-Clipboard -Raw", clipWrite: "$input | Set-Clipboard",
			clipClear: "Set-Clipboard -Value ' '"}[mode]
		return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script), nil
	}
	tools := map[clipMode][][]string{
		clipRead:  {{"wl-paste", "--no-newline"}, {"xclip", "-selection", "clipboard", "-o"}, {"xsel", "--clipboard", "--output"}},
		clipWrite: {{"wl-copy"}, {"xclip", "-selection", "clipboard", "-i"}, {"xsel", "--clipboard", "--input"}},
		clipClear: {{"wl-copy", "--clear"}, {"xclip", "-selection", "clipboard", "-i"}, {"xsel", "--clipboard", "--clear"}},
	}[mode]
	for _, t := range tools {
		if p, err := exec.LookPath(t[0]); err == nil {
			return exec.Command(p, t[1:]...), nil
		}
	}
	return nil, ErrNoClipboard
}

// ReadClipboard returns the clipboard's text.
func ReadClipboard() (string, error) {
	cmd, err := clipboardCommand(clipRead)
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	return string(out), err
}

// WriteClipboard puts text on the clipboard.
func WriteClipboard(text string) error {
	cmd, err := clipboardCommand(clipWrite)
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// ClearClipboard empties the clipboard so a copied sign-in doesn't linger there.
func ClearClipboard() error {
	cmd, err := clipboardCommand(clipClear)
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader("")
	return cmd.Run()
}

// ReadHiddenPaste reads a pasted block from the terminal without showing it (it holds a
// sign-in) and without the 1,024-character line limit terminals apply in normal mode. It stops at
// the end of a curl command, at an empty line, or on Ctrl-D.
func ReadHiddenPaste() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		data, err := io.ReadAll(os.Stdin)
		return string(data), err
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, old)
	var all, line strings.Builder
	var prev byte
	buf := make([]byte, 8192)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return all.String() + line.String(), err
		}
		for _, ch := range buf[:n] {
			switch {
			case ch == 3: // Ctrl-C
				return "", ErrCancelled
			case ch == 4: // Ctrl-D
				return all.String() + line.String(), nil
			case ch == '\n' && prev == '\r': // a CRLF pair is one line break
			case ch == '\r' || ch == '\n':
				l := stripPasteMarkers(line.String())
				line.Reset()
				all.WriteString(l)
				all.WriteByte('\n')
				so := strings.TrimSpace(stripPasteMarkers(all.String()))
				if strings.TrimSpace(l) == "" && so != "" {
					return all.String(), nil
				}
				end := strings.TrimRight(l, " \t")
				if strings.HasPrefix(so, "curl") && !strings.HasSuffix(end, `\`) && !strings.HasSuffix(end, "^") {
					return all.String(), nil
				}
			default:
				line.WriteByte(ch)
			}
			prev = ch
		}
	}
}

func stripPasteMarkers(s string) string {
	return strings.NewReplacer("\x1b[200~", "", "\x1b[201~", "").Replace(s)
}
