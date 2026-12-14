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
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/adb"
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
	if err := c.initBackend(); err != nil {
		return err
	}
	singleInstance := !*noBrowser && *port == 0
	if singleInstance {
		if reused, url := tryReuseRunningInstance(ctx, c.dir(), openBrowser); reused {
			fmt.Println("msgprune is already running — opened it in your browser.")
			fmt.Println("  " + url)
			return nil
		}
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
	if singleInstance {
		_ = writeRunningInstance(c.dir(), runningInstance{
			Port:     p,
			Key:      a.key,
			Instance: a.instance,
			PID:      os.Getpid(),
		})
		defer removeRunningInstance(c.dir(), a.instance)
	}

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

var (
	openBrowser = openBrowserNative
	findBrowser = signin.FindBrowser
	withBrowser = signin.WithBrowser
)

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
	instance  string
	ext       *extensionInfo
	keepMu    sync.Mutex // one fresh sign-in is checked at a time
	usbClient *adb.Client

	mu         sync.Mutex
	job        *job        // the current or last job
	unpairing  bool        // true while POST /api/unpair is tearing down the pairing
	signIn     *signInWait // a run waiting for a fresh copy of the sign-in
	notices    []appNotice
	usbScan    *adb.ScanSummary // latest USB MMS scan summary
	usbScanMod time.Time
	cache      struct {
		mod time.Time
		inv *scan.Inventory
	}
}

// job is one long task: connecting, scanning or deleting. One runs at a time.
type job struct {
	Kind      string    `json:"kind"` // pair, scan, delete, usb-scan, usb-prune
	Running   bool      `json:"running"`
	Stopped   bool      `json:"stopped,omitempty"`
	Started   time.Time `json:"started"`
	Done      int       `json:"done"`
	Total     int       `json:"total"`
	Line      string    `json:"line,omitempty"`
	Email     string    `json:"email,omitempty"`
	Emoji     string    `json:"emoji,omitempty"`
	QRSVG     string    `json:"qrSvg,omitempty"`
	QRAttempt int       `json:"qrAttempt,omitempty"`
	Error     string    `json:"error,omitempty"`
	Result    any       `json:"result,omitempty"`
	cancel    context.CancelFunc
}

type signInAttempt struct {
	cookies map[string]string
	done    chan error
}

type signInWait struct {
	MidRun bool `json:"midRun"`
	reply  chan signInAttempt
	done   chan struct{}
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
	c.getSignIn = a.waitForValidatedSignIn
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
	mux.HandleFunc("POST /api/connect/qr", a.handleConnectQR)
	mux.HandleFunc("POST /api/connect/window", a.handleConnectWindow)
	mux.HandleFunc("POST /api/signin", a.handleSignIn)
	mux.HandleFunc("POST /api/signin/window", a.handleSignInWindow)
	mux.HandleFunc("POST /api/unpair", a.handleUnpair)
	mux.HandleFunc("POST /api/extension/show", a.handleShowExtension)
	mux.HandleFunc("POST /api/extension/prove", a.handleProve)
	mux.HandleFunc("POST /api/pick-folder", a.handlePickFolder)
	mux.HandleFunc("POST /api/open-folder", a.handleOpenFolder)
	mux.HandleFunc("POST /api/scan", a.handleScan)
	mux.HandleFunc("POST /api/preview", a.handlePreview)
	mux.HandleFunc("POST /api/delete", a.handleDelete)
	mux.HandleFunc("GET /api/usb/status", a.handleUSBStatus)
	mux.HandleFunc("POST /api/usb/doctor", a.handleUSBDoctor)
	mux.HandleFunc("POST /api/usb/scan", a.handleUSBScan)
	mux.HandleFunc("POST /api/usb/preview", a.handleUSBPreview)
	mux.HandleFunc("POST /api/usb/prune", a.handleUSBPrune)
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

func readOptionalJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(r.Body).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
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

func (a *app) addNoticeOnce(msg string) {
	a.mu.Lock()
	for _, n := range a.notices {
		if n.Msg == msg {
			a.mu.Unlock()
			return
		}
	}
	a.notices = append(a.notices, appNotice{At: time.Now(), Msg: msg})
	if len(a.notices) > 6 {
		a.notices = a.notices[len(a.notices)-6:]
	}
	a.mu.Unlock()
	notice(msg)
}

// waitForSignIn is how a run gets a fresh copy of the sign-in in the app: the page asks for one.
func (a *app) waitForSignIn(ctx context.Context, midRun bool) (map[string]string, error) {
	return a.waitForValidatedSignIn(ctx, midRun, nil)
}

func (a *app) waitForValidatedSignIn(ctx context.Context, midRun bool, validate func(map[string]string) error) (map[string]string, error) {
	w := &signInWait{MidRun: midRun, reply: make(chan signInAttempt), done: make(chan struct{})}
	a.mu.Lock()
	a.signIn = w
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.signIn == w {
			a.signIn = nil
		}
		a.mu.Unlock()
		close(w.done)
	}()
	fmt.Fprintln(os.Stderr, "\a\nGoogle ended msgprune's sign-in. The app's page is asking for a fresh copy.")
	for {
		select {
		case attempt := <-w.reply:
			if validate == nil {
				a.mu.Lock()
				if a.signIn == w {
					a.signIn = nil
				}
				a.mu.Unlock()
				attempt.done <- nil
				return attempt.cookies, nil
			}
			err := validate(attempt.cookies)
			if err == nil {
				a.mu.Lock()
				if a.signIn == w {
					a.signIn = nil
				}
				a.mu.Unlock()
				attempt.done <- nil
				return attempt.cookies, nil
			}
			attempt.done <- errors.New(friendly(err))
			if !isRetryableSignInErr(err) {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// inventory loads the last scan, reusing it while the file hasn't changed.
func (a *app) inventory() (*scan.Inventory, error) {
	a.c.invMu.Lock()
	defer a.c.invMu.Unlock()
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
		if errors.Is(err, scan.ErrCorruptInventory) {
			a.addNoticeOnce("The saved scan file (inventory.json) was unreadable and has been backed up; scan again.")
			a.log.Warn().Err(err).Msg("Corrupt inventory backed up")
		}
		return nil, err
	}
	a.mu.Lock()
	a.cache.mod, a.cache.inv = st.ModTime(), inv
	a.mu.Unlock()
	return inv, nil
}

func (a *app) hasFakeBackend() bool {
	if a.c.fakeBackend {
		return true
	}
	_, ok := a.c.gmBackend().(*gm.FakeBackend)
	return ok
}

func (a *app) browserInfo() (available bool, name string) {
	_, name, ok := findBrowser()
	if ok {
		return true, name
	}
	if a.hasFakeBackend() {
		return true, "Simulated Browser"
	}
	return false, ""
}

func (a *app) defaultBackupDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "Pictures", "msgprune-backups")
	}
	return filepath.Join(a.c.dir(), "backups")
}

func (a *app) handleState(w http.ResponseWriter, r *http.Request) {
	connection := "none"
	b := a.c.gmBackend()
	session := a.c.path("session.json")
	switch {
	case a.c.demo:
		connection = "demo"
	case b.HasActiveSignIn(session):
		connection = "paired"
	case b.HasPairing(session):
		connection = "signin-ended"
	}
	browserAvailable, browserName := a.browserInfo()
	st := map[string]any{
		"version":          version,
		"connection":       connection,
		"dataDir":          ui.Home(a.c.dir()),
		"loginURL":         signin.LoginURL,
		"instance":         a.instance,
		"browserAvailable": browserAvailable,
		"browserName":      browserName,
		"defaultBackupDir": a.defaultBackupDir(),
	}
	if a.ext != nil {
		st["extension"] = a.ext
	}
	if inv, err := a.inventory(); err == nil && !inv.Empty() {
		st["scan"] = summarize(inv, 0)
	}
	if usbScan := a.currentUSBScan(); usbScan != nil {
		st["usbScan"] = usbScan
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

// ----- jobs ---------------------------------------------------------------------------------------

var errBusy = errors.New("msgprune is busy with something else: wait for it, or stop it first")

// start runs a job in the background, unless one is running already.
func (a *app) start(kind string, run func(ctx context.Context, j *job) (any, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unpairing || (a.job != nil && a.job.Running) {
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
	case errors.Is(err, gm.ErrWrongAccount):
		return err.Error()
	case errors.Is(err, gm.ErrNetwork):
		return "Couldn't reach Google Messages. Check that this computer is online and try again."
	case errors.Is(err, gm.ErrPairingReplaced):
		return "Your phone stopped using msgprune's connection, most likely because Messages for Web was paired in a " +
			"browser since (the phone keeps one web connection at a time). Use \"Connect again\" in step 1."
	case errors.Is(err, gm.ErrNoResponse):
		return err.Error() + ". If you paired or opened Messages for Web in a browser since, that may have replaced " +
			"msgprune's connection: use \"Connect again\" in step 1."
	case errors.Is(err, gm.ErrSwitchedToGoogle):
		return "Your phone is set to Google Account pairing. Connect with Google Sign-In in step 1, or tap " +
			"\"Switch to QR pairing\" under Messages > Device pairing on your phone."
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

func (a *app) browserSignIn(ctx context.Context) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fb, ok := a.c.gmBackend().(*gm.FakeBackend); ok {
		return fb.WindowSignInCookies(), nil
	}
	browser, _, ok := findBrowser()
	if !ok {
		return nil, errors.New("Couldn't find Chrome, Edge, Brave, Chromium or Vivaldi to open a sign-in window. Use QR pairing or copy the sign-in by hand instead.")
	}
	return withBrowser(ctx, browser, nil)
}

func (a *app) pairWithCookies(ctx context.Context, j *job, cookies map[string]string, again bool) (any, error) {
	b := a.c.gmBackend()
	session := a.c.path("session.json")
	if b.HasPairing(session) && !again {
		// Already paired: a fresh sign-in is enough, if the phone still knows the pairing.
		a.update(func() { j.Line = "Checking the sign-in…" })
		email, err := b.RefreshSignIn(ctx, session, a.log, cookies)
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
		} else {
			return nil, err
		}
		a.update(func() { j.Line = "Your phone no longer has msgprune's connection, so let's pair again." })
	}
	var account string
	err := b.PairWithGoogle(ctx, session, a.log, cookies, gm.PairCallbacks{
		OnAccount: func(email string) {
			account = email
			a.update(func() { j.Email, j.Line = email, "Signed in as "+email+". Looking for your phone…" })
		},
		OnEmoji: func(emoji string) {
			a.update(func() { j.Emoji, j.Line = emoji, "On your phone, tap this emoji in Google Messages." })
		},
		OnConfirmed: func() {
			a.update(func() { j.Emoji, j.Line = "", "Your phone confirmed. Finishing up…" })
		},
	})
	if err == nil {
		a.c.signIn.put(cookies)
	}
	return map[string]string{"email": account}, err
}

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
	err = a.start("pair", func(ctx context.Context, j *job) (any, error) {
		return a.pairWithCookies(ctx, j, cookies, req.Again)
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *app) handleConnectQR(w http.ResponseWriter, r *http.Request) {
	if a.c.demo {
		a.addNotice("The demo phone doesn't need connecting.")
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	b := a.c.gmBackend()
	session := a.c.path("session.json")
	err := a.start("pair", func(ctx context.Context, j *job) (any, error) {
		a.update(func() { j.Line = "Generating QR code…" })
		defer a.update(func() { j.QRSVG = "" })
		err := b.PairWithQR(ctx, session, a.log, func(code string, attempt int) {
			svg := qrToSVG(code)
			a.update(func() {
				j.QRSVG = svg
				j.QRAttempt = attempt
				j.Line = "Scan this QR code with Google Messages on your phone."
			})
		}, 10)
		if err != nil {
			return nil, err
		}
		a.c.signIn.clear()
		return map[string]string{"mode": "qr"}, nil
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *app) handleConnectWindow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Again bool `json:"again"`
	}
	if err := readOptionalJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.c.demo {
		a.addNotice("The demo phone doesn't need connecting.")
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	err := a.start("pair", func(ctx context.Context, j *job) (any, error) {
		a.update(func() { j.Line = "Sign in to Google in the window that just opened…" })
		cookies, err := a.browserSignIn(ctx)
		if err != nil {
			return nil, err
		}
		return a.pairWithCookies(ctx, j, cookies, req.Again)
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *app) submitSignInWait(w http.ResponseWriter, r *http.Request, wait *signInWait, cookies map[string]string) {
	attempt := signInAttempt{cookies: cookies, done: make(chan error, 1)}
	select {
	case wait.reply <- attempt:
	case <-wait.done:
		jsonError(w, http.StatusConflict, "Nothing is waiting for a sign-in right now.")
		return
	case <-r.Context().Done():
		return
	case <-a.ctx.Done():
		jsonError(w, http.StatusConflict, "msgprune is stopping.")
		return
	}
	select {
	case err := <-attempt.done:
		if err != nil {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ok": true, "used": "run"})
	case <-wait.done:
		jsonError(w, http.StatusConflict, "The run stopped waiting for a sign-in.")
	case <-r.Context().Done():
	case <-a.ctx.Done():
		jsonError(w, http.StatusConflict, "msgprune is stopping.")
	}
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
	unpairing := a.unpairing
	a.mu.Unlock()
	if wait != nil {
		a.submitSignInWait(w, r, wait, cookies)
		return
	}
	if req.Sealed == nil {
		jsonError(w, http.StatusConflict, "Nothing is waiting for a sign-in right now.")
		return
	}
	if unpairing {
		jsonError(w, http.StatusConflict, errBusy.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	used, err := a.keepSignIn(ctx, cookies)
	switch {
	case errors.Is(err, gm.ErrNotPaired), errors.Is(err, errBusy):
		jsonError(w, http.StatusConflict, friendly(err))
	case err != nil:
		jsonError(w, http.StatusBadRequest, friendly(err))
	default:
		writeJSON(w, map[string]any{"ok": true, "used": used})
	}
}

func (a *app) handleSignInWindow(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	wait := a.signIn
	a.mu.Unlock()
	if wait == nil {
		jsonError(w, http.StatusConflict, "Nothing is waiting for a sign-in right now.")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-wait.done:
			cancel()
		case <-a.ctx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	cookies, err := a.browserSignIn(ctx)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		select {
		case <-wait.done:
			jsonError(w, http.StatusConflict, "The run stopped waiting for a sign-in.")
			return
		case <-a.ctx.Done():
			jsonError(w, http.StatusConflict, "msgprune is stopping.")
			return
		default:
		}
		jsonError(w, http.StatusBadRequest, friendly(err))
		return
	}
	a.submitSignInWait(w, r, wait, cookies)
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
	a.mu.Lock()
	unpairing := a.unpairing
	a.mu.Unlock()
	if unpairing {
		return "", errBusy
	}
	if maps.Equal(a.c.signIn.latest(), cookies) {
		return "same", nil
	}
	b := a.c.gmBackend()
	session := a.c.path("session.json")
	if _, err := b.CheckSignIn(ctx, session, a.log, cookies); err != nil {
		return "", err
	}
	// No connection is open or an unpair started while CheckSignIn ran: guard with a.mu.
	a.mu.Lock()
	defer a.mu.Unlock() // no job or unpair starts while this saves
	if a.unpairing {
		return "", errBusy
	}
	if a.c.signIn.put(cookies) {
		return "live", nil // the open connection has it, and saved it
	}
	if a.job != nil && a.job.Running {
		return "next", nil
	}
	if err := b.StoreSignIn(session, cookies); err != nil {
		return "", err
	}
	return "saved", nil
}

func (a *app) handleUnpair(w http.ResponseWriter, r *http.Request) {
	if a.c.demo {
		jsonError(w, http.StatusBadRequest, "Demo mode has nothing to unpair.")
		return
	}
	a.mu.Lock()
	if a.unpairing || (a.job != nil && a.job.Running) {
		a.mu.Unlock()
		jsonError(w, http.StatusConflict, errBusy.Error())
		return
	}
	a.unpairing = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.unpairing = false
		a.mu.Unlock()
	}()

	a.keepMu.Lock()
	defer a.keepMu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	err := a.c.gmBackend().Unpair(ctx, a.c.path("session.json"), a.log)
	a.c.signIn.clear()
	a.mu.Lock()
	if a.job != nil && a.job.Kind == "pair" && !a.job.Running {
		a.job = nil
	}
	a.mu.Unlock()
	if err == nil || errors.Is(err, gm.ErrNotPaired) {
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	a.addNotice("Forgot the pairing on this computer, but couldn't tell the phone; remove it in Messages > Device pairing.")
	writeJSON(w, map[string]any{"ok": true, "warning": err.Error()})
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
		inv, err := a.c.loadInventory()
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
	Pinned bool   `json:"pinned,omitempty"`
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

// summarize sums up an inventory; top != 0 adds the breakdowns (top > 0 caps conversations, top < 0 keeps all).
func summarize(inv *scan.Inventory, top int) summary {
	s := summary{When: inv.UpdatedAt, Complete: inv.Complete(), Conversations: len(inv.Convs)}
	kinds := map[string]int{}
	years := map[int]int{}
	var convs []convRow
	for _, c := range inv.Convs {
		s.Messages += c.Messages
		cr := convRow{ID: c.ID, Name: c.Name, Group: c.IsGroup, Pinned: c.Pinned}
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
		if top != 0 && cr.Count > 0 {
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
	if top > 0 {
		s.Convs = convs[:min(top, len(convs))]
	} else {
		s.Convs = convs
	}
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
	writeJSON(w, summarize(inv, -1))
}

// ----- clean up -----------------------------------------------------------------------------------

type filterReq struct {
	Kinds      []string `json:"kinds"`
	OlderThan  string   `json:"olderThan"` // "", 30d, 3mo, 1y, "custom", or YYYY-MM-DD
	Before     string   `json:"before"`    // custom cutoff when olderThan is "custom" or ""
	ConvMode   string   `json:"convMode"`  // "", "skip", "only"
	Only       []string `json:"only"`      // conversation IDs
	Skip       []string `json:"skip"`      // conversation IDs
	Limit      int      `json:"limit"`
	SaveTo     string   `json:"saveTo"`
	SkipPinned bool     `json:"skipPinned"`
	GroupMode  string   `json:"groupMode"` // "", "all", "skip", "only"
	Direction  string   `json:"direction"` // "", "all", "sent", "received"
	Protocol   string   `json:"protocol"`  // "", "all", "rcs", "mms"
}

func normalizeSaveTo(raw string) (string, error) {
	saveTo := strings.TrimSpace(raw)
	if saveTo == "~" || strings.HasPrefix(saveTo, "~/") || strings.HasPrefix(saveTo, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if saveTo == "~" {
				saveTo = home
			} else {
				saveTo = filepath.Join(home, saveTo[2:])
			}
		}
	}
	if saveTo != "" {
		if st, err := os.Stat(saveTo); err == nil && !st.IsDir() {
			return "", fmt.Errorf("%s is a file, not a folder", ui.Home(saveTo))
		}
	}
	return saveTo, nil
}

func (q filterReq) filters() (prune.Filters, string, error) {
	f := prune.Filters{Types: map[string]bool{}}
	for _, k := range q.Kinds {
		switch k {
		case "image", "video", "audio", "other":
			f.Types[k] = true
		default:
			return f, "", fmt.Errorf("unknown kind %q", k)
		}
	}
	if len(f.Types) == 0 {
		return f, "", errors.New("Pick at least one kind of attachment.")
	}
	if q.Limit < 0 {
		return f, "", errors.New("Limit must be 0 or greater.")
	}
	switch strings.ToLower(strings.TrimSpace(q.ConvMode)) {
	case "", "skip", "only":
	default:
		return f, "", fmt.Errorf("unknown conversation mode %q (want skip or only)", q.ConvMode)
	}
	cutoff := strings.TrimSpace(q.OlderThan)
	switch {
	case cutoff == "custom":
		custom := strings.TrimSpace(q.Before)
		if custom == "" {
			return f, "", errors.New("Enter a custom date or age (for example 2024-01-31 or 90d).")
		}
		var err error
		if f.Before, err = ui.ParseCutoff(custom, time.Now()); err != nil {
			return f, "", err
		}
	case cutoff != "":
		var err error
		if f.Before, err = ui.ParseCutoff(cutoff, time.Now()); err != nil {
			return f, "", err
		}
	case strings.TrimSpace(q.Before) != "":
		var err error
		if f.Before, err = ui.ParseCutoff(strings.TrimSpace(q.Before), time.Now()); err != nil {
			return f, "", err
		}
	}
	if len(q.Only) > 0 {
		f.OnlyIDs = map[string]bool{}
		for _, id := range q.Only {
			if id = strings.TrimSpace(id); id != "" {
				f.OnlyIDs[id] = true
			}
		}
	}
	if len(q.Skip) > 0 {
		f.SkipIDs = map[string]bool{}
		for _, id := range q.Skip {
			if id = strings.TrimSpace(id); id != "" {
				f.SkipIDs[id] = true
			}
		}
	}
	f.Limit = q.Limit
	f.SkipPinned = q.SkipPinned
	f.GroupMode = q.GroupMode
	f.Direction = q.Direction
	f.Protocol = q.Protocol
	if err := f.Validate(); err != nil {
		return f, "", err
	}
	saveTo, err := normalizeSaveTo(q.SaveTo)
	if err != nil {
		return f, "", err
	}
	return f, saveTo, nil
}

type backupPreview struct {
	SaveTo       string `json:"saveTo"`
	Downloadable int    `json:"downloadable"`
	PhoneUpload  int    `json:"phoneUpload,omitempty"`
	MissingKey   int    `json:"missingKey"`
	KnownBytes   int64  `json:"knownBytes"`
	Warning      string `json:"warning,omitempty"`
}

type previewSummary struct {
	tally
	Kinds  string         `json:"kinds"` // like "408 videos, 12 photos"
	First  time.Time      `json:"first,omitzero"`
	Last   time.Time      `json:"last,omitzero"`
	ByKind []kindRow      `json:"byKind"`
	Convs  []convRow      `json:"convs"`
	Rules  string         `json:"rules"`
	Limit  int            `json:"limit,omitempty"`
	Backup *backupPreview `json:"backup,omitempty"`
}

func preview(cands []prune.Candidate, f prune.Filters, saveTo string) previewSummary {
	p := previewSummary{Rules: prune.DescribeRules(f), Kinds: prune.Kinds(cands), Limit: f.Limit, ByKind: []kindRow{}, Convs: []convRow{}}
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
			convs[c.Conv] = &convRow{ID: c.Conv.ID, Name: c.Conv.Name, Group: c.Conv.IsGroup, Pinned: c.Conv.Pinned}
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
	if saveTo != "" && len(cands) > 0 {
		bp := prune.CheckBackup(cands)
		b := &backupPreview{
			SaveTo:       ui.Home(saveTo),
			Downloadable: bp.Downloadable,
			PhoneUpload:  bp.PhoneUpload,
			MissingKey:   bp.MissingKey,
			KnownBytes:   bp.KnownBytes,
		}
		if bp.MissingKey > 0 {
			b.Warning = fmt.Sprintf("%s missing a download key and cannot be saved (%s downloadable).",
				ui.Plural(bp.MissingKey, "message is", "messages are"),
				ui.Plural(bp.Downloadable, "message is", "messages are"))
		}
		p.Backup = b
	}
	return p
}

func (a *app) handlePreview(w http.ResponseWriter, r *http.Request) {
	var q filterReq
	if err := readJSON(r, &q); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	f, saveTo, err := q.filters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	convMode := strings.ToLower(strings.TrimSpace(q.ConvMode))
	if (convMode == "only" || len(q.Only) > 0) && len(f.OnlyIDs) == 0 {
		writeJSON(w, preview(nil, f, saveTo))
		return
	}
	inv, err := a.inventory()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, preview(prune.Select(inv, f), f, saveTo))
}

type deleteResult struct {
	Deleted     int     `json:"deleted"`
	Kinds       string  `json:"kinds"` // what was asked for, like "408 videos"
	Confirmed   int     `json:"confirmed"`
	Unconfirmed int     `json:"unconfirmed"`
	Failed      int     `json:"failed"`
	AlreadyGone int     `json:"alreadyGone"`
	Saved       int     `json:"saved"`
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
	f, saveTo, err := req.filters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	convMode := strings.ToLower(strings.TrimSpace(req.ConvMode))
	if (convMode == "only" || len(req.Only) > 0) && len(f.OnlyIDs) == 0 {
		jsonError(w, http.StatusBadRequest, "Pick at least one conversation.")
		return
	}
	err = a.start("delete", func(ctx context.Context, j *job) (any, error) {
		inv, err := a.c.loadInventory()
		if err != nil {
			return nil, err
		}
		cands := prune.Select(inv, f)
		if len(cands) == 0 {
			return nil, errors.New("Nothing matches these choices any more.")
		}
		a.update(func() { j.Total, j.Line = len(cands), "Connecting to your phone…" })
		res, err := a.c.runPrune(ctx, a.log, inv, cands, pruneRun{
			SaveTo: saveTo,
			Rules:  prune.DescribeRules(f),
			OnProgress: func(p prune.Progress) {
				a.update(func() { j.Done, j.Total, j.Line = p.Done, p.Total, p.Line })
			},
		})
		if err == nil {
			a.update(func() { j.Done = len(cands) })
		}
		kinds := res.DeletedKinds
		if kinds == "" && res.Deleted == len(cands) {
			kinds = prune.Kinds(cands)
		}
		return deleteResult{
			Deleted:     res.Deleted,
			Kinds:       kinds,
			Confirmed:   res.Confirmed,
			Unconfirmed: res.Unconfirmed,
			Failed:      res.Failed,
			AlreadyGone: res.AlreadyGone,
			Saved:       res.Saved,
			CheckedBy:   res.CheckedBy,
			PerSecond:   res.PerSecond,
			Journal:     ui.Home(res.Journal),
		}, err
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
