package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/report"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/signin"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

// The app: msgprune's steps (connect, scan, look, clean up) on a page in your browser. It's
// served only to this computer, and every API request has to carry a random key that only the
// page msgprune opened knows, so other websites and programs can't drive it.

//go:embed app
var appFiles embed.FS

func cmdApp(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("app", "msgprune app: connect, scan and clean up from a page in your browser.\n"+
		"It's what `msgprune` does with no command. Only this computer can open the page.")
	c.register(fs)
	port := fs.Int("port", 0, "port for the page, on this computer only (default: any free one)")
	noBrowser := fs.Bool("no-browser", false, "don't open the page in a browser; just print its address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log, closeLog := c.logger()
	defer closeLog()
	a, err := newApp(ctx, &c, log)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return fmt.Errorf("couldn't start the app: %w", err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	a.hosts = []string{fmt.Sprintf("127.0.0.1:%d", p), fmt.Sprintf("localhost:%d", p)}
	url := fmt.Sprintf("http://%s/#k=%s", a.hosts[0], a.key)
	srv := &http.Server{Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	fmt.Println("msgprune is running, in your browser. If it didn't open there, go to:")
	fmt.Println("  " + url)
	fmt.Println("Keep this window open while you use it. To quit, close it or press Ctrl-C.")
	if !*noBrowser {
		if err := openBrowser(url); err != nil {
			fmt.Println("(Couldn't open a browser by itself: copy the address above into one.)")
		}
	}
	select {
	case <-ctx.Done():
	case <-a.quit:
	}
	a.stop() // a scan or deletion in progress saves its place
	a.jobs.Wait()
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	fmt.Println("msgprune has stopped.")
	return nil
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

type app struct {
	ctx   context.Context
	c     *common
	log   zerolog.Logger
	key   string
	hosts []string // host:port the page is served on; anything else is refused
	quit  chan struct{}
	once  sync.Once
	jobs  sync.WaitGroup
	// instance names this run to the browser extension, where an Allow is for one run. Only the
	// page learns it, so a program serving a page from this address later has to ask again.
	instance string
	ext      *extensionInfo
	keepMu   sync.Mutex // one fresh sign-in is checked at a time

	mu      sync.Mutex
	job     *job        // the current or last job
	signIn  *signInWait // a run waiting for a fresh copy of the sign-in
	notices []appNotice
	cache   struct {
		mod time.Time
		inv *scan.Inventory
	}
}

// job is one long task: connecting, scanning or deleting. One runs at a time.
type job struct {
	Kind    string    `json:"kind"` // pair, scan, delete
	Running bool      `json:"running"`
	Stopped bool      `json:"stopped,omitempty"`
	Started time.Time `json:"started"`
	Done    int       `json:"done"`
	Total   int       `json:"total"`
	Line    string    `json:"line,omitempty"`
	Email   string    `json:"email,omitempty"`
	Emoji   string    `json:"emoji,omitempty"`
	Error   string    `json:"error,omitempty"`
	Result  any       `json:"result,omitempty"`
	cancel  context.CancelFunc
}

type signInWait struct {
	MidRun bool `json:"midRun"`
	reply  chan map[string]string
}

type appNotice struct {
	At  time.Time `json:"at"`
	Msg string    `json:"msg"`
}

func newApp(ctx context.Context, c *common, log zerolog.Logger) (*app, error) {
	b := make([]byte, 24+16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	a := &app{ctx: ctx, c: c, log: log, key: hex.EncodeToString(b[:24]), instance: hex.EncodeToString(b[24:]),
		quit: make(chan struct{})}
	if !c.demo { // the demo phone has no sign-in
		a.ext = setUpExtension(filepath.Join(c.dir(), "extension"), log)
	}
	c.getSignIn = a.waitForSignIn
	c.notify = a.addNotice
	return a, nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(appFiles, "app")
	mux.Handle("GET /", http.FileServerFS(static))
	mux.HandleFunc("GET /api/state", a.handleState)
	mux.HandleFunc("GET /api/report", a.handleReport)
	mux.HandleFunc("POST /api/connect", a.handleConnect)
	mux.HandleFunc("POST /api/signin", a.handleSignIn)
	mux.HandleFunc("POST /api/extension/show", a.handleShowExtension)
	mux.HandleFunc("POST /api/extension/prove", a.handleProve)
	mux.HandleFunc("POST /api/scan", a.handleScan)
	mux.HandleFunc("POST /api/preview", a.handlePreview)
	mux.HandleFunc("POST /api/delete", a.handleDelete)
	mux.HandleFunc("POST /api/stop", a.handleStop)
	mux.HandleFunc("POST /api/quit", a.handleQuit)
	return a.guard(mux)
}

// guard answers only on the page's own address (no DNS rebinding), and only API requests with
// the key (no other website, which can't read it, and no other program, which wasn't given it).
func (a *app) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(a.hosts, r.Host) {
			http.Error(w, "msgprune only answers on its own address", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Msgprune-Key")), []byte(a.key)) != 1 {
				jsonError(w, http.StatusForbidden, "Open msgprune from the address it printed in its window.")
				return
			}
			if o := r.Header.Get("Origin"); o != "" && !slices.Contains(a.hosts, strings.TrimPrefix(o, "http://")) {
				jsonError(w, http.StatusForbidden, "wrong origin")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return fmt.Errorf("couldn't read the request: %w", err)
	}
	return nil
}

// ----- state --------------------------------------------------------------------------------------

func (a *app) addNotice(msg string) {
	notice(msg) // the terminal window too
	a.mu.Lock()
	defer a.mu.Unlock()
	a.notices = append(a.notices, appNotice{At: time.Now(), Msg: msg})
	if len(a.notices) > 6 {
		a.notices = a.notices[len(a.notices)-6:]
	}
}

// waitForSignIn is how a run gets a fresh copy of the sign-in in the app: the page asks for one.
func (a *app) waitForSignIn(ctx context.Context, midRun bool) (map[string]string, error) {
	w := &signInWait{MidRun: midRun, reply: make(chan map[string]string, 1)}
	a.mu.Lock()
	a.signIn = w
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.signIn == w {
			a.signIn = nil
		}
		a.mu.Unlock()
	}()
	fmt.Fprintln(os.Stderr, "\a\nGoogle ended msgprune's sign-in. The app's page is asking for a fresh copy.")
	select {
	case cookies := <-w.reply:
		return cookies, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// inventory loads the last scan, reusing it while the file hasn't changed.
func (a *app) inventory() (*scan.Inventory, error) {
	path := a.c.path("inventory.json")
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return scan.New(), nil
	}
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	if a.cache.inv != nil && a.cache.mod.Equal(st.ModTime()) {
		inv := a.cache.inv
		a.mu.Unlock()
		return inv, nil
	}
	a.mu.Unlock()
	inv, err := scan.Load(path)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.cache.mod, a.cache.inv = st.ModTime(), inv
	a.mu.Unlock()
	return inv, nil
}

func (a *app) handleState(w http.ResponseWriter, r *http.Request) {
	connection := "none"
	switch {
	case a.c.demo:
		connection = "demo"
	case fileExists(a.c.path("session.json")):
		connection = "paired"
	case gm.HasPairing(a.c.path("session.json")):
		connection = "signin-ended"
	}
	st := map[string]any{"version": version, "connection": connection, "dataDir": ui.Home(a.c.dir()),
		"loginURL": signin.LoginURL, "instance": a.instance}
	if a.ext != nil {
		st["extension"] = a.ext
	}
	if inv, err := a.inventory(); err == nil && !inv.Empty() {
		st["scan"] = summarize(inv, 0)
	}
	a.mu.Lock()
	if a.job != nil {
		j := *a.job
		st["job"] = j
	}
	if a.signIn != nil {
		st["signIn"] = a.signIn
	}
	st["notices"] = a.notices
	a.mu.Unlock()
	writeJSON(w, st)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ----- jobs ---------------------------------------------------------------------------------------

var errBusy = errors.New("msgprune is busy with something else: wait for it, or stop it first")

// start runs a job in the background, unless one is running already.
func (a *app) start(kind string, run func(ctx context.Context, j *job) (any, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job != nil && a.job.Running {
		return errBusy
	}
	ctx, cancel := context.WithCancel(a.ctx)
	j := &job{Kind: kind, Running: true, Started: time.Now(), cancel: cancel}
	a.job = j
	a.jobs.Add(1)
	go func() {
		defer a.jobs.Done()
		defer cancel()
		res, err := run(ctx, j)
		a.mu.Lock()
		defer a.mu.Unlock()
		j.Running, j.Result = false, res
		switch {
		case err == nil:
		case errors.Is(err, context.Canceled) || ctx.Err() != nil:
			j.Stopped = true
		default:
			j.Error = friendly(err)
			a.log.Warn().Err(err).Str("job", kind).Msg("App job failed")
		}
		a.cache.inv = nil // the inventory may have changed
	}()
	return nil
}

func (a *app) update(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func (a *app) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job != nil && a.job.Running {
		a.job.cancel()
	}
}

// friendly turns the errors people are likely to meet into what to do about them.
func friendly(err error) string {
	switch {
	case errors.Is(err, gm.ErrNotPaired):
		return "msgprune isn't connected to your phone yet: connect it first (step 1)."
	case errors.Is(err, gm.ErrUnpaired):
		return "Your phone no longer has msgprune's connection. That happens when you remove it in " +
			"Messages > Device pairing, or pair Messages for Web in a browser, since the phone keeps one " +
			"web connection at a time. Connect again (step 1)."
	case errors.Is(err, gm.ErrSignInEnded):
		return "Google ended msgprune's sign-in. Copy it again (step 1)."
	case errors.Is(err, gm.ErrSignInNotRecognised):
		return "Google didn't recognise that sign-in. It may have expired, or this browser isn't signed in to Google " +
			"for Messages: open the sign-in page in step 1, pick the account your phone uses, and try again."
	case errors.Is(err, gm.ErrPairingReplaced):
		return "Your phone stopped using msgprune's connection, most likely because Messages for Web was paired in a " +
			"browser since (the phone keeps one web connection at a time). Use \"Connect again\" in step 1."
	case errors.Is(err, gm.ErrNoResponse):
		return err.Error() + ". If you paired or opened Messages for Web in a browser since, that may have replaced " +
			"msgprune's connection: use \"Connect again\" in step 1."
	}
	return err.Error()
}

func (a *app) handleStop(w http.ResponseWriter, r *http.Request) {
	a.stop()
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *app) handleQuit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]bool{"ok": true})
	a.once.Do(func() { close(a.quit) })
}

// ----- connect ------------------------------------------------------------------------------------

// signInReq is a copy of the Google sign-in from the page: the request the person pasted, or what
// the browser extension handed over, locked so that only this msgprune can read it.
type signInReq struct {
	SignIn string        `json:"signin"`
	Sealed *sealedSignIn `json:"sealed"`
}

func (a *app) cookiesFrom(q signInReq) (map[string]string, error) {
	if q.Sealed != nil {
		if a.ext == nil || a.ext.key == nil {
			return nil, errors.New("This msgprune has no extension set up.")
		}
		all, err := a.ext.open(*q.Sealed, a.origin(), a.instance, time.Now())
		if err != nil {
			return nil, err
		}
		cookies, err := signin.FromCookies(all)
		if err != nil {
			return nil, fmt.Errorf("The extension didn't find this browser's Google sign-in for Messages: %w.", err)
		}
		return cookies, nil
	}
	cookies, err := signin.FromPaste(q.SignIn)
	if err != nil {
		return nil, errors.New("That doesn't look like the copied request: " + err.Error())
	}
	return cookies, nil
}

// origin is the address the page is served from, as a browser names it.
func (a *app) origin() string { return "http://" + a.hosts[0] }

func (a *app) handleConnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		signInReq
		Again bool `json:"again"` // pair again even if paired
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.c.demo {
		a.addNotice("The demo phone doesn't need connecting.")
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	cookies, err := a.cookiesFrom(req.signInReq)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	session := a.c.path("session.json")
	err = a.start("pair", func(ctx context.Context, j *job) (any, error) {
		if gm.HasPairing(session) && !req.Again {
			// Already paired: a fresh sign-in is enough, if the phone still knows the pairing.
			a.update(func() { j.Line = "Checking the sign-in…" })
			email, err := gm.RefreshSignIn(ctx, session, a.log, cookies)
			if err == nil {
				a.c.signIn.put(cookies)
				a.update(func() { j.Email, j.Line = email, "Signed in as "+email+". Checking the connection…" })
				src, _, err := a.c.open(ctx, a.log)
				if err == nil {
					src.Close()
					return map[string]string{"email": email}, nil
				}
				if !errors.Is(err, gm.ErrUnpaired) && !errors.Is(err, gm.ErrPairingReplaced) {
					return nil, err
				}
			} else if !strings.Contains(err.Error(), "paired using") {
				return nil, err
			}
			a.update(func() { j.Line = "Your phone no longer has msgprune's connection, so let's pair again." })
		}
		var account string
		err := gm.PairWithGoogle(ctx, session, a.log, cookies,
			func(email string) {
				account = email
				a.update(func() { j.Email, j.Line = email, "Signed in as "+email+". Looking for your phone…" })
			},
			func(emoji string) {
				a.update(func() { j.Emoji, j.Line = emoji, "On your phone, tap this emoji in Google Messages." })
			},
			func() {
				a.update(func() { j.Emoji, j.Line = "", "Your phone confirmed. Finishing up…" })
			})
		if err == nil {
			a.c.signIn.put(cookies)
		}
		return map[string]string{"email": account}, err
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// handleSignIn takes a fresh copy of the sign-in. A run that's waiting for one gets it. With
// nothing waiting, one from the browser extension keeps the pairing's sign-in fresh.
func (a *app) handleSignIn(w http.ResponseWriter, r *http.Request) {
	var req signInReq
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	cookies, err := a.cookiesFrom(req)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.mu.Lock()
	wait := a.signIn
	a.signIn = nil
	a.mu.Unlock()
	if wait != nil {
		wait.reply <- cookies
		writeJSON(w, map[string]any{"ok": true, "used": "run"})
		return
	}
	if req.Sealed == nil {
		jsonError(w, http.StatusConflict, "Nothing is waiting for a sign-in right now.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	used, err := a.keepSignIn(ctx, cookies)
	switch {
	case errors.Is(err, gm.ErrNotPaired):
		jsonError(w, http.StatusConflict, friendly(err))
	case err != nil:
		jsonError(w, http.StatusBadRequest, friendly(err))
	default:
		writeJSON(w, map[string]any{"ok": true, "used": used})
	}
}

// keepSignIn takes a fresher copy of the sign-in for the pairing msgprune has. It asks Google
// whether the copy works (and is for the same account), then gives it to the connection that's
// open, or saves it for the next one. used says which: "same" if msgprune had it already.
func (a *app) keepSignIn(ctx context.Context, cookies map[string]string) (used string, err error) {
	if a.c.demo {
		return "", gm.ErrNotPaired
	}
	a.keepMu.Lock()
	defer a.keepMu.Unlock()
	if maps.Equal(a.c.signIn.latest(), cookies) {
		return "same", nil
	}
	session := a.c.path("session.json")
	if _, err := gm.CheckSignIn(ctx, session, a.log, cookies); err != nil {
		return "", err
	}
	if a.c.signIn.put(cookies) {
		return "live", nil // the open connection has it, and saved it
	}
	// No connection is open. If nothing is running either, save it for whatever runs next; a run
	// that's between connections takes it from the keeper as it opens the next one.
	a.mu.Lock()
	defer a.mu.Unlock() // no job starts while this saves
	if a.job != nil && a.job.Running {
		return "next", nil
	}
	if err := gm.StoreSignIn(session, cookies); err != nil {
		return "", err
	}
	return "saved", nil
}

// ----- scan ---------------------------------------------------------------------------------------

func (a *app) handleScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Refresh bool `json:"refresh"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	err := a.start("scan", func(ctx context.Context, j *job) (any, error) {
		invPath := a.c.path("inventory.json")
		inv, err := scan.Load(invPath)
		if err != nil {
			return nil, err
		}
		a.update(func() { j.Line = "Connecting to your phone…" })
		restoring, err := a.c.runScan(ctx, a.log, inv, scanRun{Refresh: req.Refresh, Workers: 4, PageSize: 100,
			OnProgress: func(p scan.Progress) {
				a.update(func() { j.Done, j.Total, j.Line = p.Done, p.Total, p.Line })
			}})
		if err != nil {
			return summarize(inv, 0), err
		}
		_ = os.WriteFile(a.c.path("last-scan.txt"), []byte(report.Scan(inv, 15, restoring)), 0o600)
		return summarize(inv, 0), nil
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// ----- report -------------------------------------------------------------------------------------

// Everything is counted, not sized: Google reports no size for most older attachments, and for
// videos there's nothing to estimate one from.

type tally struct {
	Count int `json:"count"`
}

type kindRow struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	tally
}

type yearRow struct {
	Year int `json:"year"`
	tally
}

// convRow counts a conversation's messages that are just a photo, video or file.
type convRow struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Group  bool   `json:"group"`
	Photos int    `json:"photos"`
	Videos int    `json:"videos"`
	Other  int    `json:"other"`
	tally
}

func (c *convRow) add(kind string) {
	c.Count++
	switch kind {
	case "image":
		c.Photos++
	case "video":
		c.Videos++
	default:
		c.Other++
	}
}

type summary struct {
	When          time.Time `json:"when"`
	Complete      bool      `json:"complete"`
	Conversations int       `json:"conversations"`
	Messages      int       `json:"messages"`
	OnPhone       tally     `json:"onPhone"`   // messages with attachments that are on the phone
	Deletable     tally     `json:"deletable"` // of those, the ones with no text
	WithText      tally     `json:"withText"`
	ByKind        []kindRow `json:"byKind,omitempty"`
	ByYear        []yearRow `json:"byYear,omitempty"`
	Convs         []convRow `json:"convs,omitempty"`
}

// summarize sums up an inventory; top > 0 adds the breakdowns, with that many conversations.
func summarize(inv *scan.Inventory, top int) summary {
	s := summary{When: inv.UpdatedAt, Complete: inv.Complete(), Conversations: len(inv.Convs)}
	kinds := map[string]int{}
	years := map[int]int{}
	var convs []convRow
	for _, c := range inv.Convs {
		s.Messages += c.Messages
		cr := convRow{ID: c.ID, Name: c.Name, Group: c.IsGroup}
		for _, m := range c.Items {
			if !m.OnPhone {
				continue
			}
			s.OnPhone.Count++
			kinds[m.Category()]++
			years[m.Time.Year()]++
			if m.HasText {
				s.WithText.Count++
				continue
			}
			s.Deletable.Count++
			cr.add(m.Category())
		}
		if top > 0 && cr.Count > 0 {
			convs = append(convs, cr)
		}
	}
	if top == 0 {
		return s
	}
	for _, k := range []string{"image", "video", "audio", "other"} {
		if n := kinds[k]; n > 0 {
			s.ByKind = append(s.ByKind, kindRow{Kind: k, Label: report.CategoryName(k), tally: tally{n}})
		}
	}
	for y, n := range years {
		s.ByYear = append(s.ByYear, yearRow{Year: y, tally: tally{n}})
	}
	sort.Slice(s.ByYear, func(i, j int) bool { return s.ByYear[i].Year < s.ByYear[j].Year })
	sort.Slice(convs, func(i, j int) bool {
		if convs[i].Count != convs[j].Count {
			return convs[i].Count > convs[j].Count
		}
		return convs[i].Name < convs[j].Name
	})
	s.Convs = convs[:min(top, len(convs))]
	return s
}

func (a *app) handleReport(w http.ResponseWriter, r *http.Request) {
	inv, err := a.inventory()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if inv.Empty() {
		writeJSON(w, map[string]any{})
		return
	}
	writeJSON(w, summarize(inv, 30))
}

// ----- clean up -----------------------------------------------------------------------------------

type filterReq struct {
	Kinds     []string `json:"kinds"`
	OlderThan string   `json:"olderThan"` // "", or like 3mo, 1y
	Skip      []string `json:"skip"`      // conversation IDs
}

func (q filterReq) filters() (prune.Filters, error) {
	f := prune.Filters{Types: map[string]bool{}}
	for _, k := range q.Kinds {
		switch k {
		case "image", "video", "audio", "other":
			f.Types[k] = true
		default:
			return f, fmt.Errorf("unknown kind %q", k)
		}
	}
	if len(f.Types) == 0 {
		return f, errors.New("Pick at least one kind of attachment.")
	}
	if q.OlderThan != "" {
		var err error
		if f.Before, err = ui.ParseCutoff(q.OlderThan, time.Now()); err != nil {
			return f, err
		}
	}
	if len(q.Skip) > 0 {
		f.SkipIDs = map[string]bool{}
		for _, id := range q.Skip {
			f.SkipIDs[id] = true
		}
	}
	return f, nil
}

type previewSummary struct {
	tally
	Kinds  string    `json:"kinds"` // like "408 videos, 12 photos"
	First  time.Time `json:"first,omitzero"`
	Last   time.Time `json:"last,omitzero"`
	ByKind []kindRow `json:"byKind"`
	Convs  []convRow `json:"convs"`
	Rules  string    `json:"rules"`
}

func preview(cands []prune.Candidate, f prune.Filters) previewSummary {
	p := previewSummary{Rules: prune.DescribeRules(f), Kinds: prune.Kinds(cands), ByKind: []kindRow{}, Convs: []convRow{}}
	kinds := map[string]int{}
	convs := map[*scan.Conv]*convRow{}
	for _, c := range cands {
		p.Count++
		if p.First.IsZero() || c.Msg.Time.Before(p.First) {
			p.First = c.Msg.Time
		}
		if c.Msg.Time.After(p.Last) {
			p.Last = c.Msg.Time
		}
		kinds[c.Msg.Category()]++
		if convs[c.Conv] == nil {
			convs[c.Conv] = &convRow{ID: c.Conv.ID, Name: c.Conv.Name, Group: c.Conv.IsGroup}
		}
		convs[c.Conv].add(c.Msg.Category())
	}
	for _, k := range []string{"image", "video", "audio", "other"} {
		if n := kinds[k]; n > 0 {
			p.ByKind = append(p.ByKind, kindRow{Kind: k, Label: report.CategoryName(k), tally: tally{n}})
		}
	}
	for _, c := range convs {
		p.Convs = append(p.Convs, *c)
	}
	sort.Slice(p.Convs, func(i, j int) bool {
		if p.Convs[i].Count != p.Convs[j].Count {
			return p.Convs[i].Count > p.Convs[j].Count
		}
		return p.Convs[i].Name < p.Convs[j].Name
	})
	p.Convs = p.Convs[:min(8, len(p.Convs))]
	return p
}

func (a *app) handlePreview(w http.ResponseWriter, r *http.Request) {
	var q filterReq
	if err := readJSON(r, &q); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := q.filters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	inv, err := a.inventory()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, preview(prune.Select(inv, f), f))
}

type deleteResult struct {
	Deleted     int     `json:"deleted"`
	Kinds       string  `json:"kinds"` // what was asked for, like "408 videos"
	Confirmed   int     `json:"confirmed"`
	Unconfirmed int     `json:"unconfirmed"`
	Failed      int     `json:"failed"`
	CheckedBy   string  `json:"checkedBy"`
	PerSecond   float64 `json:"perSecond"`
	Journal     string  `json:"journal"`
}

func (a *app) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		filterReq
		Confirm string `json:"confirm"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.ToLower(strings.TrimSpace(req.Confirm)) != "delete" {
		jsonError(w, http.StatusBadRequest, "Type delete to confirm.")
		return
	}
	f, err := req.filters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	err = a.start("delete", func(ctx context.Context, j *job) (any, error) {
		inv, err := scan.Load(a.c.path("inventory.json"))
		if err != nil {
			return nil, err
		}
		cands := prune.Select(inv, f)
		if len(cands) == 0 {
			return nil, errors.New("Nothing matches these choices any more.")
		}
		a.update(func() { j.Total, j.Line = len(cands), "Connecting to your phone…" })
		res, err := a.c.runPrune(ctx, a.log, inv, cands, pruneRun{Rules: prune.DescribeRules(f),
			OnProgress: func(p prune.Progress) {
				a.update(func() { j.Done, j.Total, j.Line = p.Done, p.Total, p.Line })
			}})
		a.update(func() { j.Done = len(cands) })
		return deleteResult{Deleted: res.Deleted, Kinds: prune.Kinds(cands), Confirmed: res.Confirmed,
			Unconfirmed: res.Unconfirmed, Failed: res.Failed, CheckedBy: res.CheckedBy, PerSecond: res.PerSecond,
			Journal: ui.Home(res.Journal)}, err
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
