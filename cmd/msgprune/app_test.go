package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/adb"
	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/signin"
)

type testApp struct {
	*testing.T
	a   *app
	srv *httptest.Server
}

// newTestApp is the app on the demo phone.
func newTestApp(t *testing.T) *testApp { return startTestApp(t, true) }

func startTestApp(t *testing.T, demo bool) *testApp {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &common{dataDir: t.TempDir(), demo: demo}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() {
		cancel()
		a.jobs.Wait()
		srv.Close()
	})
	return &testApp{T: t, a: a, srv: srv}
}

// call makes an API request with the key; out, if set, gets the JSON answer.
func (ta *testApp) call(method, path string, body any, out any) int {
	ta.Helper()
	var r io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		r = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, ta.srv.URL+path, r)
	req.Header.Set("X-Msgprune-Key", ta.a.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		ta.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			ta.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return res.StatusCode
}

type stateJSON struct {
	Connection       string           `json:"connection"`
	BrowserAvailable bool             `json:"browserAvailable"`
	BrowserName      string           `json:"browserName"`
	DefaultBackupDir string           `json:"defaultBackupDir"`
	Scan             *summary         `json:"scan"`
	USBScan          *adb.ScanSummary `json:"usbScan"`
	Job              *job             `json:"job"`
	SignIn           json.RawMessage  `json:"signIn"`
	Notices          []appNotice      `json:"notices"`
}

// finish waits for the running job and returns it.
func (ta *testApp) finish() stateJSON {
	ta.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var st stateJSON
		ta.call("GET", "/api/state", nil, &st)
		if st.Job != nil && !st.Job.Running {
			return st
		}
		if time.Now().After(deadline) {
			ta.Fatalf("job still running: %+v", st.Job)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAppRefusesRequestsWithoutTheKeyOrFromElsewhere(t *testing.T) {
	ta := newTestApp(t)
	res, err := http.Get(ta.srv.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("no key: got %d", res.StatusCode)
	}
	// Another host name pointing here (DNS rebinding) is refused, even for the page itself.
	req, _ := http.NewRequest("GET", ta.srv.URL+"/", nil)
	req.Host = "evil.example:80"
	if res, err = http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("other host: got %d", res.StatusCode)
	}
	// So is another website's page, even with the key.
	req, _ = http.NewRequest("POST", ta.srv.URL+"/api/stop", strings.NewReader("{}"))
	req.Header.Set("X-Msgprune-Key", ta.a.key)
	req.Header.Set("Origin", "https://evil.example")
	if res, err = http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("other origin: got %d", res.StatusCode)
	}
	// The page itself loads without the key; it holds no data.
	if res, err = http.Get(ta.srv.URL + "/"); err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(page), "app.js") {
		t.Fatalf("page: %d", res.StatusCode)
	}
}

func TestAppScansPreviewsAndDeletes(t *testing.T) {
	ta := newTestApp(t)
	var st stateJSON
	if ta.call("GET", "/api/state", nil, &st) != http.StatusOK || st.Connection != "demo" || st.Scan != nil {
		t.Fatalf("state before scanning: %+v", st)
	}
	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan: %d", code)
	}
	if st = ta.finish(); st.Job.Error != "" || st.Scan == nil || st.Scan.OnPhone.Count == 0 {
		t.Fatalf("after scanning: %+v / %+v", st.Job, st.Scan)
	}
	var rep summary
	ta.call("GET", "/api/report", nil, &rep)
	if len(rep.ByKind) == 0 || len(rep.Convs) == 0 || rep.Deletable.Count == 0 {
		t.Fatalf("report: %+v", rep)
	}

	choice := filterReq{Kinds: []string{"video"}, OlderThan: "2y", Skip: []string{rep.Convs[0].ID}}
	var p previewSummary
	ta.call("POST", "/api/preview", choice, &p)
	if p.Count == 0 {
		t.Fatal("nothing to delete in the demo")
	}
	for _, c := range p.Convs {
		if c.ID == rep.Convs[0].ID {
			t.Fatalf("a skipped conversation is in the preview")
		}
	}

	if code := ta.call("POST", "/api/delete", choice, nil); code != http.StatusBadRequest {
		t.Fatalf("deleting without typing delete: %d", code)
	}
	req := struct {
		filterReq
		Confirm string `json:"confirm"`
	}{choice, "delete"}
	if code := ta.call("POST", "/api/delete", req, nil); code != http.StatusOK {
		t.Fatalf("delete: %d", code)
	}
	st = ta.finish()
	res, _ := json.Marshal(st.Job.Result)
	var dr deleteResult
	_ = json.Unmarshal(res, &dr)
	if st.Job.Error != "" || dr.Deleted != p.Count || dr.Confirmed != p.Count || dr.CheckedBy != "notices" {
		t.Fatalf("delete: %+v / %+v", st.Job, dr)
	}
	var after previewSummary
	ta.call("POST", "/api/preview", choice, &after)
	if after.Count != 0 {
		t.Fatalf("%d left after deleting", after.Count)
	}
}

func TestAppHandsAFreshSignInToTheWaitingRun(t *testing.T) {
	ta := newTestApp(t)
	paste := map[string]string{"signin": "Cookie: SID=sid1; HSID=hsid1; SSID=ssid1; APISID=api1; SAPISID=sapi1; OSID=osid1; __Secure-1PSIDTS=ts1"}
	if code := ta.call("POST", "/api/signin", paste, nil); code != http.StatusConflict {
		t.Fatalf("with nothing waiting: %d", code)
	}
	got := make(chan map[string]string, 1)
	go func() {
		cookies, _ := ta.a.waitForSignIn(context.Background(), true)
		got <- cookies
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var st stateJSON
		ta.call("GET", "/api/state", nil, &st)
		if len(st.SignIn) > 0 && string(st.SignIn) != "null" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the page never heard a sign-in was needed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code := ta.call("POST", "/api/signin", map[string]string{"signin": "not a request"}, nil); code != http.StatusBadRequest {
		t.Fatalf("a bad paste: %d", code)
	}
	if code := ta.call("POST", "/api/signin", paste, nil); code != http.StatusOK {
		t.Fatalf("a good paste: %d", code)
	}
	select {
	case cookies := <-got:
		if cookies["SAPISID"] != "sapi1" {
			t.Fatalf("got %v", cookies)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run never got the sign-in")
	}
}

var extensionCookies = map[string]string{"SID": "sid2", "HSID": "hsid2", "SSID": "ssid2", "APISID": "api2",
	"SAPISID": "sapi2", "OSID": "osid2", "__Secure-1PSIDTS": "ts2", "NID": "not msgprune's business"}

// sealAs locks a sign-in the way the extension does (see extension/helper.js).
func sealAs(t *testing.T, key []byte, origin, instance string, cookies map[string]string, at time.Time) *sealedSignIn {
	t.Helper()
	block, err := aes.NewCipher(helperMAC(key, helperSeal))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]any{"cookies": cookies, "at": at.UnixMilli()})
	data := gcm.Seal(nil, iv, plain, []byte(helperSeal+"\n"+origin+"\n"+instance))
	return &sealedSignIn{IV: base64.StdEncoding.EncodeToString(iv), Data: base64.StdEncoding.EncodeToString(data)}
}

// seal locks a sign-in for the test's own app, as its extension would.
func (ta *testApp) seal(cookies map[string]string) map[string]any {
	return map[string]any{"sealed": sealAs(ta.T, ta.a.ext.key, ta.a.origin(), ta.a.instance, cookies, time.Now())}
}

// The browser extension hands the sign-in over locked, instead of a pasted request.
func TestAppTakesTheSignInFromTheExtension(t *testing.T) {
	ta := startTestApp(t, false)
	got := make(chan map[string]string, 1)
	go func() {
		cookies, _ := ta.a.waitForSignIn(context.Background(), true)
		got <- cookies
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var st stateJSON
		ta.call("GET", "/api/state", nil, &st)
		if len(st.SignIn) > 0 && string(st.SignIn) != "null" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the page never heard a sign-in was needed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	a := ta.a
	otherKey := bytes.Repeat([]byte{7}, 32)
	refused := map[string]*sealedSignIn{
		"locked with another msgprune's key": sealAs(t, otherKey, a.origin(), a.instance, extensionCookies, time.Now()),
		"locked for another address":         sealAs(t, a.ext.key, "http://127.0.0.1:1", a.instance, extensionCookies, time.Now()),
		"locked for another run":             sealAs(t, a.ext.key, a.origin(), strings.Repeat("f", 32), extensionCookies, time.Now()),
		"locked an hour ago":                 sealAs(t, a.ext.key, a.origin(), a.instance, extensionCookies, time.Now().Add(-time.Hour)),
		"not locked at all":                  {IV: "AAAAAAAAAAAAAAAA", Data: base64.StdEncoding.EncodeToString([]byte(`{"cookies":{}}`))},
		"missing a cookie":                   sealAs(t, a.ext.key, a.origin(), a.instance, map[string]string{"SID": "only this one"}, time.Now()),
	}
	for what, sealed := range refused {
		var bad struct{ Error string }
		if code := ta.call("POST", "/api/signin", map[string]any{"sealed": sealed}, &bad); code != http.StatusBadRequest || bad.Error == "" {
			t.Fatalf("a sign-in %s: %d %q", what, code, bad.Error)
		}
		if strings.Contains(bad.Error, "sapi2") || strings.Contains(bad.Error, "only this one") {
			t.Fatalf("the error for a sign-in %s gives a cookie away: %q", what, bad.Error)
		}
	}
	// The sign-in in the clear isn't taken: only the extension's locked form is.
	if code := ta.call("POST", "/api/signin", map[string]any{"cookies": extensionCookies}, nil); code != http.StatusBadRequest {
		t.Fatalf("an unlocked sign-in: %d", code)
	}
	var ok struct{ Used string }
	if code := ta.call("POST", "/api/signin", ta.seal(extensionCookies), &ok); code != http.StatusOK || ok.Used != "run" {
		t.Fatalf("the extension's sign-in: %d %+v", code, ok)
	}
	select {
	case cookies := <-got:
		if cookies["SAPISID"] != "sapi2" || len(cookies) != 7 {
			t.Fatalf("got %v", cookies)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run never got the sign-in")
	}
}

// Not the demo: msgprune writes the extension's folder, with a key, and tells the page where it is.
func TestAppSetsUpTheExtension(t *testing.T) {
	ta := startTestApp(t, false)
	var st struct {
		Connection string
		Instance   string
		Extension  extensionInfo
	}
	var raw map[string]json.RawMessage
	if code := ta.call("GET", "/api/state", nil, &st); code != http.StatusOK || st.Connection != "none" {
		t.Fatalf("state: %d %+v", code, st)
	}
	// The ID follows from the key in the manifest. Changing either makes it a different extension
	// to browsers: everyone would have to add it again, and Allow it again.
	if len(st.Extension.IDs) != 1 || st.Extension.IDs[0] != "pjiheoibnkkcbicfneaemjeblnllklln" {
		t.Fatalf("extension IDs: %v", st.Extension.IDs)
	}
	if len(st.Instance) != 32 || st.Instance == ta.a.key[:32] {
		t.Fatalf("instance: %q", st.Instance)
	}
	if st.Extension.Path != filepath.Join(ta.a.c.dir(), "extension") {
		t.Fatalf("extension folder: %q", st.Extension.Path)
	}
	for _, name := range []string{"manifest.json", "background.js", "helper.js", "approve.html", "icons/128.png"} {
		want, err := extensionFiles.ReadFile("extension/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(st.Extension.Path, filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s wasn't written as it is: %v", name, err)
		}
	}
	// A folder that's there already is left alone, except for files that differ.
	manifest := filepath.Join(st.Extension.Path, "manifest.json")
	before, _ := os.Stat(manifest)
	if err := os.WriteFile(filepath.Join(st.Extension.Path, "helper.js"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installExtension(st.Extension.Path); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(manifest)
	helper, _ := os.ReadFile(filepath.Join(st.Extension.Path, "helper.js"))
	if !after.ModTime().Equal(before.ModTime()) || string(helper) == "old" {
		t.Fatal("installExtension should rewrite exactly the files that differ")
	}

	// The key is in the folder for the extension to read, stays the same from run to run, isn't
	// part of the source, and the page is never told it.
	keyFile := filepath.Join(st.Extension.Path, "install.json")
	info, err := os.Stat(keyFile)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("the key file: %v %v", info, err)
	}
	if again, err := installKey(st.Extension.Path); err != nil || !bytes.Equal(again, ta.a.ext.key) || len(again) != 32 {
		t.Fatalf("the key changed between runs: %v", err)
	}
	if _, err := extensionFiles.ReadFile("extension/install.json"); err == nil {
		t.Fatal("a key is part of the source")
	}
	ta.call("GET", "/api/state", nil, &raw)
	if strings.Contains(string(raw["extension"]), base64.StdEncoding.EncodeToString(ta.a.ext.key)) || strings.Contains(string(raw["extension"]), "key") {
		t.Fatalf("the page is told the key: %s", raw["extension"])
	}
	// A damaged key file gets a new key, so the folder works again (once it's added again).
	if err := os.WriteFile(keyFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fresh, err := installKey(st.Extension.Path); err != nil || len(fresh) != 32 || bytes.Equal(fresh, ta.a.ext.key) {
		t.Fatalf("a damaged key file: %v", err)
	}

	// msgprune answers the extension's challenge for its own address and run, and nothing else.
	var proved struct{ Proof string }
	nonce := "00112233445566778899aabb"
	if code := ta.call("POST", "/api/extension/prove", map[string]string{"nonce": nonce}, &proved); code != http.StatusOK {
		t.Fatalf("prove: %d", code)
	}
	want := hex.EncodeToString(helperMAC(ta.a.ext.key, helperProof+"\n"+ta.a.origin()+"\n"+ta.a.instance+"\n"+nonce))
	if proved.Proof != want {
		t.Fatalf("proof: %q, want %q", proved.Proof, want)
	}
	for _, bad := range []string{"", "not hex", nonce + "\n" + ta.a.origin(), strings.Repeat("a", 100)} {
		if code := ta.call("POST", "/api/extension/prove", map[string]string{"nonce": bad}, nil); code != http.StatusBadRequest {
			t.Fatalf("a challenge of %q: %d", bad, code)
		}
	}

	var shown string
	old := revealFolder
	revealFolder = func(dir string) error { shown = dir; return nil }
	defer func() { revealFolder = old }()
	if code := ta.call("POST", "/api/extension/show", map[string]string{}, nil); code != http.StatusOK || shown != st.Extension.Path {
		t.Fatalf("show the folder: %d, %q", code, shown)
	}

	// With no pairing, a sign-in from the extension has nothing to keep fresh, and a broken one
	// doesn't start a pairing.
	if code := ta.call("POST", "/api/signin", ta.seal(extensionCookies), nil); code != http.StatusConflict {
		t.Fatalf("a fresh sign-in with no pairing: %d", code)
	}
	if code := ta.call("POST", "/api/connect", ta.seal(map[string]string{"SID": "x"}), nil); code != http.StatusBadRequest {
		t.Fatalf("connecting with an incomplete sign-in: %d", code)
	}
	var job stateJSON
	if ta.call("GET", "/api/state", nil, &job); job.Job != nil {
		t.Fatalf("a job started: %+v", job.Job)
	}
}

// The demo phone has no sign-in, so the page isn't told about an extension.
func TestDemoHasNoExtension(t *testing.T) {
	ta := newTestApp(t)
	var st map[string]json.RawMessage
	ta.call("GET", "/api/state", nil, &st)
	if _, ok := st["extension"]; ok {
		t.Fatal("the demo offers the extension")
	}
	if _, err := os.Stat(filepath.Join(ta.a.c.dir(), "extension")); err == nil {
		t.Fatal("the demo wrote the extension's folder")
	}
	sealed := map[string]any{"sealed": sealAs(t, bytes.Repeat([]byte{1}, 32), ta.a.origin(), ta.a.instance, extensionCookies, time.Now())}
	if code := ta.call("POST", "/api/signin", sealed, nil); code != http.StatusBadRequest {
		t.Fatalf("a locked sign-in for the demo phone: %d", code)
	}
	if code := ta.call("POST", "/api/extension/prove", map[string]string{"nonce": "00112233445566778899aabb"}, nil); code != http.StatusNotFound {
		t.Fatalf("a challenge for the demo phone: %d", code)
	}
}

// msgprune and the extension agree on the key's use: the real helper.js (run by Node, against a
// stand-in for Chrome) accepts msgprune's proof, and msgprune unlocks what it hands over.
func TestExtensionAndAppUnderstandEachOther(t *testing.T) {
	node := nodeForTests(t)
	ta := startTestApp(t, false)
	a := ta.a
	hand := func(key []byte) (known bool, handed struct {
		OK     bool
		Sealed *sealedSignIn
		Print  string
	}) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "extension", "handover.mjs"),
			base64.StdEncoding.EncodeToString(key), a.origin(), a.instance)
		cmd.Stderr = os.Stderr
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(out)
		if !lines.Scan() {
			t.Fatal("the helper set no challenge")
		}
		var proved struct{ Proof string }
		if code := ta.call("POST", "/api/extension/prove", map[string]string{"nonce": lines.Text()}, &proved); code != http.StatusOK {
			t.Fatalf("prove: %d", code)
		}
		fmt.Fprintln(in, proved.Proof)
		if !lines.Scan() {
			t.Fatal("the helper didn't answer")
		}
		var res struct {
			Known  struct{ OK bool }
			Handed *json.RawMessage
		}
		if err := json.Unmarshal(lines.Bytes(), &res); err != nil {
			t.Fatalf("%v: %s", err, lines.Text())
		}
		if res.Handed != nil {
			_ = json.Unmarshal(*res.Handed, &handed)
		}
		_ = cmd.Wait()
		return res.Known.OK, handed
	}

	known, handed := hand(a.ext.key)
	if !known || !handed.OK || handed.Sealed == nil || len(handed.Print) != 64 {
		t.Fatalf("with msgprune's key: known=%v handed=%+v", known, handed)
	}
	cookies, err := a.ext.open(*handed.Sealed, a.origin(), a.instance, time.Now())
	if err != nil || cookies["SAPISID"] != "sapisid" || cookies["OSID"] != "osid" || len(cookies) != 7 {
		t.Fatalf("unlocking what the helper handed over: %v %v", cookies, err)
	}
	if _, err := a.ext.open(*handed.Sealed, a.origin(), strings.Repeat("f", 32), time.Now()); err == nil {
		t.Fatal("unlocked a sign-in that was for another run")
	}
	// An extension set up by another msgprune (another key) doesn't accept this one's proof.
	if known, handed := hand(bytes.Repeat([]byte{9}, 32)); known || handed.OK {
		t.Fatalf("with another msgprune's key: known=%v handed=%+v", known, handed)
	}
}

// The extension reads the same cookies msgprune pairs with.
func TestExtensionReadsTheCookiesPairingUses(t *testing.T) {
	source, err := extensionFiles.ReadFile("extension/helper.js")
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(string(source), "export const COOKIES = [")
	helper, _, closed := strings.Cut(list, "];")
	if !found || !closed {
		t.Fatal("helper.js has no list of cookies")
	}
	needed, extra := signin.Names()
	for _, name := range needed {
		if !strings.Contains(string(helper), `{ name: "`+name+`", `) || !strings.Contains(string(helper), `name: "`+name+`", domain: `) {
			t.Errorf("the extension doesn't read %s", name)
		}
	}
	for _, name := range extra {
		if !strings.Contains(string(helper), `{ name: "`+name+`", domain: "google.com", needed: false }`) {
			t.Errorf("the extension doesn't read %s as optional", name)
		}
	}
	if n := strings.Count(string(helper), "{ name: "); n != len(needed)+len(extra) {
		t.Errorf("the extension reads %d cookies, msgprune uses %d", n, len(needed)+len(extra))
	}
}

// nodeForTests finds a Node that can run the extension's code as a browser would (it needs fetch
// and Web Crypto, so Node 20 or later), or skips the test.
func nodeForTests(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node isn't installed")
	}
	check := `process.exit(typeof fetch === "function" && globalThis.crypto && crypto.subtle ? 0 : 1)`
	if exec.Command(node, "-e", check).Run() != nil {
		t.Skip("this Node is too old to run the extension's code")
	}
	return node
}

// The extension's own rules are tested in JavaScript; run those too where Node is installed.
func TestExtensionHelper(t *testing.T) {
	node := nodeForTests(t)
	out, err := exec.Command(node, "--test", filepath.Join("testdata", "extension", "helper.test.mjs")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestAppOfflineFakeBackendSmoke(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	confirm := make(chan struct{})
	const totalMsgs = 105
	msgs := make([]gm.Message, totalMsgs)
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < totalMsgs; i++ {
		msgs[i] = gm.Message{
			ID:             fmt.Sprintf("m%03d", i),
			ConversationID: "c1",
			Time:           base.Add(time.Duration(i) * time.Minute),
			OnPhone:        true,
			Media:          []gm.Media{{ID: fmt.Sprintf("med%03d", i), MimeType: "video/mp4", Size: 10_000_000, Key: []byte{1}}},
		}
	}
	phone := gm.NewFake([]gm.Conversation{{ID: "c1", Name: "Alice"}}, msgs)
	phone.FailMessagesAfter = 1
	phone.MessagesErr = gm.ErrSignInEnded

	fb := &gm.FakeBackend{
		Account:   "alice@example.com",
		Emoji:     "🐙",
		ConfirmCh: confirm,
		Phone:     phone,
	}
	c := &common{dataDir: t.TempDir(), backend: fb}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() {
		cancel()
		a.jobs.Wait()
		srv.Close()
	})
	ta := &testApp{T: t, a: a, srv: srv}

	var st stateJSON
	ta.call("GET", "/api/state", nil, &st)
	if st.Connection != "none" {
		t.Fatalf("initial connection = %q", st.Connection)
	}

	paste := map[string]string{"signin": "Cookie: SID=sid1; HSID=hsid1; SSID=ssid1; APISID=api1; SAPISID=sapi1; OSID=osid1; __Secure-1PSIDTS=ts1"}
	if code := ta.call("POST", "/api/connect", paste, nil); code != http.StatusOK {
		t.Fatalf("connect: %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ta.call("GET", "/api/state", nil, &st)
		if st.Job != nil && st.Job.Emoji == "🐙" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("emoji never appeared: %+v", st.Job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(confirm)
	st = ta.finish()
	if st.Job.Error != "" {
		t.Fatalf("pair job failed: %+v", st.Job)
	}

	ta.call("GET", "/api/state", nil, &st)
	if st.Connection != "paired" {
		t.Fatalf("connection after pair = %q", st.Connection)
	}

	// Start scan -> hits FailMessagesAfter=1 (ErrSignInEnded) -> app prompts for sign-in -> recover & finish.
	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan: %d", code)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		ta.call("GET", "/api/state", nil, &st)
		if len(st.SignIn) > 0 && string(st.SignIn) != "null" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("mid-run signIn never requested: %+v", st.Job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Clear scan fault before handing fresh cookies.
	phone.SetMessagesFault(0, nil)
	paste2 := map[string]string{"signin": "Cookie: SID=sid2; HSID=hsid2; SSID=ssid2; APISID=api2; SAPISID=sapi2; OSID=osid2; __Secure-1PSIDTS=ts2"}
	if code := ta.call("POST", "/api/signin", paste2, nil); code != http.StatusOK {
		t.Fatalf("mid-run signin: %d", code)
	}
	st = ta.finish()
	if st.Job.Error != "" || st.Scan == nil || st.Scan.Deletable.Count != totalMsgs {
		t.Fatalf("scan after mid-run refresh: job=%+v scan=%+v", st.Job, st.Scan)
	}

	// Verify Unpair via backend works cleanly.
	if err := fb.Unpair(context.Background(), c.path("session.json"), zerolog.Nop()); err != nil {
		t.Fatalf("Unpair: %v", err)
	}
	ta.call("GET", "/api/state", nil, &st)
	if st.Connection != "none" {
		t.Fatalf("connection after unpair = %q", st.Connection)
	}
}

func TestAppReportFullListRichFiltersBackupAndAlreadyGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	convs := make([]gm.Conversation, 35)
	var msgs []gm.Message
	base := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 35; i++ {
		id := fmt.Sprintf("c%02d", i+1)
		convs[i] = gm.Conversation{ID: id, Name: fmt.Sprintf("Chat %02d", i+1), Pinned: i == 0, IsGroup: i == 1}
		msg := gm.Message{
			ID:             fmt.Sprintf("m%02d", i+1),
			ConversationID: id,
			Time:           base.Add(time.Duration(i) * 24 * time.Hour),
			OnPhone:        true,
			Outgoing:       i%2 == 0,
			Kind:           "rcs",
			Media:          []gm.Media{{ID: fmt.Sprintf("med%02d", i+1), MimeType: "video/mp4", Size: 1024, Key: []byte{1}}},
		}
		if i == 2 {
			msg.Kind = "mms"
		}
		if i == 34 {
			msg.Media[0].Key = nil // missing key
		}
		msgs = append(msgs, msg)
	}
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:           "alice@example.com",
		FastTimers:        true,
		AlreadyGoneMsgIDs: []string{"m03"},
		Convs:             convs,
		Msgs:              msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan: %d", code)
	}
	if st := ta.finish(); st.Job.Error != "" {
		t.Fatalf("scan failed: %+v", st.Job)
	}

	var rep summary
	ta.call("GET", "/api/report", nil, &rep)
	if len(rep.Convs) != 35 {
		t.Fatalf("report returned %d convs; want all 35 (no 30 cap)", len(rep.Convs))
	}

	saveDir := filepath.Join(t.TempDir(), "backups")
	var p previewSummary
	if code := ta.call("POST", "/api/preview", filterReq{
		Kinds:      []string{"video"},
		Only:       []string{"c35"},
		SaveTo:     saveDir,
		OlderThan:  "custom",
		Before:     "2025-01-01",
		SkipPinned: true,
	}, &p); code != http.StatusOK {
		t.Fatalf("preview missing-key: %d", code)
	}
	if p.Count != 1 || p.Backup == nil || p.Backup.MissingKey != 1 || p.Backup.Warning == "" {
		t.Fatalf("unexpected BackupPlan preview: %+v", p)
	}

	// Delete m03 (alreadyGone) + m04 (saved + deleted) using Only + SaveTo.
	delReq := struct {
		filterReq
		Confirm string `json:"confirm"`
	}{
		filterReq: filterReq{
			Kinds:  []string{"video"},
			Only:   []string{"c03", "c04"},
			SaveTo: saveDir,
		},
		Confirm: "delete",
	}
	if code := ta.call("POST", "/api/delete", delReq, nil); code != http.StatusOK {
		t.Fatalf("delete: %d", code)
	}
	st := ta.finish()
	raw, _ := json.Marshal(st.Job.Result)
	var dr deleteResult
	_ = json.Unmarshal(raw, &dr)
	if st.Job.Error != "" || dr.AlreadyGone != 1 || dr.Deleted != 1 || dr.Saved != 2 {
		t.Fatalf("unexpected deleteResult: job=%+v dr=%+v", st.Job, dr)
	}
}

func TestAppMidRunInvalidSignInRetryAndUnpairAndWrongAccount(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	msgs := make([]gm.Message, 105)
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 105; i++ {
		msgs[i] = gm.Message{
			ID:             fmt.Sprintf("m%03d", i),
			ConversationID: "c1",
			Time:           base.Add(time.Duration(i) * time.Minute),
			OnPhone:        true,
			Media:          []gm.Media{{ID: fmt.Sprintf("med%03d", i), MimeType: "video/mp4", Size: 100, Key: []byte{1}}},
		}
	}
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:           "alice@example.com",
		RejectedCookies:   map[string]bool{"bad": true},
		AccountByCookie:   map[string]string{"other": "bob@example.com"},
		FailMessagesAfter: 1,
		MessagesErr:       "sign_in_ended",
		FastTimers:        true,
		Convs:             []gm.Conversation{{ID: "c1", Name: "Alice"}},
		Msgs:              msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "good1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan: %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	var st stateJSON
	for {
		ta.call("GET", "/api/state", nil, &st)
		if len(st.SignIn) > 0 && string(st.SignIn) != "null" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("signIn never requested")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Unpair while job running must fail with 409 Conflict.
	if code := ta.call("POST", "/api/unpair", map[string]any{}, nil); code != http.StatusConflict {
		t.Fatalf("unpair while busy = %d; want 409", code)
	}

	// Rejected cookies -> 400 Bad Request, signIn remains open, job stays running!
	badPaste := map[string]string{"signin": "Cookie: SID=bad; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"}
	var errResp struct{ Error string }
	if code := ta.call("POST", "/api/signin", badPaste, &errResp); code != http.StatusBadRequest || errResp.Error == "" {
		t.Fatalf("rejected mid-run signin = (%d, %+v); want 400", code, errResp)
	}
	ta.call("GET", "/api/state", nil, &st)
	if len(st.SignIn) == 0 || string(st.SignIn) == "null" || st.Job == nil || !st.Job.Running {
		t.Fatalf("job or signIn aborted after invalid retry: %+v", st)
	}

	// Wrong-account cookies -> 400 Bad Request, signIn remains open, job stays running!
	otherPaste := map[string]string{"signin": "Cookie: SID=other; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"}
	if code := ta.call("POST", "/api/signin", otherPaste, &errResp); code != http.StatusBadRequest || !strings.Contains(errResp.Error, "bob@example.com") {
		t.Fatalf("wrong-account mid-run signin = (%d, %+v); want 400", code, errResp)
	}

	// Valid cookies -> 200 OK, RefreshSignIn clears ErrSignInEnded on Phone, scan completes.
	goodPaste := map[string]string{"signin": "Cookie: SID=good2; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"}
	if code := ta.call("POST", "/api/signin", goodPaste, nil); code != http.StatusOK {
		t.Fatalf("valid mid-run signin = %d", code)
	}
	st = ta.finish()
	if st.Job.Error != "" || st.Scan == nil || st.Scan.Deletable.Count != 105 {
		t.Fatalf("scan after retry = job:%+v scan:%+v", st.Job, st.Scan)
	}

	// Wrong-account connect with again=false must fail with ErrWrongAccount instead of overwriting pairing.
	if code := ta.call("POST", "/api/connect", map[string]any{"signin": otherPaste["signin"], "again": false}, nil); code != http.StatusOK {
		t.Fatalf("connect start = %d", code)
	}
	st = ta.finish()
	if !strings.Contains(st.Job.Error, "bob@example.com") {
		t.Fatalf("expected ErrWrongAccount on connect without again, got job=%+v", st.Job)
	}

	// Unpair via API clears connection and keeper.
	if code := ta.call("POST", "/api/unpair", map[string]any{}, nil); code != http.StatusOK {
		t.Fatalf("unpair = %d", code)
	}
	ta.call("GET", "/api/state", nil, &st)
	if st.Connection != "none" {
		t.Fatalf("connection after unpair = %q; want none", st.Connection)
	}
	if c.signIn.latest() != nil {
		t.Fatal("expected keeper cookies cleared after unpair")
	}

	// Demo mode unpair -> 400.
	demoApp := newTestApp(t)
	if code := demoApp.call("POST", "/api/unpair", map[string]any{}, nil); code != http.StatusBadRequest {
		t.Fatalf("demo unpair = %d; want 400", code)
	}
}

func TestAppOnlyModeEmptyWhitespaceAndInvalidConvMode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{
		{ID: "c1", Name: "Alice"},
		{ID: "c2", Name: "Bob"},
	}
	msgs := []gm.Message{
		{
			ID:             "m1",
			ConversationID: "c1",
			Time:           base,
			OnPhone:        true,
			Media:          []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 100, Key: []byte{1}}},
		},
		{
			ID:             "m2",
			ConversationID: "c2",
			Time:           base.Add(time.Minute),
			OnPhone:        true,
			Media:          []gm.Media{{ID: "med2", MimeType: "video/mp4", Size: 200, Key: []byte{1}}},
		},
	}
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account: "alice@example.com",
		Convs:   convs,
		Msgs:    msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "good1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan: %d", code)
	}
	if st := ta.finish(); st.Job.Error != "" {
		t.Fatalf("scan failed: %+v", st.Job)
	}

	emptyOnlyCases := []struct {
		name     string
		convMode string
		only     []string
	}{
		{name: "only empty slice", convMode: "only", only: []string{}},
		{name: "only empty string", convMode: "only", only: []string{""}},
		{name: "only whitespace string", convMode: "only", only: []string{"   ", "\t"}},
		{name: "unset convMode with empty only string", convMode: "", only: []string{""}},
	}
	for _, tc := range emptyOnlyCases {
		q := filterReq{Kinds: []string{"video"}, ConvMode: tc.convMode, Only: tc.only}
		var p previewSummary
		if code := ta.call("POST", "/api/preview", q, &p); code != http.StatusOK {
			t.Fatalf("%s preview status = %d; want 200", tc.name, code)
		}
		if p.Count != 0 {
			t.Fatalf("%s preview count = %d; want 0 (must not match all conversations)", tc.name, p.Count)
		}

		delReq := struct {
			filterReq
			Confirm string `json:"confirm"`
		}{filterReq: q, Confirm: "delete"}
		var errResp struct{ Error string }
		if code := ta.call("POST", "/api/delete", delReq, &errResp); code != http.StatusBadRequest || errResp.Error == "" {
			t.Fatalf("%s delete = (%d, %+v); want 400", tc.name, code, errResp)
		}
	}

	// Unknown convMode must be rejected with 400 on both preview and delete.
	badMode := filterReq{Kinds: []string{"video"}, ConvMode: "bogus"}
	if code := ta.call("POST", "/api/preview", badMode, nil); code != http.StatusBadRequest {
		t.Fatalf("bogus convMode preview = %d; want 400", code)
	}
	if code := ta.call("POST", "/api/delete", struct {
		filterReq
		Confirm string `json:"confirm"`
	}{badMode, "delete"}, nil); code != http.StatusBadRequest {
		t.Fatalf("bogus convMode delete = %d; want 400", code)
	}

	// Mixing a valid ID with an empty string selects only that valid conversation.
	var p previewSummary
	if code := ta.call("POST", "/api/preview", filterReq{
		Kinds:    []string{"video"},
		ConvMode: "only",
		Only:     []string{"c1", " "},
	}, &p); code != http.StatusOK || p.Count != 1 {
		t.Fatalf("c1 + blank preview = (%d, count=%d); want (200, 1)", code, p.Count)
	}
}

type blockingUnpairBackend struct {
	*gm.FakeBackend
	mu            sync.Mutex
	unpairEntered chan struct{}
	unpairRelease chan struct{}
	checkEntered  chan struct{}
	checkRelease  chan struct{}
}

func (b *blockingUnpairBackend) Unpair(ctx context.Context, sessionPath string, log zerolog.Logger) error {
	b.mu.Lock()
	entered, release := b.unpairEntered, b.unpairRelease
	b.unpairEntered, b.unpairRelease = nil, nil
	b.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if release != nil {
		<-release
	}
	return b.FakeBackend.Unpair(ctx, sessionPath, log)
}

func (b *blockingUnpairBackend) CheckSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error) {
	b.mu.Lock()
	entered, release := b.checkEntered, b.checkRelease
	b.checkEntered, b.checkRelease = nil, nil
	b.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if release != nil {
		<-release
	}
	return b.FakeBackend.CheckSignIn(ctx, sessionPath, log, cookies)
}

func TestAppUnpairSerializesConcurrentJobsAndKeepSignIn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:    "alice@example.com",
		FastTimers: true,
		Convs:      []gm.Conversation{{ID: "c1", Name: "Alice"}},
		Msgs: []gm.Message{{
			ID: "m1", ConversationID: "c1", Time: time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC),
			OnPhone: true, Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 100, Key: []byte{1}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	unpairEntered := make(chan struct{})
	unpairRelease := make(chan struct{})
	blk := &blockingUnpairBackend{
		FakeBackend:   fb,
		unpairEntered: unpairEntered,
		unpairRelease: unpairRelease,
	}
	c := &common{dataDir: fb.StateDir, backend: blk, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	// Part A: Unpair in flight blocks scan, delete, connect, second unpair, and background signin with 409.
	unpairCodeCh := make(chan int, 1)
	go func() {
		unpairCodeCh <- ta.call("POST", "/api/unpair", map[string]any{}, nil)
	}()
	<-unpairEntered

	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusConflict {
		t.Fatalf("scan during unpair = %d; want 409", code)
	}
	if code := ta.call("POST", "/api/delete", map[string]any{
		"kinds": []string{"video"}, "confirm": "delete",
	}, nil); code != http.StatusConflict {
		t.Fatalf("delete during unpair = %d; want 409", code)
	}
	paste := map[string]string{"signin": "Cookie: SID=sid2; HSID=h; SSID=s; APISID=a; SAPISID=sa; OSID=o"}
	if code := ta.call("POST", "/api/connect", paste, nil); code != http.StatusConflict {
		t.Fatalf("connect during unpair = %d; want 409", code)
	}
	if code := ta.call("POST", "/api/unpair", map[string]any{}, nil); code != http.StatusConflict {
		t.Fatalf("concurrent second unpair = %d; want 409", code)
	}
	if code := ta.call("POST", "/api/signin", ta.seal(extensionCookies), nil); code != http.StatusConflict {
		t.Fatalf("keepSignIn during unpair = %d; want 409", code)
	}

	close(unpairRelease)
	if code := <-unpairCodeCh; code != http.StatusOK {
		t.Fatalf("first unpair = %d; want 200", code)
	}

	// Part B: keepSignIn in flight (holding keepMu) vs concurrent Unpair -> keepSignIn aborts with 409, unpair succeeds.
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid3"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	checkEntered := make(chan struct{})
	checkRelease := make(chan struct{})
	blk.mu.Lock()
	blk.checkEntered = checkEntered
	blk.checkRelease = checkRelease
	blk.mu.Unlock()

	signinCodeCh := make(chan int, 1)
	go func() {
		signinCodeCh <- ta.call("POST", "/api/signin", ta.seal(extensionCookies), nil)
	}()
	<-checkEntered

	unpair2CodeCh := make(chan int, 1)
	go func() {
		unpair2CodeCh <- ta.call("POST", "/api/unpair", map[string]any{}, nil)
	}()
	// Wait until unpair sets a.unpairing = true before releasing CheckSignIn.
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		unp := a.unpairing
		a.mu.Unlock()
		if unp {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("unpair never entered unpairing state")
		}
		time.Sleep(time.Millisecond)
	}
	close(checkRelease)

	if code := <-signinCodeCh; code != http.StatusConflict {
		t.Fatalf("keepSignIn overlapping with unpair = %d; want 409", code)
	}
	if code := <-unpair2CodeCh; code != http.StatusOK {
		t.Fatalf("unpair after CheckSignIn = %d; want 200", code)
	}
	var st stateJSON
	ta.call("GET", "/api/state", nil, &st)
	if st.Connection != "none" {
		t.Fatalf("connection after unpair = %q; want none", st.Connection)
	}

	// Part C: Race-detector barrier stress between unpair and scan.
	for i := 0; i < 6; i++ {
		if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid4"}, gm.PairCallbacks{}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var uCode, sCode int
		go func() {
			defer wg.Done()
			<-start
			uCode = ta.call("POST", "/api/unpair", map[string]any{}, nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			sCode = ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil)
		}()
		close(start)
		wg.Wait()
		if (uCode != http.StatusOK && uCode != http.StatusConflict) || (sCode != http.StatusOK && sCode != http.StatusConflict) {
			t.Fatalf("round %d unexpected statuses: unpair=%d scan=%d", i, uCode, sCode)
		}
		a.jobs.Wait()
	}
}

func TestAppKeepSignInAndFakeBackendStoreSignIn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:    "alice@example.com",
		FastTimers: true,
		Convs:      []gm.Conversation{{ID: "c1", Name: "Alice"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.StoreSignIn("", map[string]string{"SID": "x"}); !errors.Is(err, gm.ErrNotPaired) {
		t.Fatalf("StoreSignIn when unpaired = %v; want ErrNotPaired", err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	var okResp struct{ Used string }
	if code := ta.call("POST", "/api/signin", ta.seal(extensionCookies), &okResp); code != http.StatusOK || okResp.Used != "saved" {
		t.Fatalf("first keepSignIn = (%d, %+v); want (200, saved)", code, okResp)
	}
	if fb.Cookies["SAPISID"] != "sapi2" {
		t.Fatalf("FakeBackend cookies not updated by StoreSignIn: %v", fb.Cookies)
	}
	if code := ta.call("POST", "/api/signin", ta.seal(extensionCookies), &okResp); code != http.StatusOK || okResp.Used != "same" {
		t.Fatalf("repeat keepSignIn = (%d, %+v); want (200, same)", code, okResp)
	}
}

func TestAppHandleStateSurfacesCorruptInventoryNoticeOnce(t *testing.T) {
	ta := startTestApp(t, false)
	invPath := ta.a.c.path("inventory.json")
	if err := os.WriteFile(invPath, []byte("{not-valid-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var st stateJSON
	if code := ta.call("GET", "/api/state", nil, &st); code != http.StatusOK {
		t.Fatalf("GET /api/state = %d; want 200", code)
	}
	if st.Scan != nil {
		t.Fatalf("expected nil scan on corrupt inventory, got %+v", st.Scan)
	}
	if len(st.Notices) != 1 || !strings.Contains(st.Notices[0].Msg, "inventory.json") {
		t.Fatalf("expected 1 notice mentioning inventory.json, got %+v", st.Notices)
	}
	backups, err := filepath.Glob(invPath + ".corrupt-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 .corrupt-* backup, got %v (%v)", backups, err)
	}

	// Even if a corrupt inventory.json appears again, addNoticeOnce does not spam duplicate notices.
	if err := os.WriteFile(invPath, []byte("{still-corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ta.call("GET", "/api/state", nil, &st); code != http.StatusOK {
		t.Fatalf("second GET /api/state = %d; want 200", code)
	}
	if len(st.Notices) != 1 {
		t.Fatalf("expected deduplicated 1 notice, got %+v", st.Notices)
	}
}

func TestAppConnectQRGeneratesSVGAndClearsOnCompletion(t *testing.T) {
	svg := qrToSVG("https://support.google.com/messages/?p=web_computer#?c=TEST_QR")
	if !strings.HasPrefix(svg, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 `) ||
		!strings.Contains(svg, `shape-rendering="crispEdges"`) ||
		!strings.Contains(svg, `fill="#ffffff"`) ||
		!strings.Contains(svg, `<rect x="`) ||
		!strings.HasSuffix(svg, `</svg>`) {
		t.Fatalf("unexpected QR SVG: %q", svg[:min(len(svg), 200)])
	}
	if qrToSVG("") != "" {
		t.Fatal("empty code should return empty SVG")
	}
	// Verify 4-module quiet zone: no dark rect starts at x < 4 or y < 4.
	reRect := regexp.MustCompile(`<rect x="(\d+)" y="(\d+)" width="(\d+)" height="1"/>`)
	matches := reRect.FindAllStringSubmatch(svg, -1)
	if len(matches) == 0 {
		t.Fatal("QR SVG has no dark rects")
	}
	for _, m := range matches {
		x, _ := strconv.Atoi(m[1])
		y, _ := strconv.Atoi(m[2])
		if x < 4 || y < 4 {
			t.Fatalf("QR dark rect violated 4-module quiet zone: %v", m[0])
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	confirm := make(chan struct{})
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{FastTimers: true})
	if err != nil {
		t.Fatal(err)
	}
	fb.ConfirmCh = confirm
	c := &common{dataDir: fb.StateDir, fakeBackend: true, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	if code := ta.call("POST", "/api/connect/qr", map[string]any{}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/connect/qr = %d; want 200", code)
	}
	var st stateJSON
	deadline := time.Now().Add(5 * time.Second)
	for {
		ta.call("GET", "/api/state", nil, &st)
		if st.Job != nil && st.Job.QRSVG != "" && st.Job.QRAttempt == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("QR SVG never appeared in job state: %+v", st.Job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.HasPrefix(st.Job.QRSVG, `<svg xmlns="http://www.w3.org/2000/svg"`) {
		t.Fatalf("unexpected job.qrSvg: %q", st.Job.QRSVG)
	}
	close(confirm)
	st = ta.finish()
	if st.Job.Error != "" {
		t.Fatalf("QR pair failed: %+v", st.Job)
	}
	if st.Job.QRSVG != "" {
		t.Fatalf("QR SVG was not cleared after completion: len=%d", len(st.Job.QRSVG))
	}
	if st.Connection != "paired" {
		t.Fatalf("connection after QR pair = %q; want paired", st.Connection)
	}
	if _, err := os.Stat(c.path("session.json")); err != nil {
		t.Fatalf("QR session.json missing: %v", err)
	}
}

func TestAppConnectWindowAndSignInWindowAndBrowserAvailability(t *testing.T) {
	oldFind := findBrowser
	findBrowser = func() (string, string, bool) { return "", "", false }
	defer func() { findBrowser = oldFind }()

	// Without a local browser and without fakeBackend, browserAvailable is false.
	plain := startTestApp(t, false)
	var st stateJSON
	plain.call("GET", "/api/state", nil, &st)
	if st.BrowserAvailable || st.BrowserName != "" {
		t.Fatalf("plain state without browser = (%v, %q); want (false, \"\")", st.BrowserAvailable, st.BrowserName)
	}
	if st.DefaultBackupDir == "" {
		t.Fatal("defaultBackupDir should not be empty")
	}

	// With FakeBackend and no local browser, browserAvailable is true ("Simulated Browser").
	ctx, cancel := context.WithCancel(context.Background())
	msgs := make([]gm.Message, 105)
	base := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := range msgs {
		msgs[i] = gm.Message{
			ID:             fmt.Sprintf("m%03d", i),
			ConversationID: "c1",
			Time:           base.Add(time.Duration(i) * time.Minute),
			OnPhone:        true,
			Media:          []gm.Media{{ID: fmt.Sprintf("med%03d", i), MimeType: "video/mp4", Size: 100, Key: []byte{1}}},
		}
	}
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:           "window@example.com",
		Emoji:             "🦊",
		FastTimers:        true,
		FailMessagesAfter: 1,
		MessagesErr:       "sign_in_ended",
		WindowCookies: map[string]string{
			"SID": "win-sid", "HSID": "h", "SSID": "s", "APISID": "a", "SAPISID": "sa", "OSID": "o",
		},
		Convs: []gm.Conversation{{ID: "c1", Name: "Alice"}},
		Msgs:  msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, fakeBackend: true, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	ta.call("GET", "/api/state", nil, &st)
	if !st.BrowserAvailable || st.BrowserName != "Simulated Browser" {
		t.Fatalf("fakeBackend state without browser = (%v, %q); want (true, Simulated Browser)", st.BrowserAvailable, st.BrowserName)
	}

	// POST /api/signin/window with nothing waiting -> 409 Conflict.
	if code := ta.call("POST", "/api/signin/window", map[string]any{}, nil); code != http.StatusConflict {
		t.Fatalf("signin/window while nothing waiting = %d; want 409", code)
	}

	// POST /api/connect/window pairs using FakeBackend.WindowSignInCookies().
	if code := ta.call("POST", "/api/connect/window", map[string]bool{"again": false}, nil); code != http.StatusOK {
		t.Fatalf("connect/window = %d; want 200", code)
	}
	st = ta.finish()
	if st.Job.Error != "" || st.Job.Email != "window@example.com" || st.Connection != "paired" {
		t.Fatalf("after connect/window: job=%+v conn=%q", st.Job, st.Connection)
	}
	if fb.Cookies["SID"] != "win-sid" {
		t.Fatalf("expected WindowCookies SID=win-sid, got %v", fb.Cookies)
	}

	// Start scan -> hits FailMessagesAfter=1 (ErrSignInEnded) -> recover via POST /api/signin/window!
	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan = %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ta.call("GET", "/api/state", nil, &st)
		if len(st.SignIn) > 0 && string(st.SignIn) != "null" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mid-run signIn never requested")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var winResp struct {
		OK   bool   `json:"ok"`
		Used string `json:"used"`
	}
	if code := ta.call("POST", "/api/signin/window", map[string]any{}, &winResp); code != http.StatusOK || !winResp.OK || winResp.Used != "run" {
		t.Fatalf("POST /api/signin/window = (%d, %+v); want (200, used=run)", code, winResp)
	}
	st = ta.finish()
	if st.Job.Error != "" || st.Scan == nil || st.Scan.Deletable.Count != len(msgs) {
		t.Fatalf("scan after signin/window = job:%+v scan:%+v", st.Job, st.Scan)
	}
}

func TestAppPickFolderAndOpenFolderSecurity(t *testing.T) {
	// Isolate HOME/USERPROFILE so defaultBackupDir stays inside t.TempDir().
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	ta := startTestApp(t, false)

	// 1. MSGPRUNE_FAKE_PICK_FOLDER overrides native picker deterministically.
	fakePicked := filepath.Join(t.TempDir(), "chosen-folder")
	t.Setenv("MSGPRUNE_FAKE_PICK_FOLDER", fakePicked)
	var pickResp struct {
		Path      string `json:"path"`
		Cancelled bool   `json:"cancelled"`
	}
	if code := ta.call("POST", "/api/pick-folder", map[string]any{}, &pickResp); code != http.StatusOK || pickResp.Path != fakePicked {
		t.Fatalf("pick-folder env override = (%d, %+v); want %q", code, pickResp, fakePicked)
	}

	// 2. Cancelled native picker returns {"cancelled": true}.
	t.Setenv("MSGPRUNE_FAKE_PICK_FOLDER", "")
	oldPick := pickFolder
	pickFolder = func(context.Context) (string, bool, error) { return "", true, nil }
	defer func() { pickFolder = oldPick }()
	pickResp = struct {
		Path      string `json:"path"`
		Cancelled bool   `json:"cancelled"`
	}{}
	if code := ta.call("POST", "/api/pick-folder", map[string]any{}, &pickResp); code != http.StatusOK || !pickResp.Cancelled {
		t.Fatalf("pick-folder cancelled = (%d, %+v); want cancelled=true", code, pickResp)
	}

	// 3. POST /api/open-folder security checks.
	var opened []string
	oldOpen := openFolder
	openFolder = func(dir string) error { opened = append(opened, dir); return nil }
	defer func() { openFolder = oldOpen }()

	// Outside directory without index.csv -> 403 Forbidden.
	outsideDir := t.TempDir()
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": outsideDir}, nil); code != http.StatusForbidden {
		t.Fatalf("open outside dir = %d; want 403", code)
	}

	// Path traversal escaping dataDir -> 403 Forbidden.
	traversal := filepath.Join(ta.a.c.dir(), "..", filepath.Base(outsideDir))
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": traversal}, nil); code != http.StatusForbidden {
		t.Fatalf("open traversal dir = %d; want 403", code)
	}

	// Non-existent path -> 404 Not Found.
	missingDir := filepath.Join(outsideDir, "does-not-exist")
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": missingDir}, nil); code != http.StatusNotFound {
		t.Fatalf("open missing dir = %d; want 404", code)
	}

	// File instead of directory -> 400 Bad Request.
	aFile := filepath.Join(ta.a.c.dir(), "file.txt")
	if err := os.WriteFile(aFile, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": aFile}, nil); code != http.StatusBadRequest {
		t.Fatalf("open file = %d; want 400", code)
	}

	// Allowed: inside dataDir.
	subData := filepath.Join(ta.a.c.dir(), "journals")
	if err := os.MkdirAll(subData, 0o700); err != nil {
		t.Fatal(err)
	}
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": subData}, nil); code != http.StatusOK {
		t.Fatalf("open dataDir sub = %d; want 200", code)
	}

	// Allowed: defaultBackupDir (even when it doesn't exist yet -> auto-created!).
	defDir := ta.a.defaultBackupDir()
	if _, err := os.Stat(defDir); !os.IsNotExist(err) {
		t.Fatalf("expected defaultBackupDir %s not to exist yet", defDir)
	}
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": defDir}, nil); code != http.StatusOK {
		t.Fatalf("open defaultBackupDir = %d; want 200", code)
	}
	if st, err := os.Stat(defDir); err != nil || !st.IsDir() {
		t.Fatalf("defaultBackupDir was not created: %v", err)
	}

	// Allowed: external backup directory containing index.csv.
	backupDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(backupDir, "index.csv"), []byte("message,file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := ta.call("POST", "/api/open-folder", map[string]string{"path": backupDir}, nil); code != http.StatusOK {
		t.Fatalf("open backupDir with index.csv = %d; want 200", code)
	}
	if len(opened) != 3 {
		t.Fatalf("expected 3 allowed opens, got %v", opened)
	}

	// Verify Windows Explorer quoting keeps spaces AND commas intact.
	tricky := `C:\Users\Smith, John\AppData\Local\msgprune\extension`
	if got := windowsExplorerSelectCmdLine(tricky); !strings.Contains(got, `/select,"`) || !strings.Contains(got, `Smith, John`) {
		t.Fatalf("unexpected select cmdline: %q", got)
	}
	if got := windowsExplorerOpenCmdLine(tricky); !strings.HasPrefix(got, `explorer.exe "`) || !strings.HasSuffix(got, `"`) {
		t.Fatalf("unexpected open cmdline: %q", got)
	}
}

type fakeADBRunner struct{}

func (fakeADBRunner) Run(_ context.Context, _ string, args ...string) (adb.RunResult, error) {
	joined := strings.Join(args, " ")
	switch {
	case joined == "devices -l":
		return adb.RunResult{Stdout: []byte("List of devices attached\nSER123 device product:shiba model:Pixel_8 device:shiba\n")}, nil
	case strings.Contains(joined, "getprop ro.product.model"):
		return adb.RunResult{Stdout: []byte("Pixel 8\n")}, nil
	case strings.Contains(joined, "getprop ro.build.version.release"):
		return adb.RunResult{Stdout: []byte("15\n")}, nil
	case strings.Contains(joined, "dumpsys package com.google.android.apps.messaging"):
		return adb.RunResult{Stdout: []byte("versionName=messages.android_20250101\n")}, nil
	case strings.Contains(joined, "get-role-holders"):
		return adb.RunResult{Stdout: []byte("com.google.android.apps.messaging\n")}, nil
	case strings.Contains(joined, "dumpsys diskstats"):
		return adb.RunResult{Stdout: []byte("Data-Free: 50000000K / 128000000K total\n" +
			"Package Names: [\"com.google.android.apps.messaging\",\"com.android.providers.telephony\"]\n" +
			"App Data Sizes: [5000000000,120000000]\n")}, nil
	case strings.Contains(joined, "content query --uri content://mms/part") && !strings.Contains(joined, "_id<0"):
		return adb.RunResult{Stdout: []byte("Row: 0 _id=10, ct=video/mp4\nRow: 1 _id=11, ct=image/jpeg\n")}, nil
	case strings.Contains(joined, "content read --uri content://mms/part/"):
		return adb.RunResult{Stdout: []byte("fake-media-bytes")}, nil
	case strings.Contains(joined, "content query"):
		return adb.RunResult{Stdout: []byte("No result found.\n")}, nil
	case strings.Contains(joined, "appops get com.android.shell WRITE_SMS"):
		return adb.RunResult{Stdout: []byte("WRITE_SMS: default\n")}, nil
	default:
		return adb.RunResult{}, nil
	}
}

func (fakeADBRunner) Stream(_ context.Context, _ func(string), _ string, _ ...string) error {
	return nil
}

func TestAppUSBStatusDoctorPreviewAndPruneValidation(t *testing.T) {
	ta := startTestApp(t, false)

	// 1. Missing ADB -> adbFound=false.
	ta.a.usbClient = &adb.Client{
		FindADB: func(string) (string, error) { return "", errors.New("adb not installed") },
	}
	var statusResp struct {
		ADBFound bool   `json:"adbFound"`
		ADBPath  string `json:"adbPath"`
	}
	if code := ta.call("GET", "/api/usb/status", nil, &statusResp); code != http.StatusOK || statusResp.ADBFound || statusResp.ADBPath != "" {
		t.Fatalf("usb/status missing = (%d, %+v)", code, statusResp)
	}

	// 2. Present ADB + fake runner -> status & doctor succeed offline.
	ta.a.usbClient = &adb.Client{
		Runner:  fakeADBRunner{},
		FindADB: func(string) (string, error) { return "/fake/adb", nil },
	}
	if code := ta.call("GET", "/api/usb/status", nil, &statusResp); code != http.StatusOK || !statusResp.ADBFound || statusResp.ADBPath != "/fake/adb" {
		t.Fatalf("usb/status found = (%d, %+v)", code, statusResp)
	}

	var doc adb.DoctorReport
	if code := ta.call("POST", "/api/usb/doctor", map[string]any{}, &doc); code != http.StatusOK {
		t.Fatalf("usb/doctor = %d", code)
	}
	if !doc.AdbFound || doc.Selected == nil || doc.Selected.Model != "Pixel 8" || doc.MMSPhotoVideoCount != 2 || doc.Recommendation != "wireless" {
		t.Fatalf("unexpected DoctorReport: %+v", doc)
	}

	// 3. Persist a usb-scan.json on disk and verify GET /api/state + POST /api/usb/preview load it cleanly.
	oldTime := time.Date(2022, 6, 1, 12, 0, 0, 0, time.UTC).Unix()
	newTime := time.Now().AddDate(0, 0, -5).Unix()
	saved := &adb.ScanSummary{
		ScannedAt:       time.Now().UTC().Truncate(time.Second),
		Device:          adb.DeviceInfo{Serial: "SER123", State: "device", Model: "Pixel 8"},
		SMSCount:        120,
		MMSCount:        3,
		AttachmentCount: 3,
		TotalBytes:      5_500_000,
		ByKind: []adb.KindRow{
			{Kind: "video", Label: "Videos", Count: 2, Bytes: 5_000_000},
			{Kind: "image", Label: "Photos", Count: 1, Bytes: 500_000},
		},
		Convs: []adb.ConvRow{
			{ThreadID: 1, Name: "Alice", Count: 2, Bytes: 3_500_000},
			{ThreadID: 2, Name: "Bob", Count: 1, Bytes: 2_000_000},
		},
		Parts: []adb.Part{
			{ID: 1, MID: 101, ThreadID: 1, DateUnix: oldTime, MsgBox: adb.MsgBoxInbox, CT: "video/mp4", Size: 3_000_000, Category: "video"},
			{ID: 2, MID: 102, ThreadID: 1, DateUnix: oldTime, MsgBox: adb.MsgBoxSent, CT: "image/jpeg", Size: 500_000, Category: "image"},
			{ID: 3, MID: 103, ThreadID: 2, DateUnix: newTime, MsgBox: adb.MsgBoxInbox, CT: "video/mp4", Size: 2_000_000, Category: "video"},
		},
		ThreadNames: map[int]string{1: "Alice", 2: "Bob"},
	}
	if err := adb.SaveScan(ta.a.c.dir(), saved); err != nil {
		t.Fatal(err)
	}

	var st stateJSON
	if code := ta.call("GET", "/api/state", nil, &st); code != http.StatusOK || st.USBScan == nil || st.USBScan.AttachmentCount != 3 {
		t.Fatalf("GET /api/state usbScan = (%d, %+v)", code, st.USBScan)
	}

	var prev adb.PreviewSummary
	if code := ta.call("POST", "/api/usb/preview", map[string]any{
		"kinds":       []string{"video"},
		"minSize":     1_000_000,
		"olderThan":   "1y",
		"onlyThreads": []int{1},
	}, &prev); code != http.StatusOK {
		t.Fatalf("usb/preview = %d", code)
	}
	if prev.Count != 1 || prev.Messages != 1 || prev.Bytes != 3_000_000 {
		t.Fatalf("unexpected usb/preview: %+v", prev)
	}

	// 4. POST /api/usb/prune confirmation validation.
	if code := ta.call("POST", "/api/usb/prune", map[string]any{
		"kinds":   []string{"video"},
		"confirm": "nope",
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("usb/prune bad confirm = %d; want 400", code)
	}
}

type statefulUSBRunner struct {
	mu            sync.Mutex
	deleted       map[int]bool
	insertedPH    bool
	pushedScripts map[string]string
}

func (r *statefulUSBRunner) Run(_ context.Context, _ string, args ...string) (adb.RunResult, error) {
	if len(args) >= 4 && args[2] == "push" {
		data, _ := os.ReadFile(args[3])
		r.mu.Lock()
		if r.pushedScripts == nil {
			r.pushedScripts = map[string]string{}
		}
		r.pushedScripts[args[4]] = string(data)
		r.mu.Unlock()
		return adb.RunResult{}, nil
	}
	joined := strings.Join(args, " ")
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case joined == "devices -l":
		return adb.RunResult{Stdout: []byte("List of devices attached\nSER123 device product:shiba model:Pixel_8 device:shiba\n")}, nil
	case strings.Contains(joined, "getprop ro.product.model"):
		return adb.RunResult{Stdout: []byte("Pixel 8\n")}, nil
	case strings.Contains(joined, "conversations?simple=true"):
		return adb.RunResult{Stdout: []byte("Row: 0 _id=1, recipient_ids=1\n")}, nil
	case strings.Contains(joined, "canonical-addresses"):
		return adb.RunResult{Stdout: []byte("Row: 0 _id=1, address=+15551234567\n")}, nil
	case strings.Contains(joined, "content read") && strings.Contains(joined, "content://mms/part/10"):
		return adb.RunResult{Stdout: []byte("fake-video-payload-12345")}, nil
	case strings.Contains(joined, "content://mms/part") && strings.Contains(joined, "_id:mid:ct:cl:name"):
		if r.deleted[10] {
			return adb.RunResult{Stdout: []byte("No result found.\n")}, nil
		}
		return adb.RunResult{Stdout: []byte("Row: 0 _id=10, mid=101, ct=video/mp4, cl=clip.mp4, name=clip.mp4\n")}, nil
	case strings.Contains(joined, "content://mms/part") && strings.Contains(joined, "--projection _id "):
		if r.deleted[10] {
			return adb.RunResult{Stdout: []byte("No result found.\n")}, nil
		}
		return adb.RunResult{Stdout: []byte("Row: 0 _id=10\n")}, nil
	case strings.Contains(joined, "content://mms/part"):
		if r.deleted[10] {
			return adb.RunResult{Stdout: []byte("No result found.\n")}, nil
		}
		return adb.RunResult{Stdout: []byte("Row: 0 _id=10, mid=101, ct=video/mp4, cl=clip.mp4\n")}, nil
	case strings.Contains(joined, "content://mms"):
		return adb.RunResult{Stdout: []byte("Row: 0 _id=101, thread_id=1, date=1680000000, msg_box=1\n")}, nil
	case strings.Contains(joined, "content://sms"):
		return adb.RunResult{Stdout: []byte("Row: 0 _id=1\n")}, nil
	case strings.Contains(joined, "appops get com.android.shell WRITE_SMS"):
		return adb.RunResult{Stdout: []byte("WRITE_SMS: default\n")}, nil
	default:
		return adb.RunResult{}, nil
	}
}

func (r *statefulUSBRunner) Stream(_ context.Context, onLine func(string), _ string, args ...string) error {
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "sizes_") {
		if onLine != nil {
			onLine("R 10 24")
		}
		return nil
	}
	r.mu.Lock()
	for name, body := range r.pushedScripts {
		if strings.Contains(name, "ins_") && strings.Contains(body, "content insert") {
			r.insertedPH = true
		}
		if strings.Contains(body, "content://mms/part/10") && strings.Contains(body, "delete") {
			if r.deleted == nil {
				r.deleted = map[int]bool{}
			}
			r.deleted[10] = true
		}
	}
	r.mu.Unlock()
	return nil
}

func TestAppUSBScanAndPruneJobWithAliases(t *testing.T) {
	ta := startTestApp(t, false)
	runner := &statefulUSBRunner{}
	ta.a.usbClient = &adb.Client{
		Runner:    runner,
		FindADB:   func(string) (string, error) { return "/fake/adb", nil },
		FreeSpace: func(string) (uint64, error) { return 20_000_000_000, nil },
	}

	// 1. Start usb-scan job.
	if code := ta.call("POST", "/api/usb/scan", map[string]any{}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/usb/scan = %d; want 200", code)
	}
	st := ta.finish()
	if st.Job.Kind != "usb-scan" || st.Job.Error != "" {
		t.Fatalf("usb-scan job = %+v", st.Job)
	}
	if st.USBScan == nil || st.USBScan.AttachmentCount != 1 || st.USBScan.TotalBytes != 24 {
		t.Fatalf("state.usbScan = %+v", st.USBScan)
	}

	// 2. Start usb-prune job using confirm="prune", saveTo, and noPlaceholder=true aliases.
	backupDir := filepath.Join(t.TempDir(), "usb-bak")
	if code := ta.call("POST", "/api/usb/prune", map[string]any{
		"kinds":         []string{"video"},
		"confirm":       "prune",
		"saveTo":        backupDir,
		"noPlaceholder": true,
	}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/usb/prune = %d; want 200", code)
	}
	st = ta.finish()
	if st.Job.Kind != "usb-prune" || st.Job.Error != "" {
		t.Fatalf("usb-prune job = %+v", st.Job)
	}
	raw, _ := json.Marshal(st.Job.Result)
	var pr adb.PruneResult
	_ = json.Unmarshal(raw, &pr)
	if pr.Deleted != 1 || pr.Saved != 1 || pr.Failed != 0 || pr.Messages != 1 || pr.Bytes != 24 {
		t.Fatalf("unexpected PruneResult: %+v", pr)
	}
	if runner.insertedPH {
		t.Fatal("expected no placeholder inserted when noPlaceholder=true")
	}
	if _, err := os.Stat(filepath.Join(backupDir, "index.csv")); err != nil {
		t.Fatalf("backup index.csv missing: %v", err)
	}
}

func TestSingleInstanceReopenProbe(t *testing.T) {
	ta := startTestApp(t, false)
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(ta.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	info := runningInstance{
		Port:     port,
		Key:      ta.a.key,
		Instance: ta.a.instance,
		PID:      os.Getpid(),
	}
	if err := writeRunningInstance(dir, info); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(runningFilePath(dir)); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("running.json stat/mode: %v %v", fi, err)
	}

	// Live matching server -> reused=true and open receives URL with #k=<key>.
	var openedURL string
	reused, url := tryReuseRunningInstance(context.Background(), dir, func(u string) error {
		openedURL = u
		return nil
	})
	wantURL := fmt.Sprintf("http://127.0.0.1:%d/#k=%s", port, ta.a.key)
	if !reused || url != wantURL || openedURL != wantURL {
		t.Fatalf("matching probe = (reused=%v, url=%q, opened=%q); want %q", reused, url, openedURL, wantURL)
	}

	// Mismatched instance -> refused (reused=false).
	badInst := info
	badInst.Instance = "different-instance"
	if err := writeRunningInstance(dir, badInst); err != nil {
		t.Fatal(err)
	}
	openedURL = ""
	if reused, _ := tryReuseRunningInstance(context.Background(), dir, func(u string) error { openedURL = u; return nil }); reused || openedURL != "" {
		t.Fatalf("mismatched instance should not reuse: reused=%v opened=%q", reused, openedURL)
	}

	// Wrong key -> refused (reused=false).
	badKey := info
	badKey.Key = "0000000000000000"
	if err := writeRunningInstance(dir, badKey); err != nil {
		t.Fatal(err)
	}
	if reused, _ := tryReuseRunningInstance(context.Background(), dir, func(u string) error { openedURL = u; return nil }); reused || openedURL != "" {
		t.Fatalf("wrong key should not reuse: reused=%v opened=%q", reused, openedURL)
	}

	// removeRunningInstance must not remove another instance's running.json, and must remove its own.
	if err := writeRunningInstance(dir, info); err != nil {
		t.Fatal(err)
	}
	removeRunningInstance(dir, "other-instance")
	if _, err := os.Stat(runningFilePath(dir)); err != nil {
		t.Fatalf("removeRunningInstance removed another instance's file: %v", err)
	}
	removeRunningInstance(dir, info.Instance)
	if _, err := os.Stat(runningFilePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("removeRunningInstance failed to remove own file: %v", err)
	}
}

func TestFriendlyErrSwitchedToGoogle(t *testing.T) {
	msg := friendly(fmt.Errorf("wrapped: %w", gm.ErrSwitchedToGoogle))
	if !strings.Contains(msg, "Google Account pairing") || !strings.Contains(msg, "Switch to QR pairing") {
		t.Fatalf("unexpected friendly message for ErrSwitchedToGoogle: %q", msg)
	}
}

func TestAppBackupPlanPhoneUploadAndPartialDeleteKinds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	base := time.Date(2023, 5, 1, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c1", Name: "Alice"}}
	msgs := []gm.Message{
		{
			ID: "m1", ConversationID: "c1", Time: base, OnPhone: true,
			Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 2048, Key: []byte{1}}},
		},
		{
			ID: "m2", ConversationID: "c1", Time: base.Add(time.Minute), OnPhone: true,
			Media: []gm.Media{{ID: "med2", MimeType: "image/jpeg", Size: 1024, Key: []byte{1}}},
		},
		{
			ID: "m3", ConversationID: "c1", Time: base.Add(2 * time.Minute), OnPhone: true,
			Media: []gm.Media{{ID: "med3", MimeType: "image/jpeg", Size: 512, Key: []byte{1}}},
		},
	}
	fb, err := gm.NewFakeBackend(t.TempDir(), gm.FakeConfig{
		Account:          "alice@example.com",
		FastTimers:       true,
		OnDemandMsgIDs:   []string{"m2"},
		MissingKeyMsgIDs: []string{"m3"},
		FailAfter:        1, // only m1 (video) succeeds; m2 & m3 fail
		Convs:            convs,
		Msgs:             msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fb.PairWithGoogle(ctx, "", zerolog.Nop(), map[string]string{"SID": "sid1"}, gm.PairCallbacks{}); err != nil {
		t.Fatal(err)
	}
	c := &common{dataDir: fb.StateDir, backend: fb, fastTimers: true}
	a, err := newApp(ctx, c, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.routes())
	a.hosts = []string{strings.TrimPrefix(srv.URL, "http://")}
	t.Cleanup(func() { cancel(); a.jobs.Wait(); srv.Close() })
	ta := &testApp{T: t, a: a, srv: srv}

	if code := ta.call("POST", "/api/scan", map[string]bool{"refresh": false}, nil); code != http.StatusOK {
		t.Fatalf("scan = %d", code)
	}
	if st := ta.finish(); st.Job.Error != "" {
		t.Fatalf("scan failed: %+v", st.Job)
	}

	// Backup preview exposes PhoneUpload=1 (m2), Downloadable=2 (m1+m2), MissingKey=1 (m3).
	var p previewSummary
	if code := ta.call("POST", "/api/preview", filterReq{
		Kinds:  []string{"video", "image"},
		SaveTo: filepath.Join(t.TempDir(), "bak"),
	}, &p); code != http.StatusOK {
		t.Fatalf("preview = %d", code)
	}
	if p.Backup == nil || p.Backup.PhoneUpload != 1 || p.Backup.Downloadable != 2 || p.Backup.MissingKey != 1 {
		t.Fatalf("unexpected backup preview: %+v", p.Backup)
	}

	// Partial delete: only m1 (1 video) is deleted before FailAfter=1 -> deleteResult.Kinds must be "1 video", not "1 video, 2 photos".
	delReq := struct {
		filterReq
		Confirm string `json:"confirm"`
	}{
		filterReq: filterReq{Kinds: []string{"video", "image"}},
		Confirm:   "delete",
	}
	if code := ta.call("POST", "/api/delete", delReq, nil); code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
	st := ta.finish()
	raw, _ := json.Marshal(st.Job.Result)
	var dr deleteResult
	_ = json.Unmarshal(raw, &dr)
	if dr.Deleted != 1 || dr.Failed != 2 || dr.Kinds != "1 video" {
		t.Fatalf("partial deleteResult = %+v; want deleted=1 failed=2 kinds=\"1 video\"", dr)
	}
}

func TestRunPruneAggregatesDeletedKindsAndVerifiedAcrossRefresh(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)
	convs := []gm.Conversation{{ID: "c1", Name: "Alice"}}
	msgs := []gm.Message{
		{ID: "m1", ConversationID: "c1", Time: base, OnPhone: true, Media: []gm.Media{{ID: "med1", MimeType: "video/mp4", Size: 100, Key: []byte{1}}}},
		{ID: "m2", ConversationID: "c1", Time: base.Add(time.Minute), OnPhone: true, Media: []gm.Media{{ID: "med2", MimeType: "image/jpeg", Size: 100, Key: []byte{1}}}},
		{ID: "m3", ConversationID: "c1", Time: base.Add(2 * time.Minute), OnPhone: true, Media: []gm.Media{{ID: "med3", MimeType: "video/mp4", Size: 100, Key: []byte{1}}}},
	}
	phone := gm.NewFake(convs, msgs)
	fb := &gm.FakeBackend{
		StateDir:     t.TempDir(),
		Paired:       true,
		ActiveSignIn: true,
		Account:      "alice@example.com",
		Phone:        phone,
	}

	// Wrap phone so the 3rd deletion triggers ErrSignInEnded once, forcing a mid-run refresh.
	c := &common{
		dataDir:    fb.StateDir,
		backend:    fb,
		fastTimers: true,
	}
	inv := scan.New()
	if _, err := scan.Run(ctx, phone, inv, scan.Options{}); err != nil {
		t.Fatal(err)
	}
	cands := prune.Select(inv, prune.DefaultFilters())
	if len(cands) != 3 {
		t.Fatalf("got %d cands; want 3", len(cands))
	}

	// Inject ErrSignInEnded after 2 deletions using a thin wrapper backend.
	var signInTriggered bool
	c.backend = &midRunRefreshBackend{
		FakeBackend: fb,
		phone:       phone,
		failAtDel:   2,
	}
	c.getSignIn = func(_ context.Context, midRun bool, validate func(map[string]string) error) (map[string]string, error) {
		if !midRun {
			t.Fatal("expected midRun=true")
		}
		signInTriggered = true
		cookies := map[string]string{"SID": "fresh-sid"}
		if err := validate(cookies); err != nil {
			return nil, err
		}
		return cookies, nil
	}

	res, err := c.runPrune(ctx, zerolog.Nop(), inv, cands, pruneRun{Rules: "test"})
	if err != nil {
		t.Fatalf("runPrune failed: %v", err)
	}
	if !signInTriggered {
		t.Fatal("expected mid-run sign-in refresh to trigger")
	}
	if !res.Verified || res.Deleted != 3 || res.DeletedKinds != "2 videos, 1 photo" {
		t.Fatalf("runPrune result = %+v; want Verified=true Deleted=3 DeletedKinds=\"2 videos, 1 photo\"", res)
	}
}

type midRunRefreshBackend struct {
	*gm.FakeBackend
	phone     *gm.Fake
	failAtDel int
	tripped   bool
}

func (b *midRunRefreshBackend) Open(ctx context.Context, sessionPath string, log zerolog.Logger, notice gm.Notice) (gm.Source, error) {
	src, err := b.FakeBackend.Open(ctx, sessionPath, log, notice)
	if err != nil {
		return nil, err
	}
	return &signInOnceSource{Source: src, backend: b}, nil
}

type signInOnceSource struct {
	gm.Source
	backend *midRunRefreshBackend
	calls   int
}

func (s *signInOnceSource) DeleteMessage(ctx context.Context, msg gm.Message) error {
	if !s.backend.tripped && s.calls >= s.backend.failAtDel {
		s.backend.tripped = true
		return gm.ErrSignInEnded
	}
	s.calls++
	return s.Source.DeleteMessage(ctx, msg)
}

func TestAppConcurrentStatePollingDuringInventorySave(t *testing.T) {
	ta := startTestApp(t, false)
	inv := scan.New()
	inv.Convs["c1"] = &scan.Conv{Conversation: gm.Conversation{ID: "c1", Name: "Alice"}, Complete: true}
	if err := ta.a.c.saveInventory(inv); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Hammer GET /api/state from multiple goroutines while rapidly rewriting inventory.json,
	// reproducing the Windows NTFS rename-while-open-for-read race that invMu prevents.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var st stateJSON
				if code := ta.call("GET", "/api/state", nil, &st); code != http.StatusOK {
					select {
					case errCh <- fmt.Errorf("GET /api/state returned %d", code):
					default:
					}
					return
				}
			}
		}()
	}

	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("c%d", i+1)
		inv.Convs[id] = &scan.Conv{Conversation: gm.Conversation{ID: id, Name: fmt.Sprintf("Chat %d", i+1)}, Complete: true}
		if err := ta.a.c.saveInventory(inv); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("saveInventory iteration %d failed under concurrent polling: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}
