package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type testApp struct {
	*testing.T
	a   *app
	srv *httptest.Server
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &common{dataDir: t.TempDir(), demo: true}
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
