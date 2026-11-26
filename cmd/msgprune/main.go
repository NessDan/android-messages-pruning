// Command msgprune frees up space in Google Messages by deleting big photo and video messages,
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

const usage = `msgprune: free up space in Google Messages by deleting big photos and videos,
keeping every message that has text. Connects like Messages for Web; nothing to install on the phone.

Usage:
  msgprune pair              Link to your phone (copy a sign-in from your browser, tap the emoji)
  msgprune scan              See what's using the space (read-only)
  msgprune prune [options]   Preview what would be deleted; add --apply to delete
  msgprune status            Show pairing and the last scan
  msgprune unpair            Unlink from your phone
  msgprune version

Try it without a phone:  msgprune --demo scan

Run "msgprune <command> -h" for a command's options.
`

type common struct {
	dataDir string
	demo    bool
	verbose bool
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.dataDir, "data-dir", "", "where msgprune keeps its pairing, scan and journals (default: your config folder)")
	fs.BoolVar(&c.demo, "demo", false, "use a made-up demo phone instead of yours")
	fs.BoolVar(&c.verbose, "verbose", false, "print debug logs")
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
	if c.demo {
		src, err := gm.DemoPhone(c.path("demo-state.json"))
		return src, false, err
	}
	fmt.Fprint(os.Stderr, "Connecting to your phone… ")
	cli, err := gm.Open(ctx, c.path("session.json"), log, notice)
	if err != nil {
		fmt.Fprintln(os.Stderr)
		return nil, false, err
	}
	fmt.Fprintln(os.Stderr, "connected.")
	return cli, cli.Restoring(), nil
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
		if (args[0] == "--data-dir" || args[0] == "-data-dir") && len(args) > 1 {
			pre = append(pre, args[1])
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Print(usage)
		return 2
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
	if c.demo {
		demoPair()
		return nil
	}
	session := c.path("session.json")
	log, closeLog := c.logger()
	defer closeLog()
	if *qrMode {
		return pairWithQR(ctx, session, log, *png)
	}
	var reuse map[string]string
	if gm.HasPairing(session) && !*force {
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
	err = gm.PairWithGoogle(ctx, session, log, cookies,
		func(email string) {
			fmt.Printf("  Signed in as %s.\n\n", email)
			fmt.Println("Step 2 of 2: confirm on your phone")
			fmt.Println("  Looking for your phone…")
		},
		func(emoji string) {
			fmt.Println("  Your phone should now show a pairing request in Google Messages, with a few")
			fmt.Println("  emoji to choose from (open Messages on the phone if you don't see it). Tap this one:")
			fmt.Println()
			fmt.Printf("        %s\n", emoji)
			fmt.Println()
			fmt.Println("  Waiting for your phone (the request lasts a couple of minutes)… Ctrl-C to cancel")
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
	fmt.Println("     A normal tab works: your browser keeps refreshing that sign-in, so msgprune will ask you to")
	fmt.Println("     copy it again every 20 minutes or so. A private window you close afterwards (without")
	fmt.Println("     signing out) lasts for weeks instead.")
	fmt.Println("  2. Open the developer tools, click Network, and reload the page so a \"config\" request appears.")
	fmt.Println("       Chrome or Firefox: Cmd-Option-I (Ctrl-Shift-I on Windows).  Safari: Develop > Show Web")
	fmt.Println("       Inspector (turn on Settings > Advanced > \"Show features for web developers\" first).")
	fmt.Println("  3. Right-click \"config\" > Copy > Copy all as cURL  (Firefox: Copy Value > Copy as cURL;")
	fmt.Println("     Safari: Copy as cURL; on Windows pick the \"(bash)\" version).")
	if paste {
		fmt.Println("  4. Paste it here and press Enter. Nothing is shown while you paste; it holds a sign-in.")
	} else {
		fmt.Println("  4. Come back here and press Enter. msgprune reads it from your clipboard, then clears")
		fmt.Println("     the clipboard. (If you use a clipboard history app, delete that entry afterwards.)")
	}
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

// refreshSignIn gives the existing pairing a freshly copied Google sign-in and checks it connects.
// midRun is true when it interrupts a scan or prune.
func refreshSignIn(ctx context.Context, c *common, log zerolog.Logger, midRun bool) (map[string]string, error) {
	fmt.Println()
	if midRun {
		// Ring the terminal bell: this can happen long into a run, while nobody's looking.
		fmt.Println("\aGoogle ended msgprune's sign-in (your browser refreshed it). To carry on, copy it again:")
	} else {
		fmt.Println("msgprune is already paired with your phone; it just needs a fresh copy of your Google sign-in.")
	}
	fmt.Println("  Reload https://messages.google.com/web/config in your browser with the developer tools open on")
	fmt.Println("  Network, right-click \"config\" > Copy > Copy all as cURL, then press Enter here (Ctrl-C to stop).")
	cookies, err := readCopiedSignIn(ctx, false)
	if err != nil {
		return nil, err
	}
	email, err := gm.RefreshSignIn(ctx, c.path("session.json"), log, cookies)
	if err != nil {
		return cookies, err
	}
	fmt.Printf("  Signed in again as %s.\n", email)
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
	return !c.demo && errors.Is(err, gm.ErrSignInEnded) && ui.IsTerminal(os.Stdin)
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
	fmt.Println("Next: msgprune scan   (read-only; shows what's using the space)")
}

func demoPair() {
	fmt.Println("Link msgprune to your phone, the way Messages for Web does (with your Google account).")
	fmt.Println()
	fmt.Println("Step 1 of 2: copy a Google sign-in from your browser")
	fmt.Println("  1. Go to the address msgprune puts on your clipboard and pick the Google account your")
	fmt.Println("     phone's Messages uses. It ends on a plain-text page.")
	fmt.Println("  2. Open the developer tools, click Network, and reload the page.")
	fmt.Println("  3. Right-click \"config\" > Copy > Copy all as cURL.")
	fmt.Println("  4. Come back here and press Enter. msgprune reads it from your clipboard, then clears it.")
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

func pairWithQR(ctx context.Context, session string, log zerolog.Logger, png string) error {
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
	if err := gm.Pair(ctx, session, log, show, 10); err != nil {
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
	fs := newFlags("scan", "msgprune scan: read every conversation and show what's using the space. Changes nothing.")
	c.register(fs)
	refresh := fs.Bool("refresh", false, "re-read every conversation, not just ones with new messages")
	top := fs.Int("top", 15, "how many conversations to list")
	workers := fs.Int("workers", 4, "how many conversations to read at the same time")
	pageSize := fs.Int("page-size", 100, "messages per request, 1-100: phones send at most 100 (advanced)")
	if err := fs.Parse(args); err != nil {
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
	restoring, firstPass := false, true
	// A phone can stop answering for a few minutes in the middle of a long scan. The scan keeps its
	// place, so wait a minute and carry on, up to 5 times in a row without progress.
	failures := 0
	retryLater := func(err error, progressed bool) bool {
		if !gm.IsTransient(err) || ctx.Err() != nil {
			return false
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > 5 {
			return false
		}
		fmt.Fprintf(os.Stderr, "\n! %v\n  Trying again in a minute (Ctrl-C to stop; the scan keeps its place either way).\n", err)
		select {
		case <-time.After(time.Minute):
			return true
		case <-ctx.Done():
			return false
		}
	}
	stopped := func() error {
		fmt.Fprintln(os.Stderr, "\nStopped. Run `msgprune scan` again to pick up where it left off.")
		return nil
	}
	for {
		before := inv.MessageCount()
		src, r, err := c.open(ctx, log)
		if err != nil {
			if c.canRefresh(err) {
				if _, err := refreshSignIn(ctx, &c, log, true); err != nil {
					return err
				}
				continue
			}
			if retryLater(err, false) {
				continue
			}
			if ctx.Err() != nil {
				return stopped()
			}
			return err
		}
		if cli, ok := src.(*gm.Client); ok {
			cli.PageSize = int64(*pageSize)
		}
		// Only the first pass honours --refresh; after a sign-in refresh, carry on where it stopped.
		st, err := scan.Run(ctx, src, inv, scan.Options{Refresh: *refresh && firstPass, Workers: *workers,
			Save: func() error { return inv.Save(invPath) }})
		firstPass = false
		if cli, ok := src.(*gm.Client); ok {
			restoring = restoring || r || cli.Restoring()
		}
		src.Close()
		log.Info().Int("conversations", st.Conversations).Int("reread", st.Reread).Int("reused", st.Reused).
			Int("messages", st.Messages).Dur("took", st.Duration).Int("workers", *workers).
			Int("page_size", *pageSize).Bool("list_reused", st.ListReused).Err(err).Msg("Scan pass finished")
		if saveErr := inv.Save(invPath); err == nil {
			err = saveErr
		}
		if c.canRefresh(err) {
			if _, err := refreshSignIn(ctx, &c, log, true); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			if retryLater(err, inv.MessageCount() > before) {
				continue
			}
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return stopped()
			}
			return err
		}
		break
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
	minSize := fs.String("min-size", "5MB", "only messages whose attachments add up to at least this (e.g. 1MB, 20MB)")
	types := fs.String("types", "image,video", "which kinds: image, video, audio, other (comma-separated)")
	olderThan := fs.String("older-than", "", "only messages older than this: 90d, 12w, 6mo, 2y or a date like 2024-01-31")
	var only, skip stringList
	fs.Var(&only, "only", "only conversations whose name or number matches (repeatable)")
	fs.Var(&skip, "skip", "leave conversations whose name or number matches alone (repeatable)")
	limit := fs.Int("limit", 0, "stop after this many messages (try 5 first)")
	largest := fs.Bool("largest-first", false, "take the biggest first instead of the oldest first")
	apply := fs.Bool("apply", false, "actually delete (otherwise this only previews)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	saveTo := fs.String("save-to", "", "download a copy of each attachment to this folder before deleting it")
	noCheck := fs.Bool("no-check", false, "don't read deletions back to confirm them, for a phone too slow to answer;\n"+
		"trusts the phone's answer to each deletion and makes one per second")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (options start with --)", fs.Arg(0))
	}
	f := def
	var err error
	if f.MinSize, err = ui.ParseSize(*minSize); err != nil {
		return err
	}
	// A minimum you typed is a minimum: messages whose size is only a guess don't get a pass.
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "min-size" {
			f.UnknownSizes = false
		}
	})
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
	f.Only, f.Skip, f.Limit, f.LargestFirst = only, skip, *limit, *largest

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
	var total int64
	for _, cd := range cands {
		total += cd.Size
	}
	if !*yes {
		prompt := fmt.Sprintf("\nType 'delete' to delete %s (%s) from your phone, anything else to cancel: ",
			ui.Plural(len(cands), "message", "messages"), ui.Size(total))
		if !ui.Confirm(ctx, prompt, "delete") {
			fmt.Println("Cancelled; nothing was deleted.")
			return nil
		}
	}
	log, closeLog := c.logger()
	defer closeLog()
	var res prune.Result
	var applyErr error
	remaining := cands
	for {
		src, _, err := c.open(ctx, log)
		if err != nil {
			if c.canRefresh(err) {
				if _, err := refreshSignIn(ctx, &c, log, true); err != nil {
					return err
				}
				continue
			}
			return err
		}
		r, err := prune.Apply(ctx, remaining, prune.Options{
			Source:     src,
			Inventory:  inv,
			SaveInv:    func() error { return inv.Save(c.path("inventory.json")) },
			JournalDir: c.path("journals"),
			SaveTo:     *saveTo,
			NoCheck:    *noCheck,
			Rules:      prune.DescribeRules(f),
			Out:        os.Stdout,
		})
		src.Close()
		res.Deleted += r.Deleted
		res.Bytes += r.Bytes
		res.Failed += r.Failed
		res.Saved += r.Saved
		res.AlreadyGone += r.AlreadyGone
		res.Confirmed += r.Confirmed
		res.Unconfirmed += r.Unconfirmed
		if r.CheckedBy != "" {
			res.CheckedBy, res.PerSecond = r.CheckedBy, r.PerSecond
		}
		res.Interrupted = r.Interrupted
		res.Journal = r.Journal
		if c.canRefresh(err) {
			if _, err := refreshSignIn(ctx, &c, log, true); err != nil {
				return err
			}
			remaining = prune.StillPending(remaining)
			continue
		}
		applyErr = err
		break
	}
	fmt.Println()
	if res.Deleted > 0 || res.Failed > 0 {
		freed := ui.Size(res.Bytes)
		for _, cd := range cands {
			if cd.Msg.HasEstimate() {
				freed = "about " + freed
				break
			}
		}
		fmt.Printf("Deleted %s (%s). No message with text was touched.\n",
			ui.Plural(res.Deleted, "message", "messages"), freed)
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
			if res.PerSecond > 0 {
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
	if c.demo {
		fmt.Println("Demo mode: using a made-up phone.")
	} else if _, err := os.Stat(c.path("session.json")); err == nil {
		fmt.Println("Paired with a phone.")
	} else if gm.HasPairing(c.path("session.json")) {
		fmt.Println("Paired, but msgprune's Google sign-in needs refreshing: run `msgprune pair` (no emoji needed).")
	} else {
		fmt.Println("Not paired yet: run `msgprune pair`.")
	}
	inv, err := scan.Load(c.path("inventory.json"))
	if err == nil && !inv.Empty() {
		var n int
		var b int64
		estimated := false
		for _, cv := range inv.Convs {
			for _, m := range cv.Items {
				if m.OnPhone {
					n++
					b += m.MediaSize()
					estimated = estimated || m.HasEstimate()
				}
			}
		}
		state := "complete"
		if !inv.Complete() {
			state = "incomplete"
		}
		size := ui.Size(b)
		if estimated {
			size = "≈ " + size
		}
		fmt.Printf("Last scan: %s (%s): %s conversations, %s photos/videos/files, %s.\n",
			inv.UpdatedAt.Format("2006-01-02 15:04"), state, ui.Count(len(inv.Convs)), ui.Count(n), size)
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
	if c.demo {
		fmt.Println("Demo mode has nothing to unpair.")
		return nil
	}
	log, closeLog := c.logger()
	defer closeLog()
	err := gm.Unpair(ctx, c.path("session.json"), log)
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
	log, closeLog := c.logger()
	defer closeLog()
	src, _, err := c.open(ctx, log)
	if err != nil {
		return err
	}
	defer src.Close()
	cli, ok := src.(*gm.Client)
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
