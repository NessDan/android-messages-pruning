// Command msgprune frees up space in Google Messages by deleting photo and video messages,
// keeping every message that has text. It connects the way Messages for Web does.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"github.com/rs/zerolog"
	"rsc.io/qr"

	"github.com/NessDan/android-messages-pruning/internal/gm"
	"github.com/NessDan/android-messages-pruning/internal/prune"
	"github.com/NessDan/android-messages-pruning/internal/report"
	"github.com/NessDan/android-messages-pruning/internal/scan"
	"github.com/NessDan/android-messages-pruning/internal/signin"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

var version = "0.2.0-dev"

const usage = `msgprune: free up space in Google Messages by deleting photos and videos,
keeping every message that has text. Connects like Messages for Web; nothing to install on the phone.

Usage:
  msgprune                   Open the app in your browser: connect, scan and clean up there
  msgprune pair              Link to your phone (copy a sign-in from your browser, tap the emoji)
  msgprune scan              Count the photos, videos and files on your phone (read-only)
  msgprune prune [options]   Preview what would be deleted; add --apply to delete
  msgprune status            Show pairing and the last scan
  msgprune unpair            Unlink from your phone
  msgprune version

Try it without a phone:  msgprune --demo   (or msgprune --demo scan)

Run "msgprune <command> -h" for a command's options.
`

type common struct {
	dataDir     string
	demo        bool
	verbose     bool
	fakeBackend bool
	fakeConfig  string
	fastTimers  bool
	paste       bool
	backend     gm.Backend
	// The app sets these: how a run gets a fresh copy of the Google sign-in, and where notices
	// go. The commands leave them nil and ask, or print, in the terminal.
	getSignIn func(ctx context.Context, midRun bool, validate func(map[string]string) error) (map[string]string, error)
	notify    func(msg string)
	// signIn passes the newest copy of the Google sign-in on to each connection.
	signIn keeper
	// invMu serializes inventory.json reads and atomic rewrites (critical on Windows, where
	// os.Rename over an open file fails with Access is denied).
	invMu sync.Mutex
}

func (c *common) gmBackend() gm.Backend {
	if c.backend != nil {
		return c.backend
	}
	return gm.LiveBackend{}
}

// say passes a notice on to the person.
func (c *common) say(msg string) {
	if c.notify != nil {
		c.notify(msg)
		return
	}
	notice(msg)
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.dataDir, "data-dir", "", "where msgprune keeps its pairing, scan and journals (default: your config folder)")
	fs.BoolVar(&c.demo, "demo", false, "use a made-up demo phone instead of yours")
	fs.BoolVar(&c.verbose, "verbose", false, "print debug logs")
	fs.BoolVar(&c.fakeBackend, "fake-backend", false, "use the offline fake phone backend (for testing)")
	fs.StringVar(&c.fakeConfig, "fake-config", "", "JSON config or file path for --fake-backend")
}

func (c *common) initBackend() error {
	if c.backend != nil {
		return nil
	}
	if strings.TrimSpace(c.fakeConfig) != "" && !c.fakeBackend {
		c.fakeBackend = true
	}
	if c.demo && c.fakeBackend {
		return errors.New("cannot combine --demo and --fake-backend")
	}
	if !c.fakeBackend {
		return nil
	}
	spec := strings.TrimSpace(c.fakeConfig)
	if spec == "" {
		spec = strings.TrimSpace(os.Getenv("MSGPRUNE_FAKE_CONFIG"))
	}
	cfg, err := gm.LoadFakeConfig(spec)
	if err != nil {
		return err
	}
	fb, err := gm.NewFakeBackend(c.dir(), cfg)
	if err != nil {
		return err
	}
	c.backend = fb
	c.fastTimers = cfg.FastTimers
	return nil
}

func (c *common) dir() string {
	if c.dataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			base = "."
		}
		c.dataDir = filepath.Join(base, "msgprune")
	}
	if c.demo {
		return filepath.Join(c.dataDir, "demo")
	}
	return c.dataDir
}

func (c *common) path(name string) string { return filepath.Join(c.dir(), name) }

func (c *common) logger() (zerolog.Logger, func()) {
	_ = os.MkdirAll(c.dir(), 0o700)
	var writers []io.Writer
	f, err := os.OpenFile(c.path("msgprune.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		writers = append(writers, f)
	}
	if c.verbose {
		writers = append(writers, zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.Kitchen})
	}
	if len(writers) == 0 {
		return zerolog.Nop(), func() {}
	}
	log := zerolog.New(redactWriter{zerolog.MultiLevelWriter(writers...)}).With().Timestamp().Logger().Level(zerolog.DebugLevel)
	return log, func() {
		if f != nil {
			f.Close()
		}
	}
}

func notice(msg string) {
	if ui.IsTerminal(os.Stderr) {
		fmt.Fprintf(os.Stderr, "\r\033[K! %s\n", msg)
	} else {
		fmt.Fprintf(os.Stderr, "! %s\n", msg)
	}
}

// open connects to the phone (or the demo phone).
func (c *common) open(ctx context.Context, log zerolog.Logger) (gm.Source, bool, error) {
	if c.demo && c.backend == nil {
		src, err := gm.DemoPhone(c.path("demo-state.json"))
		return src, false, err
	}
	b := c.gmBackend()
	session := c.path("session.json")
	if fresh := c.signIn.latest(); fresh != nil {
		// A fresher sign-in may have arrived while nothing was connected to take it.
		if err := b.StoreSignIn(session, fresh); err != nil && !errors.Is(err, gm.ErrNotPaired) {
			log.Warn().Err(err).Msg("Couldn't save the fresher sign-in")
		}
	}
	fmt.Fprint(os.Stderr, "Connecting to your phone… ")
	src, err := b.Open(ctx, session, log, c.say)
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return nil, false, err
	}
	fmt.Fprintln(os.Stderr, "connected.")
	c.signIn.attach(src)
	return src, src.Restoring(), nil
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// Allow global flags before the command (msgprune --demo scan).
	var pre []string
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-h" || args[0] == "--help" || args[0] == "-help" {
			fmt.Print(usage)
			return 0
		}
		if args[0] == "--version" || args[0] == "-version" {
			fmt.Println("msgprune", version)
			return 0
		}
		pre = append(pre, args[0])
		if (args[0] == "--data-dir" || args[0] == "-data-dir" || args[0] == "--fake-config" || args[0] == "-fake-config") && len(args) > 1 {
			pre = append(pre, args[1])
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		args = []string{"app"} // what double-clicking msgprune does: open the app
	}
	cmd, rest := args[0], append(pre, args[1:]...)
	// SIGHUP too: closing the terminal should still clean up (e.g. the sign-in window's profile).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // the first Ctrl-C stops msgprune cleanly; a second one ends it at once
	}()
	var err error
	switch cmd {
	case "app":
		err = cmdApp(ctx, rest)
	case "pair":
		err = cmdPair(ctx, rest)
	case "scan":
		err = cmdScan(ctx, rest)
	case "prune":
		err = cmdPrune(ctx, rest)
	case "status":
		err = cmdStatus(rest)
	case "unpair":
		err = cmdUnpair(ctx, rest)
	case "inspect": // hidden: anonymized attachment details for troubleshooting
		err = cmdInspect(ctx, rest)
	case "version":
		fmt.Println("msgprune", version)
	case "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q.\n\n%s", cmd, usage)
		return 2
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(os.Stderr, "\nStopped.")
		return 130
	default:
		fmt.Fprintf(os.Stderr, "\n%s\n", err)
		return 1
	}
}

func newFlags(name, help string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "%s\n\nOptions:\n", help)
		fs.PrintDefaults()
	}
	return fs
}

// ----- pair ---------------------------------------------------------------------------------------

func cmdPair(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("pair", "msgprune pair: link msgprune to your phone through your Google account, the way\n"+
		"Messages for Web pairs. You copy one request from your own browser, which carries your Google\n"+
		"sign-in, then tap a matching emoji on your phone.")
	c.register(fs)
	force := fs.Bool("force", false, "pair again even if already paired")
	window := fs.Bool("window", false, "instead, sign in to Google in a separate temporary browser window msgprune opens")
	paste := fs.Bool("paste", false, "paste the copied request into the terminal instead of reading it from the clipboard")
	qrMode := fs.Bool("qr", false, "use the older QR-code pairing (only if your phone still shows \"QR code scanner\")")
	png := fs.String("png", "", "with --qr: also save the QR code as a PNG image at this path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	c.paste = *paste
	if c.demo {
		demoPair()
		return nil
	}
	session := c.path("session.json")
	log, closeLog := c.logger()
	defer closeLog()
	b := c.gmBackend()
	if *qrMode {
		return pairWithQR(ctx, b, session, log, *png)
	}
	var reuse map[string]string
	if b.HasPairing(session) && !*force {
		// Already paired: just give the pairing a fresh sign-in (no emoji), and check it still works.
		cookies, err := refreshSignIn(ctx, &c, log, false)
		if err == nil {
			fmt.Println("Next: msgprune scan")
			return nil
		}
		if !errors.Is(err, gm.ErrUnpaired) {
			return err
		}
		fmt.Println("  Your phone no longer has msgprune's pairing, so let's pair again (you'll tap an emoji).")
		fmt.Println()
		reuse = cookies
	}
	fmt.Println("Link msgprune to your phone, the way Messages for Web does (with your Google account).")
	fmt.Println()
	cookies := reuse
	var err error
	switch {
	case cookies != nil:
		fmt.Println("Step 1 of 2: using the sign-in you just copied.")
	case *window:
		cookies, err = signInWithWindow(ctx)
	default:
		cookies, err = signInWithOwnBrowser(ctx, *paste)
	}
	if err != nil {
		return err
	}
	err = b.PairWithGoogle(ctx, session, log, cookies, gm.PairCallbacks{
		OnAccount: func(email string) {
			fmt.Printf("  Signed in as %s.\n\n", email)
			fmt.Println("Step 2 of 2: confirm on your phone")
			fmt.Println("  Looking for your phone…")
		},
		OnEmoji: func(emoji string) {
			fmt.Println("  Your phone should now show a pairing request in Google Messages, with a few")
			fmt.Println("  emoji to choose from (open Messages on the phone if you don't see it). Tap this one:")
			fmt.Println()
			fmt.Printf("        %s\n", emoji)
			fmt.Println()
			fmt.Println("  Waiting for your phone (the request lasts a couple of minutes)… Ctrl-C to cancel")
		},
	})
	if err != nil {
		return err
	}
	fmt.Println()
	pairedMessage()
	return nil
}

// signInWithOwnBrowser has the person copy one request to messages.google.com from their own
// browser, carrying its Google sign-in.
func signInWithOwnBrowser(ctx context.Context, paste bool) (map[string]string, error) {
	onClipboard := signin.WriteClipboard(signin.LoginURL) == nil
	fmt.Println("Step 1 of 2: copy a Google sign-in from your browser")
	fmt.Println("  1. Go to this address in your browser" + map[bool]string{true: " (it's on your clipboard):", false: ":"}[onClipboard])
	fmt.Println("       " + signin.LoginURL)
	fmt.Println("     Pick (or sign in to) the Google account your phone's Messages uses. It ends on a plain-text page.")
	fmt.Println("  2. Right-click anywhere on that page and choose Inspect.")
	fmt.Println("     (Safari: turn on Settings > Advanced > \"Show features for web developers\" first, then")
	fmt.Println("     right-click > Inspect Element.)")
	fmt.Println("  3. In the panel that opens, click the Network tab.")
	fmt.Println("  4. Reload the page (Cmd-R on a Mac, Ctrl-R on Windows). A list of requests appears.")
	fmt.Println("  5. Right-click \"config?pli=1\" at the top of that list > Copy > Copy all as cURL.")
	fmt.Println("     (Firefox: Copy Value > Copy as cURL. Safari: Copy as cURL. On Windows, pick the \"(bash)\" one.)")
	if paste {
		fmt.Println("  6. Paste it here and press Enter. Nothing is shown while you paste; it holds a sign-in.")
	} else {
		fmt.Println("  6. Come back here and press Enter. msgprune reads it from your clipboard, then clears")
		fmt.Println("     the clipboard. (If you use a clipboard history app, delete that entry afterwards.)")
	}
	fmt.Println("  Google ends this copy about 20 minutes later while that browser keeps running; msgprune then")
	fmt.Println("  asks for a fresh one. Quit that browser during long runs, and the copy keeps working.")
	fmt.Println()
	return readCopiedSignIn(ctx, paste)
}

// readCopiedSignIn waits for the copied request (clipboard or hidden paste) and parses it.
func readCopiedSignIn(ctx context.Context, paste bool) (map[string]string, error) {
	for attempt := 1; ; attempt++ {
		var text string
		var err error
		if paste {
			fmt.Print("  Paste the copied request: ")
			text, err = signin.ReadHiddenPaste()
			fmt.Println()
			if errors.Is(err, signin.ErrCancelled) {
				return nil, context.Canceled
			}
		} else {
			fmt.Print("  Press Enter once it's copied (Ctrl-C to cancel)… ")
			if _, err := ui.ReadLine(ctx); err != nil {
				fmt.Println()
				return nil, context.Canceled
			}
			text, err = signin.ReadClipboard()
			if errors.Is(err, signin.ErrNoClipboard) {
				fmt.Println("  No clipboard tool found, so paste it instead.")
				paste = true
				continue
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		cookies, perr := signin.FromPaste(text)
		if perr == nil {
			if !paste {
				_ = signin.ClearClipboard()
			}
			fmt.Println("  Got it.")
			fmt.Println()
			return cookies, nil
		}
		if attempt >= 5 {
			return nil, perr
		}
		fmt.Printf("  That didn't work: %v\n  Try again.\n", perr)
	}
}

func isRetryableSignInErr(err error) bool {
	return errors.Is(err, gm.ErrSignInNotRecognised) ||
		errors.Is(err, gm.ErrWrongAccount) ||
		errors.Is(err, gm.ErrNetwork)
}

// refreshSignIn gives the existing pairing a freshly copied Google sign-in and checks it connects.
// midRun is true when it interrupts a scan or prune.
func refreshSignIn(ctx context.Context, c *common, log zerolog.Logger, midRun bool) (map[string]string, error) {
	var cookies map[string]string
	var email string
	var err error
	if c.getSignIn != nil {
		cookies, err = c.getSignIn(ctx, midRun, func(try map[string]string) error {
			e, err := c.gmBackend().RefreshSignIn(ctx, c.path("session.json"), log, try)
			if err != nil {
				return err
			}
			email = e
			c.signIn.put(try)
			return nil
		})
		if err != nil {
			return nil, err
		}
		c.say("Signed in again as " + email + ".")
	} else {
		fmt.Println()
		if midRun {
			// Ring the terminal bell: this can happen long into a run, while nobody's looking.
			fmt.Println("\aGoogle ended msgprune's sign-in (your browser refreshed it). To carry on, copy it again:")
		} else {
			fmt.Println("msgprune is already paired with your phone; it just needs a fresh copy of your Google sign-in.")
		}
		fmt.Println("  1. Open https://messages.google.com/web/config; right-click the page > Inspect > Network tab")
		fmt.Println("     (skip this if it's still open).")
		fmt.Println("  2. Reload the page (Cmd-R on a Mac, Ctrl-R on Windows).")
		fmt.Println("  3. Right-click \"config?pli=1\" > Copy > Copy all as cURL, then press Enter here (Ctrl-C to stop).")
		for {
			cookies, err = readCopiedSignIn(ctx, !midRun && c.paste)
			if err != nil {
				return nil, err
			}
			email, err = c.gmBackend().RefreshSignIn(ctx, c.path("session.json"), log, cookies)
			if err == nil {
				break
			}
			if !midRun || !isRetryableSignInErr(err) {
				return cookies, err
			}
			fmt.Printf("  That didn't work: %v\n  Try again.\n", err)
		}
		c.signIn.put(cookies)
		fmt.Printf("  Signed in again as %s.\n", email)
	}
	if midRun {
		return cookies, nil // the scan or prune reconnects right away, which checks the pairing
	}
	// Check the phone still knows this pairing.
	src, _, err := c.open(ctx, log)
	if err != nil {
		return cookies, err
	}
	src.Close()
	fmt.Println()
	return cookies, nil
}

// canRefresh says whether an error can be fixed by copying the sign-in again, right now.
func (c *common) canRefresh(err error) bool {
	return !c.demo && errors.Is(err, gm.ErrSignInEnded) && (c.getSignIn != nil || ui.IsTerminal(os.Stdin))
}

// signInWithWindow opens a separate, temporary browser window for signing in.
func signInWithWindow(ctx context.Context) (map[string]string, error) {
	fmt.Println("Step 1 of 2: sign in to Google")
	browser, name, ok := signin.FindBrowser()
	if !ok {
		return nil, errors.New("couldn't find Chrome, Edge or Brave for the sign-in window; run `msgprune pair` without --window")
	}
	fmt.Printf("  A separate %s window is opening, with a temporary profile. Sign in with the Google\n", name)
	fmt.Println("  account your phone's Messages uses. msgprune only reads the sign-in cookies from that")
	fmt.Println("  window, then closes it and deletes the profile. Your password goes only to Google.")
	cookies, err := signin.WithBrowser(ctx, browser, func() {
		fmt.Println()
		fmt.Println("  Waiting for you to sign in… (Ctrl-C to cancel)")
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		err = fmt.Errorf("%w\n(Or pair from your own browser instead: msgprune pair)", err)
	}
	return cookies, err
}

func pairedMessage() {
	fmt.Println("Paired. msgprune can now read and delete messages the way Messages for Web can.")
	fmt.Println("It shows up on your phone under Messages > Device pairing. Remove it there or run")
	fmt.Println("`msgprune unpair` whenever you're done.")
	fmt.Println()
	fmt.Println("Next: msgprune scan   (read-only; counts the photos, videos and files)")
}

func demoPair() {
	fmt.Println("Link msgprune to your phone, the way Messages for Web does (with your Google account).")
	fmt.Println()
	fmt.Println("Step 1 of 2: copy a Google sign-in from your browser")
	fmt.Println("  1. Go to the address msgprune puts on your clipboard and pick the Google account your")
	fmt.Println("     phone's Messages uses. It ends on a plain-text page.")
	fmt.Println("  2. Right-click anywhere on that page and choose Inspect.")
	fmt.Println("  3. In the panel that opens, click the Network tab.")
	fmt.Println("  4. Reload the page (Cmd-R on a Mac, Ctrl-R on Windows). A list of requests appears.")
	fmt.Println("  5. Right-click \"config?pli=1\" at the top of that list > Copy > Copy all as cURL.")
	fmt.Println("  6. Come back here and press Enter. msgprune reads it from your clipboard, then clears it.")
	fmt.Println()
	fmt.Println("  Press Enter once it's copied (Ctrl-C to cancel)… ")
	fmt.Println("  Got it.")
	fmt.Println()
	fmt.Println("  Signed in as you@example.com.")
	fmt.Println()
	fmt.Println("Step 2 of 2: confirm on your phone")
	fmt.Println("  Looking for your phone…")
	fmt.Println("  Your phone should now show a pairing request in Google Messages, with a few")
	fmt.Println("  emoji to choose from (open Messages on the phone if you don't see it). Tap this one:")
	fmt.Println()
	fmt.Println("        🥳")
	fmt.Println()
	fmt.Println("  Waiting for your phone (the request lasts a couple of minutes)… Ctrl-C to cancel")
	fmt.Println()
	pairedMessage()
	fmt.Println("(Demo: nothing was opened or paired. Try: msgprune --demo scan)")
}

func pairWithQR(ctx context.Context, b gm.Backend, session string, log zerolog.Logger, png string) error {
	tty := ui.IsTerminal(os.Stdout)
	show := func(code string, attempt int) {
		pairScreen(code, attempt, tty)
		fmt.Printf("A new code appears every 30 seconds (this is code %d). Ctrl-C to cancel.\n", attempt)
		if png != "" {
			if img, err := qr.Encode(code, qr.L); err == nil {
				img.Scale = 8
				_ = os.WriteFile(png, img.PNG(), 0o600)
				fmt.Printf("The code is also saved as an image: %s\n", png)
			}
		}
	}
	if err := b.PairWithQR(ctx, session, log, show, 10); err != nil {
		return err
	}
	if tty {
		fmt.Print("\033[2J\033[H")
	}
	pairedMessage()
	return nil
}

func pairScreen(code string, attempt int, clear bool) {
	if clear {
		fmt.Print("\033[2J\033[H") // clear the screen for each fresh code
	}
	fmt.Println("Link msgprune to your phone, the same way Messages for Web links:")
	fmt.Println()
	fmt.Println("  1. On your phone, open Google Messages.")
	fmt.Println("  2. Tap your profile picture (top right), then Device pairing.")
	fmt.Println("  3. Tap QR code scanner and point it at this code:")
	fmt.Println()
	printQR(code)
}

// printQR draws the code in white-on-black blocks so it scans on light and dark terminals alike.
func printQR(code string) {
	var buf bytes.Buffer
	qrterminal.GenerateHalfBlock(code, qrterminal.L, &buf)
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		fmt.Printf("  \033[97;40m%s\033[0m\n", line)
	}
	fmt.Println()
}

// ----- scan ---------------------------------------------------------------------------------------

func cmdScan(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("scan", "msgprune scan: read every conversation and count the photos, videos and files. Changes nothing.")
	c.register(fs)
	refresh := fs.Bool("refresh", false, "re-read every conversation, not just ones with new messages")
	top := fs.Int("top", 15, "how many conversations to list")
	workers := fs.Int("workers", 4, "how many conversations to read at the same time")
	pageSize := fs.Int("page-size", 100, "messages per request, 1-100: phones send at most 100 (advanced)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *top < 0 {
		return errors.New("--top must be 0 or greater")
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	*pageSize = min(max(*pageSize, 1), 100)
	log, closeLog := c.logger()
	defer closeLog()
	invPath := c.path("inventory.json")
	inv, err := scan.Load(invPath)
	if err != nil {
		return err
	}
	restoring, err := c.runScan(ctx, log, inv, scanRun{Refresh: *refresh, Workers: *workers, PageSize: *pageSize})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "\nStopped. Run `msgprune scan` again to pick up where it left off.")
			return nil
		}
		return err
	}
	text := report.Scan(inv, *top, restoring)
	fmt.Println()
	fmt.Print(text)
	_ = os.WriteFile(c.path("last-scan.txt"), []byte(text), 0o600)
	fmt.Printf("\n(Saved to %s)\n", ui.Home(c.path("last-scan.txt")))
	return nil
}

// ----- prune --------------------------------------------------------------------------------------

func cmdPrune(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("prune", "msgprune prune: preview (default) or delete messages that are only a photo, video or file.\n"+
		"Messages with any text are never deleted. Works from your last `msgprune scan`.")
	c.register(fs)
	def := prune.DefaultFilters()
	types := fs.String("types", "image,video", "which kinds: image, video, audio, other (comma-separated)")
	olderThan := fs.String("older-than", "", "only messages older than this: 90d, 12w, 6mo, 2y or a date like 2024-01-31")
	var only, skip stringList
	fs.Var(&only, "only", "only conversations whose name or number matches (repeatable)")
	fs.Var(&skip, "skip", "leave conversations whose name or number matches alone (repeatable)")
	skipPinned := fs.Bool("skip-pinned", false, "skip pinned conversations")
	skipGroups := fs.Bool("skip-groups", false, "skip group chats")
	onlyGroups := fs.Bool("only-groups", false, "only include group chats")
	groups := fs.String("groups", "all", "filter group chats: all, skip, or only")
	direction := fs.String("direction", "all", "filter by direction: all, sent, or received")
	protocol := fs.String("protocol", "all", "filter by protocol: all, rcs, or mms")
	limit := fs.Int("limit", 0, "stop after the oldest this many messages (try 5 first)")
	apply := fs.Bool("apply", false, "actually delete (otherwise this only previews)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	saveTo := fs.String("save-to", "", "download a copy of each attachment to this folder before deleting it")
	noCheck := fs.Bool("no-check", false, "don't read deletions back to confirm them, for a phone too slow to answer;\n"+
		"trusts the phone's answer to each deletion and makes one per second")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (options start with --)", fs.Arg(0))
	}
	if *limit < 0 {
		return errors.New("--limit must be 0 or greater")
	}
	f := def
	var err error
	f.Types = map[string]bool{}
	for _, t := range strings.Split(*types, ",") {
		t = strings.TrimSpace(strings.ToLower(t))
		switch t {
		case "image", "images", "photo", "photos":
			f.Types["image"] = true
		case "video", "videos":
			f.Types["video"] = true
		case "audio":
			f.Types["audio"] = true
		case "other", "file", "files":
			f.Types["other"] = true
		case "":
		default:
			return fmt.Errorf("--types takes image, video, audio and/or other (got %q)", t)
		}
	}
	if len(f.Types) == 0 {
		return errors.New("--types needs at least one of image, video, audio, other")
	}
	if *olderThan != "" {
		if f.Before, err = ui.ParseCutoff(*olderThan, time.Now()); err != nil {
			return err
		}
	}
	var groupsSet bool
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "groups" {
			groupsSet = true
		}
	})
	var groupChoices int
	if *skipGroups {
		groupChoices++
		f.GroupMode = "skip"
	}
	if *onlyGroups {
		groupChoices++
		f.GroupMode = "only"
	}
	if groupsSet {
		groupChoices++
		f.GroupMode = *groups
	}
	if groupChoices > 1 {
		return errors.New("cannot combine --skip-groups, --only-groups, and --groups")
	}
	f.SkipPinned = *skipPinned
	f.Direction = *direction
	f.Protocol = *protocol
	f.Only, f.Skip, f.Limit = only, skip, *limit
	if err := f.Validate(); err != nil {
		return err
	}

	inv, err := scan.Load(c.path("inventory.json"))
	if err != nil {
		return err
	}
	if inv.Empty() {
		demo := ""
		if c.demo {
			demo = " --demo"
		}
		return fmt.Errorf("no scan yet: run `msgprune%s scan` first (it's read-only)", demo)
	}
	if !inv.Complete() {
		fmt.Println("Note: the last scan didn't finish, so some conversations aren't included. Run `msgprune scan` to complete it.")
	}
	if age := time.Since(inv.UpdatedAt); age > 24*time.Hour {
		fmt.Printf("Note: the last scan is %s old. New messages since then aren't included; run `msgprune scan` to update.\n",
			ui.Duration(age))
	}
	cands := prune.Select(inv, f)
	prune.PrintPlan(os.Stdout, cands, f, *apply, *saveTo)
	if len(cands) == 0 {
		fmt.Println("\nNothing to do.")
		return nil
	}
	if !*apply {
		demo := ""
		if c.demo {
			demo = " --demo"
		}
		fmt.Printf("\nNothing has been changed. To delete these, run the same command with --apply\n")
		fmt.Printf("(start small: msgprune%s prune ... --apply --limit 5, then check those on your phone).\n", demo)
		return nil
	}
	if !*yes {
		prompt := fmt.Sprintf("\nType 'delete' to delete %s (%s) from your phone, anything else to cancel: ",
			ui.Plural(len(cands), "message", "messages"), prune.Kinds(cands))
		if !ui.Confirm(ctx, prompt, "delete") {
			fmt.Println("Cancelled; nothing was deleted.")
			return nil
		}
	}
	log, closeLog := c.logger()
	defer closeLog()
	res, applyErr := c.runPrune(ctx, log, inv, cands, pruneRun{SaveTo: *saveTo, NoCheck: *noCheck, Rules: prune.DescribeRules(f)})
	fmt.Println()
	if res.Deleted > 0 || res.Failed > 0 || res.AlreadyGone > 0 {
		if res.Deleted > 0 || res.Failed > 0 {
			fmt.Printf("Deleted %s. No message with text was touched.\n", ui.Plural(res.Deleted, "message", "messages"))
		}
		if res.AlreadyGone > 0 {
			fmt.Printf("%s already gone, most likely deleted by an earlier run that stopped before confirming it.\n",
				ui.Plural(res.AlreadyGone, "message was", "messages were"))
		}
		if res.Failed > 0 {
			fmt.Printf("%s couldn't be deleted (details in the journal).\n", ui.Plural(res.Failed, "message", "messages"))
			if res.CheckedBy != "read-back" {
				fmt.Println("That includes any message an earlier, cut-off run had already deleted.")
			}
		}
		switch res.CheckedBy {
		case "notices":
			if res.Unconfirmed == 0 {
				fmt.Println("The phone confirmed every deletion.")
			} else {
				fmt.Printf("The phone confirmed %s; %s accepted but not confirmed yet.\n",
					ui.Count(res.Confirmed), ui.Plural(res.Unconfirmed, "was", "were"))
			}
			if res.PerSecond > 0 && !c.demo { // the demo phone answers instantly
				fmt.Printf("Pace: %.1f deletions a second, as fast as the phone confirmed them.\n", res.PerSecond)
			}
		case "nothing":
			fmt.Println("These deletions weren't checked (--no-check); the phone said yes to each one.")
		}
		if res.Saved > 0 {
			fmt.Printf("Copies saved: %s files in %s\n", ui.Count(res.Saved), ui.Home(*saveTo))
		}
		if res.Deleted > 0 && !c.demo {
			fmt.Println("These don't go to Messages' Trash, which only keeps whole conversations: they're gone for good.")
		}
	}
	if res.Interrupted {
		fmt.Println("Stopped early. Run the same command again to carry on.")
	}
	if res.Journal != "" {
		fmt.Printf("Journal: %s\n", ui.Home(res.Journal))
	}
	return applyErr
}

// ----- status / unpair ----------------------------------------------------------------------------

func cmdStatus(args []string) error {
	var c common
	fs := newFlags("status", "msgprune status: show pairing and the last scan.")
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	b := c.gmBackend()
	session := c.path("session.json")
	if c.demo {
		fmt.Println("Demo mode: using a made-up phone.")
	} else if b.HasActiveSignIn(session) {
		fmt.Println("Paired with a phone.")
	} else if b.HasPairing(session) {
		fmt.Println("Paired, but msgprune's Google sign-in needs refreshing: run `msgprune pair` (no emoji needed).")
	} else {
		fmt.Println("Not paired yet: run `msgprune pair`.")
	}
	inv, err := scan.Load(c.path("inventory.json"))
	if err == nil && !inv.Empty() {
		var n int
		for _, cv := range inv.Convs {
			for _, m := range cv.Items {
				if m.OnPhone {
					n++
				}
			}
		}
		state := "complete"
		if !inv.Complete() {
			state = "incomplete"
		}
		fmt.Printf("Last scan: %s (%s): %s conversations, %s messages with photos, videos or files.\n",
			inv.UpdatedAt.Format("2006-01-02 15:04"), state, ui.Count(len(inv.Convs)), ui.Count(n))
	} else {
		fmt.Println("No scan yet.")
	}
	fmt.Printf("msgprune's files: %s\n", ui.Home(c.dir()))
	return nil
}

func cmdUnpair(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("unpair", "msgprune unpair: unlink msgprune from your phone and forget the pairing.")
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	if c.demo {
		fmt.Println("Demo mode has nothing to unpair.")
		return nil
	}
	log, closeLog := c.logger()
	defer closeLog()
	err := c.gmBackend().Unpair(ctx, c.path("session.json"), log)
	if errors.Is(err, gm.ErrNotPaired) {
		fmt.Println("Not paired; nothing to do.")
		return nil
	}
	if err != nil {
		fmt.Println("Forgot the pairing on this computer, but couldn't tell the phone; remove it in Messages > Device pairing.")
		return err
	}
	fmt.Println("Unpaired. (Your last scan is kept; delete " + ui.Home(c.dir()) + " to remove everything.)")
	fmt.Println("To also end the Google sign-in msgprune used: Google Account > Security > Your devices.")
	return nil
}

// ----- inspect (hidden, for troubleshooting) ------------------------------------------------------

func cmdInspect(ctx context.Context, args []string) error {
	var c common
	fs := newFlags("inspect", "msgprune inspect: print anonymized details about attachments in your most recent\n"+
		"conversations, for troubleshooting. No names, numbers or message text are printed.")
	c.register(fs)
	nConvs := fs.Int("conversations", 5, "how many recent conversations")
	pages := fs.Int("pages", 3, "pages of 100 messages to read from each")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := c.initBackend(); err != nil {
		return err
	}
	log, closeLog := c.logger()
	defer closeLog()
	src, _, err := c.open(ctx, log)
	if err != nil {
		return err
	}
	defer src.Close()
	cli, ok := src.(gm.Inspector)
	if !ok {
		return errors.New("inspect needs a real phone")
	}
	convs, err := cli.RecentConversations(ctx, *nConvs)
	if err != nil {
		return err
	}
	type agg struct {
		n, sized int
		bytes    int64
	}
	byKind := map[string]*agg{}
	var all []gm.MediaDebug
	totalMsgs := 0
	for i, conv := range convs {
		start := time.Now()
		items, n, err := cli.InspectMedia(ctx, conv, *pages)
		fmt.Printf("conversation #%d: %d messages, %d attachments (%.1fs)\n", i+1, n, len(items), time.Since(start).Seconds())
		if err != nil {
			fmt.Printf("  error: %v\n", err)
		}
		totalMsgs += n
		all = append(all, items...)
	}
	for _, m := range all {
		k := m.Kind + " " + strings.SplitN(m.Mime+"/", "/", 2)[0]
		if byKind[k] == nil {
			byKind[k] = &agg{}
		}
		byKind[k].n++
		if m.Size > 0 {
			byKind[k].sized++
			byKind[k].bytes += m.Size
		}
	}
	fmt.Printf("\n%d messages, %d attachments\n", totalMsgs, len(all))
	fmt.Printf("%-16s %6s %8s %10s\n", "kind/type", "count", "w/ size", "known size")
	for k, a := range byKind {
		fmt.Printf("%-16s %6d %8d %10s\n", k, a.n, a.sized, ui.Size(a.bytes))
	}
	var ages [4]struct{ n, sized int }
	for _, m := range all {
		b := 3
		switch d := m.Age.Hours() / 24; {
		case d < 2:
			b = 0
		case d < 30:
			b = 1
		case d < 365:
			b = 2
		}
		ages[b].n++
		if m.Size > 0 {
			ages[b].sized++
		}
	}
	for i, label := range []string{"< 2 days", "2-30 days", "1-12 months", "older"} {
		fmt.Printf("  age %-12s %5d attachments, %5d with a size\n", label, ages[i].n, ages[i].sized)
	}
	fmt.Println("\nsample (kind status mime format size WxH inline id key thumb text age ext):")
	shown := 0
	for i, m := range all {
		if shown >= 30 {
			break
		}
		if i >= 8 && m.Age < 30*24*time.Hour { // a few recent ones, then older ones
			continue
		}
		shown++
		fmt.Printf("  %-4s %3d %-12s %-14s %9s %5dx%-5d %7d %-5v %-5v %-5v %-5v %5dd %s\n", m.Kind, m.Status, m.Mime,
			m.Format, ui.Size(m.Size), m.Width, m.Height, m.Inline, m.HasID, m.HasKey, m.HasThumb, m.HasText,
			int(m.Age.Hours()/24), m.NameExt)
	}
	return nil
}
