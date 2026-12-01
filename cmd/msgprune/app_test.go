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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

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
	Connection string          `json:"connection"`
	Scan       *summary        `json:"scan"`
	Job        *job            `json:"job"`
	SignIn     json.RawMessage `json:"signIn"`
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
