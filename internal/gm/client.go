package gm

// The real phone, reached the way Messages for Web reaches it: through Google's relay, using
// libgm (https://github.com/mautrix/gmessages, AGPL-3.0), an open-source implementation of that
// protocol. Nothing here talks to the phone directly; the phone has to be online.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exhttp"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

const (
	conversationPageSize = 100
	messagePageSize      = 100
	rpcTimeout           = 90 * time.Second
	qrLifetime           = 30 * time.Second

	// Requests that take 3-5 seconds on an awake phone can take 20-40 on an idle or busy one.
	// After a few that slow in a row, msgprune suggests keeping the phone awake (once per run).
	slowReply       = 20 * time.Second
	slowRepliesSeen = 3
)

var (
	readyTimeout         = 90 * time.Second
	fullSizeWaitTimeout  = 60 * time.Second
	fullSizePollInterval = 12 * time.Second
	httpClientSettings   = exhttp.SensibleClientSettings
)

var _ MessageMediaDownloader = (*Client)(nil)

// LiveBackend implements Backend using Google Messages' real web relay via libgm.
type LiveBackend struct{}

func (LiveBackend) HasPairing(sessionPath string) bool      { return HasPairing(sessionPath) }
func (LiveBackend) HasActiveSignIn(sessionPath string) bool { return HasActiveSignIn(sessionPath) }
func (LiveBackend) Open(ctx context.Context, sessionPath string, log zerolog.Logger, notice Notice) (Source, error) {
	return Open(ctx, sessionPath, log, notice)
}
func (LiveBackend) PairWithGoogle(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string, cb PairCallbacks) error {
	return PairWithGoogle(ctx, sessionPath, log, cookies, cb.OnAccount, cb.OnEmoji, cb.OnConfirmed)
}
func (LiveBackend) PairWithQR(ctx context.Context, sessionPath string, log zerolog.Logger, showQR func(code string, attempt int), maxAttempts int) error {
	return Pair(ctx, sessionPath, log, showQR, maxAttempts)
}
func (LiveBackend) CheckSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error) {
	return CheckSignIn(ctx, sessionPath, log, cookies)
}
func (LiveBackend) RefreshSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error) {
	return RefreshSignIn(ctx, sessionPath, log, cookies)
}
func (LiveBackend) StoreSignIn(sessionPath string, cookies map[string]string) error {
	return StoreSignIn(sessionPath, cookies)
}
func (LiveBackend) Unpair(ctx context.Context, sessionPath string, log zerolog.Logger) error {
	return Unpair(ctx, sessionPath, log)
}

// Client is a Source backed by a real phone.
type Client struct {
	// PageSize is how many messages to ask for per request (default 100).
	PageSize int64

	cli       *libgm.Client
	auth      *libgm.AuthData
	path      string
	log       zerolog.Logger
	notice    Notice
	ready     chan struct{}
	readyOnce sync.Once
	fatal     chan error
	deleted   chan string // IDs from the phone's "deleted" updates
	// undecryptable counts messages from the phone that couldn't be decrypted (see decodeFailures).
	undecryptable atomic.Int32
	restoring     atomic.Bool
	saidOnce      sync.Map
	lastClaim     atomic.Int64
	saveLock      sync.Mutex
	revoked       atomic.Bool  // the phone dropped the pairing: the session file is useless now
	slowRun       atomic.Int32 // requests in a row that took longer than slowReply
	closed        atomic.Bool
	mediaMu       sync.Mutex
	mediaWaiters  map[string][]chan *gmproto.Message

	// Optional test hooks; nil in production (delegates to c.cli).
	fetchMessagesFn    func(ctx context.Context, convID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error)
	getFullSizeImageFn func(ctx context.Context, msgID, partID string) (*gmproto.GetFullSizeImageResponse, error)
	downloadMediaFn    func(ctx context.Context, mediaID string, key []byte) (io.ReadCloser, error)
	listConvsFn        func(ctx context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error)
}

func classifyFetchConfigErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrNetwork, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return fmt.Errorf("%w: %w", ErrNetwork, err)
	}
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) && httpErr.Resp != nil &&
		(httpErr.Resp.StatusCode >= 500 || httpErr.Resp.StatusCode == http.StatusTooManyRequests) {
		return fmt.Errorf("%w: %w", ErrNetwork, err)
	}
	return fmt.Errorf("%w: %w", ErrSignInRejected, err)
}

// Pair links msgprune to a phone with a QR code, like Messages for Web, and saves the session.
// showQR is called with the code to display (a fresh one every 30 seconds).
func Pair(ctx context.Context, sessionPath string, log zerolog.Logger, showQR func(code string, attempt int), maxAttempts int) error {
	ctx = log.WithContext(ctx)
	auth := libgm.NewAuthData()
	cli := libgm.NewClient(auth, nil, log, httpClientSettings)
	cli.SetEventHandler(func(evt any) { log.Debug().Type("event", evt).Msg("event while pairing") })
	paired := make(chan *gmproto.PairedData, 1)
	callback := func(data *gmproto.PairedData) {
		select {
		case paired <- data:
		default:
		}
	}
	cli.PairCallback.Store(&callback)
	if err := cli.FetchConfig(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var netErr net.Error
		if errors.As(err, &netErr) {
			return fmt.Errorf("%w: %w", ErrNetwork, err)
		}
		return fmt.Errorf("couldn't reach Google Messages (is this computer online?): %w", err)
	}
	pollCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer cli.Disconnect()
	code, err := cli.StartLogin(pollCtx)
	if err != nil {
		return fmt.Errorf("couldn't start pairing: %w", err)
	}
	showQR(code, 1)
	timer := time.NewTimer(qrLifetime)
	defer timer.Stop()
	for attempt := 1; ; {
		select {
		case <-paired:
			if err := saveAuth(sessionPath, auth); err != nil {
				return err
			}
			// Give the phone a moment to store the pairing before anything reconnects.
			time.Sleep(3 * time.Second)
			return nil
		case <-timer.C:
			attempt++
			if attempt > maxAttempts {
				return errors.New("timed out waiting for the QR code to be scanned; run `msgprune pair` to try again")
			}
			if code, err = cli.RefreshPhoneRelay(); err != nil {
				return fmt.Errorf("couldn't refresh the QR code: %w", err)
			}
			showQR(code, attempt)
			timer.Reset(qrLifetime)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// PairWithGoogle links msgprune to the phone through the Google account behind cookies (the
// way messages.google.com pairs today). account is called with the signed-in address, showEmoji
// with the emoji to tap on the phone, and confirmed (if set) as soon as the phone has confirmed;
// it returns a few seconds later, once the pairing is saved and the phone has stored it.
func PairWithGoogle(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string,
	account func(string), showEmoji func(string), confirmed func()) error {
	ctx = log.WithContext(ctx) // libgm logs pairing steps to the context's logger
	auth := libgm.NewAuthData()
	auth.SetCookies(cookies)
	cli := libgm.NewClient(auth, nil, log, httpClientSettings)
	cli.SetEventHandler(func(evt any) { log.Debug().Type("event", evt).Msg("event while pairing") })
	if err := cli.FetchConfig(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return classifyFetchConfigErr(err)
	}
	email := cli.Config.GetDeviceInfo().GetEmail()
	if email == "" {
		return ErrSignInNotRecognised
	}
	if account != nil {
		account(email)
	}
	emoji, sess, pollCancel, err := startGaiaPairingWithRetry(ctx, log,
		func(ctx, pollCtx context.Context, attempt int) (string, *libgm.PairingSession, error) {
			cli.GaiaHackyDeviceSwitcher = attempt
			return cli.StartGaiaPairing(ctx, pollCtx)
		},
		cli.Disconnect,
	)
	defer func() {
		if pollCancel != nil {
			pollCancel()
		}
		cli.Disconnect()
	}()
	if err != nil {
		return classifyGaiaStartErr(email, err)
	}
	showEmoji(emoji)
	if _, err := cli.FinishGaiaPairing(ctx, sess); err != nil {
		return classifyGaiaFinishErr(email, err)
	}
	if confirmed != nil {
		confirmed()
	}
	if err := saveAuth(sessionPath, auth); err != nil {
		return err
	}
	// Give the phone a moment to store the pairing before anything reconnects.
	time.Sleep(3 * time.Second)
	return nil
}

func startGaiaPairingWithRetry(
	ctx context.Context,
	log zerolog.Logger,
	start func(ctx, pollCtx context.Context, attempt int) (string, *libgm.PairingSession, error),
	disconnect func(),
) (string, *libgm.PairingSession, context.CancelFunc, error) {
	for attempt := 0; attempt <= 2; attempt++ {
		pollCtx, cancel := context.WithCancel(ctx)
		emoji, sess, err := start(ctx, pollCtx, attempt)
		if err == nil {
			return emoji, sess, cancel, nil
		}
		if !errors.Is(err, libgm.ErrHadMultipleDevices) || attempt == 2 || ctx.Err() != nil {
			return "", nil, cancel, err
		}
		log.Info().Int("attempt", attempt+1).Msg("Multiple devices on Google account; trying next device")
		cancel()
		disconnect()
	}
	return "", nil, func() {}, libgm.ErrHadMultipleDevices
}

func classifyGaiaStartErr(email string, err error) error {
	switch {
	case errors.Is(err, libgm.ErrNoDevicesFound):
		return fmt.Errorf("no phone is linked to %s in Google Messages. On your phone, open Messages, tap your "+
			"profile picture and make sure Device pairing uses this same Google account", email)
	case errors.Is(err, libgm.ErrPhoneNotFound):
		return fmt.Errorf("couldn't find your phone linked to %s in Google Messages (%w). Open Google Messages on your "+
			"phone, check Device pairing, and try again", email, err)
	case errors.Is(err, libgm.ErrPhoneInactive):
		return fmt.Errorf("your phone hasn't been active in Google Messages recently (%w). Unlock your phone, open "+
			"Google Messages while online, and try again", err)
	case errors.Is(err, libgm.ErrHadMultipleDevices):
		return fmt.Errorf("multiple phones are linked to %s in Google Messages and none answered in time (%w). "+
			"Remove old devices under Messages > Device pairing or try QR pairing", email, err)
	case errors.Is(err, events.ErrCallerNoPermission):
		return fmt.Errorf("Google didn't allow pairing for %s (%w). Sign in again with the Google account your phone's "+
			"Messages uses, or try QR pairing", email, err)
	case errors.Is(err, libgm.ErrPairingInitTimeout):
		return fmt.Errorf("your phone didn't answer (%w). Check it's on and online, then run `msgprune pair` again", err)
	default:
		return fmt.Errorf("couldn't start pairing: %w", err)
	}
}

func classifyGaiaFinishErr(email string, err error) error {
	switch {
	case errors.Is(err, libgm.ErrIncorrectEmoji):
		return errors.New("a different emoji was tapped on the phone; run `msgprune pair` to try again")
	case errors.Is(err, libgm.ErrPairingCancelled):
		return errors.New("pairing was cancelled on the phone")
	case errors.Is(err, libgm.ErrPairingTimeout):
		return errors.New("the phone wasn't confirmed in time; run `msgprune pair` to try again")
	case errors.Is(err, libgm.ErrPhoneInactive):
		return fmt.Errorf("your phone went inactive while pairing (%w). Unlock your phone, open Google Messages, and try again", err)
	case errors.Is(err, libgm.ErrPhoneNotFound):
		return fmt.Errorf("couldn't find your phone linked to %s in Google Messages (%w)", email, err)
	case errors.Is(err, events.ErrCallerNoPermission):
		return fmt.Errorf("Google didn't allow pairing for %s (%w). Sign in again or try QR pairing", email, err)
	default:
		return fmt.Errorf("pairing didn't finish: %w", err)
	}
}

func removeSessionFiles(sessionPath string) error {
	for _, p := range []string{sessionPath, sessionPath + ".ended"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Unpair ends the pairing on the phone's side and deletes the saved session.
func Unpair(ctx context.Context, sessionPath string, log zerolog.Logger) error {
	auth, err := loadAuth(sessionPath)
	if err != nil {
		if !errors.Is(err, ErrNotPaired) {
			log.Warn().Err(err).Str("path", sessionPath).Msg("Removed damaged session file during unpair")
		}
		if rmErr := removeSessionFiles(sessionPath); rmErr != nil {
			return rmErr
		}
		return ErrNotPaired
	}
	cli := libgm.NewClient(auth, nil, log, httpClientSettings)
	unpairErr := cli.Unpair(ctx)
	if rmErr := removeSessionFiles(sessionPath); rmErr != nil {
		return rmErr
	}
	return unpairErr
}

// Open connects with a saved session and waits until the phone accepts this computer as the
// active Messages for Web session.
func Open(ctx context.Context, sessionPath string, log zerolog.Logger, notice Notice) (*Client, error) {
	ctx = log.WithContext(ctx)
	auth, err := loadAuth(sessionPath)
	if err != nil {
		return nil, err
	}
	if notice == nil {
		notice = func(string) {}
	}
	c := &Client{auth: auth, path: sessionPath, log: log, notice: notice,
		ready: make(chan struct{}), fatal: make(chan error, 4), deleted: make(chan string, 4096),
		mediaWaiters: map[string][]chan *gmproto.Message{}}
	c.cli = libgm.NewClient(auth, nil, log.Hook(&decodeFailures{c: c}), httpClientSettings)
	c.cli.SetEventHandler(c.handleEvent)
	if err := c.cli.FetchConfig(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isCredentialError(err) {
			return nil, c.credentialError()
		}
		var netErr net.Error
		if errors.As(err, &netErr) {
			return nil, fmt.Errorf("%w: %w", ErrNetwork, err)
		}
		log.Warn().Err(err).Msg("Fetching the Messages for web config failed; continuing")
	} else if auth.IsGoogleAccount() && c.cli.Config.GetDeviceInfo().GetEmail() == "" {
		return nil, ErrSignInEnded
	}
	if err := c.cli.Connect(ctx); err != nil {
		if isCredentialError(err) {
			return nil, c.credentialError()
		}
		return nil, fmt.Errorf("couldn't connect to Google Messages: %w", err)
	}
	timer := time.NewTimer(readyTimeout)
	defer timer.Stop()
	select {
	case <-c.ready:
	case err := <-c.fatal:
		c.cli.Disconnect()
		return nil, err
	case <-timer.C:
		c.cli.Disconnect()
		return nil, c.noAnswer()
	case <-ctx.Done():
		c.cli.Disconnect()
		return nil, ctx.Err()
	}
	c.save()
	return c, nil
}

// noAnswer is why the phone never accepted this computer: usually it's off or offline, but if
// what it sent couldn't be decrypted, it's using a different pairing.
func (c *Client) noAnswer() error {
	if c.undecryptable.Load() >= 3 {
		return ErrPairingReplaced
	}
	return ErrNoResponse
}

// Restoring reports whether the phone said Messages is still restoring from a backup.
func (c *Client) Restoring() bool { return c.restoring.Load() }

// SetPageSize sets how many messages to ask for per request (<=0 uses default).
func (c *Client) SetPageSize(n int64) { c.PageSize = n }

func (c *Client) say(key, msg string) {
	if key != "" {
		if _, done := c.saidOnce.LoadOrStore(key, true); done {
			return
		}
	}
	c.notice(msg)
}

// decodeFailures counts messages from the phone that fail to decrypt. On their own they mean
// little: right after pairing again, hundreds of old ones meant for the previous pairing arrive.
// But a phone that also never accepts this computer is using another pairing: on a real phone,
// everything failed with "HMAC mismatch" after Messages for Web was paired in a browser, and
// msgprune could only say the phone wasn't answering.
type decodeFailures struct{ c *Client }

func (h *decodeFailures) Run(e *zerolog.Event, level zerolog.Level, msg string) {
	if level >= zerolog.ErrorLevel && msg == "Failed to decode incoming RPC message" {
		h.c.undecryptable.Add(1)
	}
}

func (c *Client) fail(err error) {
	select {
	case c.fatal <- err:
	default:
	}
}

func (c *Client) handleEvent(evt any) {
	switch e := evt.(type) {
	case *gmproto.UserAlertEvent:
		switch e.GetAlertType() {
		case gmproto.AlertType_BROWSER_ACTIVE:
			c.readyOnce.Do(func() { close(c.ready) })
		case gmproto.AlertType_BROWSER_INACTIVE, gmproto.AlertType_BROWSER_INACTIVE_FROM_TIMEOUT,
			gmproto.AlertType_BROWSER_INACTIVE_FROM_INACTIVITY:
			c.say("", "Messages for web was opened somewhere else, which pauses msgprune; taking over again. "+
				"(Close other Messages for web tabs while msgprune runs.)")
			go c.reclaim()
		case gmproto.AlertType_BR_MESSAGE_RESTORE_STARTED, gmproto.AlertType_BR_MESSAGE_RESTORING:
			c.restoring.Store(true)
			c.say("restore", "Note: your phone says Messages is still restoring messages from a backup, so "+
				"some history may be missing until it finishes.")
		case gmproto.AlertType_BR_MESSAGE_RESTORE_COMPLETED:
			c.restoring.Store(false)
		case gmproto.AlertType_MOBILE_BATTERY_LOW:
			c.say("battery", "Your phone's battery is low; plug it in so it keeps answering.")
		}
	case *events.PhoneNotResponding:
		c.say("", "Your phone isn't answering right now. Make sure it's on and online; msgprune keeps waiting.")
	case *events.PhoneRespondingAgain:
		c.say("", "Your phone is answering again.")
	case *events.ListenFatalError:
		switch {
		case errors.Is(e.Error, libgm.ErrPairingPermissionDenied), errors.Is(e.Error, libgm.ErrPairingKeysRejected):
			c.revoked.Store(true)
			c.fail(ErrUnpaired)
		case isCredentialError(e.Error):
			c.fail(c.credentialError())
		default:
			c.fail(fmt.Errorf("%w: %w", ErrConnectionLost, e.Error))
		}
	case *gmproto.RevokePairData:
		c.revoked.Store(true)
		c.fail(ErrUnpaired)
	case *events.GaiaLoggedOut:
		c.fail(ErrSignInEnded)
	case *events.AccountChange:
		if c.auth != nil && !c.auth.IsGoogleAccount() && e.GetEnabled() && !e.IsFake {
			c.fail(ErrSwitchedToGoogle)
		}
	case *events.AuthTokenRefreshed:
		c.save()
	case *libgm.WrappedMessage:
		c.notifyMediaWaiters(e.Message)
		// The phone sends these for new or changed messages, including (it seems) attachments it
		// uploads after msgprune lists them. Only what kind of update it was is logged, never content.
		media, withID, withThumb := 0, 0, 0
		var sizes []int64
		for _, part := range e.GetMessageInfo() {
			mc := part.GetMediaContent()
			if mc == nil {
				continue
			}
			media++
			sizes = append(sizes, mc.GetSize())
			if mc.GetMediaID() != "" {
				withID++
			}
			if mc.GetThumbnailMediaID() != "" {
				withThumb++
			}
		}
		c.log.Debug().Bool("old", e.IsOld).Int("media", media).Int("with_id", withID).Int("with_thumb", withThumb).
			Ints64("sizes", sizes).Int32("status", int32(e.GetMessageStatus().GetStatus())).
			Msg("Message update from the phone")
		if e.GetMessageStatus().GetStatus() == gmproto.MessageStatusType_MESSAGE_DELETED {
			select {
			case c.deleted <- e.GetMessageID():
			default:
				c.log.Warn().Msg("Too many deletion notices waiting; dropped one")
			}
		}
	default:
		c.log.Debug().Type("event", evt).Msg("Ignoring event")
	}
}

// notePace keeps track of how quickly the phone answers and, when it keeps answering slowly,
// suggests keeping it awake.
func (c *Client) notePace(took time.Duration) {
	if took < slowReply {
		c.slowRun.Store(0)
		return
	}
	if c.slowRun.Add(1) != slowRepliesSeen {
		return
	}
	c.log.Info().Dur("took", took).Msg("Phone is answering slowly")
	c.say("slow", fmt.Sprintf("Your phone is taking %ds per request, so this will take a while. Phones answer "+
		"much faster while awake: keep it unlocked with Google Messages open and on the charger.", int(took.Seconds())))
}

// reclaim makes this computer the active Messages for Web session again (at most once a minute).
func (c *Client) reclaim() {
	now := time.Now().Unix()
	if last := c.lastClaim.Load(); now-last < 60 || !c.lastClaim.CompareAndSwap(last, now) {
		return
	}
	time.Sleep(3 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), rpcTimeout)
	defer cancel()
	if err := c.cli.SetActiveSession(ctx); err != nil {
		c.log.Warn().Err(err).Msg("Couldn't take over the active session")
	}
}

func (c *Client) Conversations(ctx context.Context) ([]Conversation, error) {
	seen := map[string]bool{}
	var out []Conversation
	folders := []struct {
		id   gmproto.ListConversationsRequest_Folder
		name string
	}{
		{gmproto.ListConversationsRequest_INBOX, "inbox"},
		{gmproto.ListConversationsRequest_ARCHIVE, "archive"},
		{gmproto.ListConversationsRequest_SPAM_BLOCKED, "spam"},
	}
	for _, folder := range folders {
		var cursor *gmproto.Cursor
		for page := 0; page < 10_000; page++ {
			var resp *gmproto.ListConversationsResponse
			err := c.retry(ctx, "listing conversations", func(ctx context.Context) (err error) {
				resp, err = c.listConversations(ctx, &gmproto.ListConversationsRequest{
					Count: conversationPageSize, Folder: folder.id, Cursor: cursor,
				})
				return err
			})
			if err != nil {
				return nil, err
			}
			added := 0
			for _, conv := range resp.GetConversations() {
				if seen[conv.GetConversationID()] {
					continue
				}
				seen[conv.GetConversationID()] = true
				added++
				out = append(out, convertConversation(conv, folder.name))
			}
			next := resp.GetCursor()
			if added == 0 || next == nil || (next.GetLastItemID() == "" && next.GetLastItemTimestamp() == 0) {
				break
			}
			cursor = next
		}
	}
	return out, nil
}

func (c *Client) Messages(ctx context.Context, conv Conversation, from string, page func([]Message, string) error) error {
	cursor := decodeCursor(from)
	seen := map[string]bool{}
	for {
		var resp *gmproto.ListMessagesResponse
		size := c.PageSize
		if size <= 0 {
			size = messagePageSize
		}
		var took time.Duration
		err := c.retry(ctx, "reading "+conv.Name, func(ctx context.Context) (err error) {
			began := time.Now()
			resp, err = c.cli.FetchMessages(ctx, conv.ID, size, cursor)
			took = time.Since(began)
			return err
		})
		if err != nil {
			return err
		}
		c.log.Debug().Int("got", len(resp.GetMessages())).Int64("asked", size).Int64("total", resp.GetTotalMessages()).
			Dur("took", took).Msg("Read a page of messages")
		batch := make([]Message, 0, len(resp.GetMessages()))
		for _, m := range resp.GetMessages() {
			if seen[m.GetMessageID()] {
				continue
			}
			seen[m.GetMessageID()] = true
			batch = append(batch, convertMessage(m, conv.ID))
		}
		if len(batch) == 0 {
			return nil
		}
		next := resp.GetCursor()
		if next.GetLastItemID() == "" && next.GetLastItemTimestamp() == 0 {
			next = nil
		}
		if err := page(batch, encodeCursor(next)); err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		cursor = next
	}
}

// A resume point is the phone's own paging cursor, written as "timestamp:id".
func encodeCursor(c *gmproto.Cursor) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%d:%s", c.GetLastItemTimestamp(), c.GetLastItemID())
}

func decodeCursor(s string) *gmproto.Cursor {
	ts, id, ok := strings.Cut(s, ":")
	n, err := strconv.ParseInt(ts, 10, 64)
	if !ok || err != nil {
		return nil
	}
	return &gmproto.Cursor{LastItemTimestamp: n, LastItemID: id}
}

func (c *Client) DeleteMessage(ctx context.Context, msg Message) error {
	var resp *gmproto.DeleteMessageResponse
	err := c.retry(ctx, "deleting a message", func(ctx context.Context) (err error) {
		resp, err = c.cli.DeleteMessage(ctx, msg.ID)
		return err
	})
	if err != nil {
		return err
	}
	if !resp.GetSuccess() {
		return ErrDeleteRefused
	}
	return nil
}

// StillThere asks for the messages at and just before msg's timestamp and looks for msg. It asks
// once: a phone that's behind on deletions answers late, and asking again only adds to its queue,
// so the caller decides when to ask again.
func (c *Client) StillThere(ctx context.Context, msg Message) (bool, error) {
	// Per mautrix-gmessages (pkg/connector/backfill.go), Cursor.LastItemTimestamp uses milliseconds
	// even though Message.Timestamp is microseconds; +1ms puts the cursor right after msg.
	cursor := &gmproto.Cursor{LastItemTimestamp: msg.Time.UnixMilli() + 1}
	var resp *gmproto.ListMessagesResponse
	err := c.try(ctx, "checking a message", 1, func(ctx context.Context) (err error) {
		resp, err = c.cli.FetchMessages(ctx, msg.ConversationID, 10, cursor)
		return err
	})
	if err != nil {
		return false, err
	}
	for _, m := range resp.GetMessages() {
		if m.GetMessageID() == msg.ID {
			return !convertMessage(m, msg.ConversationID).System, nil
		}
	}
	return false, nil
}

func (c *Client) DeletedNotices() <-chan string { return c.deleted }

func (c *Client) DownloadMedia(ctx context.Context, m Media) (io.ReadCloser, error) {
	if m.ID == "" || len(m.Key) == 0 {
		return nil, errors.New("no download key for this attachment")
	}
	return c.downloadMediaRaw(ctx, m.ID, m.Key)
}

func (c *Client) fetchMessages(ctx context.Context, convID string, count int64, cursor *gmproto.Cursor) (*gmproto.ListMessagesResponse, error) {
	if c.fetchMessagesFn != nil {
		return c.fetchMessagesFn(ctx, convID, count, cursor)
	}
	return c.cli.FetchMessages(ctx, convID, count, cursor)
}

func (c *Client) getFullSizeImage(ctx context.Context, msgID, partID string) (*gmproto.GetFullSizeImageResponse, error) {
	if c.getFullSizeImageFn != nil {
		return c.getFullSizeImageFn(ctx, msgID, partID)
	}
	return c.cli.GetFullSizeImage(ctx, msgID, partID)
}

func (c *Client) downloadMediaRaw(ctx context.Context, mediaID string, key []byte) (io.ReadCloser, error) {
	if c.downloadMediaFn != nil {
		return c.downloadMediaFn(ctx, mediaID, key)
	}
	return c.cli.DownloadMedia(ctx, mediaID, key)
}

func (c *Client) listConversations(ctx context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
	if c.listConvsFn != nil {
		return c.listConvsFn(ctx, req)
	}
	return c.cli.ListConversations(ctx, req)
}

func (c *Client) registerMediaWaiter(msgID string) (chan *gmproto.Message, func()) {
	ch := make(chan *gmproto.Message, 8)
	c.mediaMu.Lock()
	if c.mediaWaiters == nil {
		c.mediaWaiters = map[string][]chan *gmproto.Message{}
	}
	c.mediaWaiters[msgID] = append(c.mediaWaiters[msgID], ch)
	c.mediaMu.Unlock()
	return ch, func() {
		c.mediaMu.Lock()
		defer c.mediaMu.Unlock()
		list := c.mediaWaiters[msgID]
		for i, w := range list {
			if w == ch {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(c.mediaWaiters, msgID)
		} else {
			c.mediaWaiters[msgID] = list
		}
	}
}

func (c *Client) notifyMediaWaiters(pm *gmproto.Message) {
	if pm == nil {
		return
	}
	id := pm.GetMessageID()
	if id == "" {
		return
	}
	c.mediaMu.Lock()
	waiters := c.mediaWaiters[id]
	for _, ch := range waiters {
		select {
		case ch <- pm:
		default:
		}
	}
	c.mediaMu.Unlock()
}

func findMediaInProto(pm *gmproto.Message, partID string, mediaIndex int) (mediaID string, key []byte, resolvedPartID string) {
	if pm == nil {
		return "", nil, ""
	}
	var byIndex *gmproto.MessageInfo
	slot := 0
	for _, info := range pm.GetMessageInfo() {
		mc, ok := info.GetData().(*gmproto.MessageInfo_MediaContent)
		if !ok || mc.MediaContent == nil {
			continue
		}
		if partID != "" && info.GetActionMessageID() == partID {
			return mc.MediaContent.GetMediaID(), mc.MediaContent.GetDecryptionKey(), info.GetActionMessageID()
		}
		if slot == mediaIndex {
			byIndex = info
		}
		slot++
	}
	if byIndex != nil {
		mc := byIndex.GetMediaContent()
		return mc.GetMediaID(), mc.GetDecryptionKey(), byIndex.GetActionMessageID()
	}
	return "", nil, ""
}

func (c *Client) fetchMessageByID(ctx context.Context, convID, msgID string, msgTime time.Time, attempts int) (*gmproto.Message, error) {
	cursor := &gmproto.Cursor{LastItemTimestamp: msgTime.UnixMilli() + 1}
	var resp *gmproto.ListMessagesResponse
	err := c.try(ctx, "checking attachment", attempts, func(rctx context.Context) (err error) {
		resp, err = c.fetchMessages(rctx, convID, 10, cursor)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, pm := range resp.GetMessages() {
		if pm.GetMessageID() == msgID {
			return pm, nil
		}
	}
	return nil, nil
}

// DownloadMessageMedia downloads an attachment, asking the phone to upload it on demand via
// GetFullSizeImage when the cached inventory does not already have a MediaID and decryption key.
func (c *Client) DownloadMessageMedia(ctx context.Context, msg Message, mediaIndex int, m Media) (io.ReadCloser, error) {
	if m.ID != "" && len(m.Key) > 0 {
		return c.DownloadMedia(ctx, m)
	}
	partID := m.PartID
	if partID == "" {
		pm, err := c.fetchMessageByID(ctx, msg.ConversationID, msg.ID, msg.Time, 3)
		if err != nil {
			return nil, err
		}
		mediaID, key, resolvedPartID := findMediaInProto(pm, "", mediaIndex)
		if mediaID != "" && len(key) > 0 {
			return c.downloadMediaRaw(ctx, mediaID, key)
		}
		partID = resolvedPartID
	}
	if partID == "" {
		return nil, errors.New("no download key for this attachment")
	}

	ch, unregister := c.registerMediaWaiter(msg.ID)
	defer unregister()

	err := c.retry(ctx, "requesting attachment from phone", func(rctx context.Context) error {
		_, err := c.getFullSizeImage(rctx, msg.ID, partID)
		return err
	})
	if err != nil {
		return nil, err
	}

	deadline := time.NewTimer(fullSizeWaitTimeout)
	defer deadline.Stop()
	poll := time.NewTicker(fullSizePollInterval)
	defer poll.Stop()

	for {
		select {
		case pm := <-ch:
			mediaID, key, _ := findMediaInProto(pm, partID, mediaIndex)
			if mediaID != "" && len(key) > 0 {
				return c.downloadMediaRaw(ctx, mediaID, key)
			}
		case <-poll.C:
			pm, err := c.fetchMessageByID(ctx, msg.ConversationID, msg.ID, msg.Time, 1)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, ErrSignInEnded) || errors.Is(err, ErrUnpaired) ||
					errors.Is(err, ErrSwitchedToGoogle) || errors.Is(err, ErrConnectionLost) {
					return nil, err
				}
				c.log.Debug().Err(err).Str("msg", msg.ID).Msg("Fallback attachment poll failed; continuing to wait")
				continue
			}
			mediaID, key, _ := findMediaInProto(pm, partID, mediaIndex)
			if mediaID != "" && len(key) > 0 {
				return c.downloadMediaRaw(ctx, mediaID, key)
			}
		case fatal := <-c.fatal:
			c.fail(fatal)
			return nil, fatal
		case <-deadline.C:
			return nil, fmt.Errorf("timed out waiting for phone to upload attachment: %w", ErrNoResponse)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) Close() error {
	c.cli.Disconnect()
	c.closed.Store(true)
	if c.revoked.Load() {
		retireSession(c.path)
		return nil
	}
	c.save()
	return nil
}

// credentialError: with a Google sign-in, rejected credentials mean the sign-in went stale (the
// pairing itself is fine); with QR pairing they mean the pairing is gone.
func (c *Client) credentialError() error {
	if c.auth.IsGoogleAccount() {
		return ErrSignInEnded
	}
	c.revoked.Store(true)
	return ErrUnpaired
}

// RefreshSignIn gives an existing pairing a fresh copy of the Google sign-in, without pairing
// again. It returns the account's address. It fails if the sign-in is for a different account.
func RefreshSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error) {
	ctx = log.WithContext(ctx)
	path := sessionPath
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		path = sessionPath + ".ended"
	}
	auth, err := loadAuth(path)
	if err != nil {
		return "", err
	}
	if !auth.IsGoogleAccount() {
		return "", errNotGoogleSignIn
	}
	auth.SetCookies(maps.Clone(cookies))
	email, err := signedInAs(ctx, log, auth, auth.Mobile.GetSourceID())
	if err != nil {
		return email, err
	}
	if err := saveAuth(sessionPath, auth); err != nil {
		return "", err
	}
	if path != sessionPath {
		_ = os.Remove(path)
	}
	return email, nil
}

var errNotGoogleSignIn = errors.New("this pairing doesn't use a Google sign-in; pair again with `msgprune pair --force`")

// signedInAs asks Google whose sign-in auth carries. want, if set, is the account it has to be.
func signedInAs(ctx context.Context, log zerolog.Logger, auth *libgm.AuthData, want string) (string, error) {
	cli := libgm.NewClient(auth, nil, log, httpClientSettings)
	cli.SetEventHandler(func(evt any) {})
	if err := cli.FetchConfig(ctx); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", classifyFetchConfigErr(err)
	}
	email := cli.Config.GetDeviceInfo().GetEmail()
	if email == "" {
		return "", ErrSignInNotRecognised
	}
	if want != "" && !strings.EqualFold(want, email) {
		return email, fmt.Errorf("%w: that sign-in is for %s, but msgprune was paired using %s", ErrWrongAccount, email, want)
	}
	return email, nil
}

// CheckSignIn asks Google whether a copy of the sign-in works for the saved pairing, without
// changing anything. It returns the account's address, and fails for another account's sign-in.
func CheckSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error) {
	ctx = log.WithContext(ctx)
	saved, err := loadAuth(sessionPath)
	if errors.Is(err, ErrNotPaired) {
		saved, err = loadAuth(sessionPath + ".ended")
	}
	if err != nil {
		return "", err
	}
	if !saved.IsGoogleAccount() {
		return "", errNotGoogleSignIn
	}
	auth := libgm.NewAuthData()
	auth.SetCookies(maps.Clone(cookies))
	return signedInAs(ctx, log, auth, saved.Mobile.GetSourceID())
}

// StoreSignIn saves a fresher copy of the Google sign-in with the pairing, for the next
// connection. It doesn't ask Google, so it's for a copy that was just checked. It changes the
// sign-in and nothing else: whatever pairing is saved at that moment stays as it is.
func StoreSignIn(sessionPath string, cookies map[string]string) error {
	saveMu.Lock()
	defer saveMu.Unlock()
	auth, err := loadAuth(sessionPath)
	if err != nil {
		return err
	}
	if !auth.IsGoogleAccount() || !mergeCookies(auth, cookies) {
		return nil
	}
	return writeAuth(sessionPath, auth)
}

// UseSignIn gives a connection a fresher copy of the Google sign-in for its next requests, and
// saves it with the pairing. It reports false, and does nothing, once the connection is closed.
func (c *Client) UseSignIn(cookies map[string]string) bool {
	if c.closed.Load() || !c.auth.IsGoogleAccount() {
		return false
	}
	if mergeCookies(c.auth, cookies) {
		c.save()
	}
	return true
}

// mergeCookies puts cookies into auth, keeping the others it has, and reports whether any changed.
func mergeCookies(auth *libgm.AuthData, cookies map[string]string) (changed bool) {
	auth.CookiesLock.Lock()
	defer auth.CookiesLock.Unlock()
	if auth.Cookies == nil {
		auth.Cookies = map[string]string{}
	}
	for name, value := range cookies {
		if auth.Cookies[name] != value {
			auth.Cookies[name] = value
			changed = true
		}
	}
	return changed
}

// HasPairing reports whether there's a saved pairing (even one whose sign-in has ended).
func HasPairing(sessionPath string) bool {
	for _, p := range []string{sessionPath, sessionPath + ".ended"} {
		if _, err := loadAuth(p); err == nil {
			return true
		}
	}
	return false
}

// HasActiveSignIn reports whether there's an active saved session file (not ended).
func HasActiveSignIn(sessionPath string) bool {
	_, err := loadAuth(sessionPath)
	return err == nil
}

// retireSession moves a session Google no longer accepts out of the way, so `msgprune pair`
// starts fresh (the old file is kept next to it for troubleshooting).
func retireSession(path string) {
	_ = os.Rename(path, path+".ended")
}

// retry runs one request with a timeout, retrying twice on errors that aren't about credentials.
func (c *Client) retry(ctx context.Context, what string, fn func(context.Context) error) error {
	return c.try(ctx, what, 3, fn)
}

// try runs a request up to attempts times.
func (c *Client) try(ctx context.Context, what string, attempts int, fn func(context.Context) error) error {
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt*attempt) * 3 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case fatal := <-c.fatal:
			c.fail(fatal) // keep it for the next caller too
			return fatal
		default:
		}
		rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
		began := time.Now()
		err = fn(rctx)
		cancel()
		if err == nil {
			c.notePace(time.Since(began))
		}
		if err == nil || ctx.Err() != nil {
			return err
		}
		if isCredentialError(err) {
			return c.credentialError()
		}
		c.log.Warn().Err(err).Int("attempt", attempt+1).Str("what", what).Msg("Request failed")
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (c *Client) save() {
	c.saveLock.Lock()
	defer c.saveLock.Unlock()
	if err := saveAuth(c.path, c.auth); err != nil {
		c.log.Err(err).Msg("Couldn't save the session")
	}
}

func loadAuth(path string) (*libgm.AuthData, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotPaired
	} else if err != nil {
		return nil, err
	}
	auth := &libgm.AuthData{}
	if err := json.Unmarshal(data, auth); err != nil {
		return nil, fmt.Errorf("the saved session in %s is damaged (%v); run `msgprune pair` again", path, err)
	}
	if auth.Browser == nil || auth.TachyonAuthToken == nil {
		return nil, ErrNotPaired
	}
	return auth, nil
}

// saveMu lets one writer at a time save a session: they all go through the same temporary file.
var saveMu sync.Mutex

func saveAuth(path string, auth *libgm.AuthData) error {
	saveMu.Lock()
	defer saveMu.Unlock()
	return writeAuth(path, auth)
}

// writeAuth writes a session; the caller holds saveMu.
func writeAuth(path string, auth *libgm.AuthData) error {
	data, err := json.Marshal(auth)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// IsTransient reports whether err is trouble that usually passes: the phone not answering for a
// while, or a dropped connection. Reconnecting and trying again later usually works.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, ErrSignInEnded) || errors.Is(err, ErrUnpaired) || errors.Is(err, ErrNotPaired) ||
		errors.Is(err, ErrSignInRejected) || errors.Is(err, ErrWrongAccount) || errors.Is(err, ErrPairingReplaced) ||
		errors.Is(err, ErrSwitchedToGoogle) || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, libgm.ErrPhoneNotResponding) || errors.Is(err, ErrNoResponse) || errors.Is(err, ErrConnectionLost) ||
		errors.Is(err, ErrNetwork) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func isCredentialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, events.ErrInvalidCredentials) || errors.Is(err, events.ErrRequestedEntityNotFound) {
		return true
	}
	var httpErr events.HTTPError
	if errors.As(err, &httpErr) && httpErr.Resp != nil {
		switch httpErr.Resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return true
		}
	}
	return false
}

func convertConversation(conv *gmproto.Conversation, folder string) Conversation {
	var visible, hidden []string
	for _, p := range conv.GetParticipants() {
		if p.GetIsMe() {
			continue
		}
		name := firstNonEmpty(p.GetFullName(), p.GetFormattedNumber(), p.GetID().GetNumber())
		if name == "" {
			continue
		}
		if p.GetIsVisible() {
			visible = append(visible, name)
		} else {
			hidden = append(hidden, name)
		}
	}
	members := visible
	if len(members) == 0 {
		members = hidden
	}
	name := strings.TrimSpace(conv.GetName())
	if name == "" {
		name = strings.Join(members, ", ")
	}
	if name == "" {
		name = "Conversation " + conv.GetConversationID()
	}
	return Conversation{
		ID:       conv.GetConversationID(),
		Name:     name,
		IsGroup:  conv.GetIsGroupChat() || len(members) > 1,
		Members:  members,
		Folder:   folder,
		LastTime: time.UnixMicro(conv.GetLastMessageTimestamp()),
		Pinned:   conv.GetPinned(),
		Unread:   conv.GetUnread(),
	}
}

func isOnPhoneStatus(s gmproto.MessageStatusType) bool {
	switch s {
	case gmproto.MessageStatusType_OUTGOING_COMPLETE,
		gmproto.MessageStatusType_OUTGOING_DELIVERED,
		gmproto.MessageStatusType_OUTGOING_DISPLAYED,
		gmproto.MessageStatusType_INCOMING_COMPLETE,
		gmproto.MessageStatusType_INCOMING_DELIVERED,
		gmproto.MessageStatusType_INCOMING_DISPLAYED:
		return true
	}
	return false
}

func convertMessage(m *gmproto.Message, convID string) Message {
	rawStatus := m.GetMessageStatus().GetStatus()
	status := int32(rawStatus)
	msg := Message{
		ID:             m.GetMessageID(),
		ConversationID: firstNonEmpty(m.GetConversationID(), convID),
		Time:           time.UnixMicro(m.GetTimestamp()),
		Outgoing:       status >= 1 && status < 100,
		// Statuses 200+ are tombstones ("X joined", "message deleted", ...), and 23/117 are deleted placeholders.
		System: status >= 200 ||
			rawStatus == gmproto.MessageStatusType_OUTGOING_DELETED ||
			rawStatus == gmproto.MessageStatusType_INCOMING_DELETED,
		// Only completed outgoing/incoming statuses (1, 2, 11, 100, 108, 109) with downloaded media (Type != 3) live on the phone.
		OnPhone: isOnPhoneStatus(rawStatus) && m.GetType() != 3,
	}
	switch m.GetType() {
	case 1:
		msg.Kind = "sms"
	case 2, 3:
		msg.Kind = "mms"
	case 4:
		msg.Kind = "rcs"
	}
	if strings.TrimSpace(m.GetSubject()) != "" {
		msg.HasText = true
	}
	for _, info := range m.GetMessageInfo() {
		switch d := info.GetData().(type) {
		case *gmproto.MessageInfo_MessageContent:
			if strings.TrimSpace(d.MessageContent.GetContent()) != "" {
				msg.HasText = true
			}
		case *gmproto.MessageInfo_LocationContent:
			msg.HasText = true
		case *gmproto.MessageInfo_MediaContent:
			mc := d.MediaContent
			msg.Media = append(msg.Media, Media{
				ID:       mc.GetMediaID(),
				PartID:   info.GetActionMessageID(),
				Key:      mc.GetDecryptionKey(),
				Name:     mc.GetMediaName(),
				MimeType: mimeOf(mc),
				Size:     mc.GetSize(),
				Width:    mc.GetDimensions().GetWidth(),
				Height:   mc.GetDimensions().GetHeight(),
			})
		}
	}
	return msg
}

func mimeOf(mc *gmproto.MediaContent) string {
	if mt := strings.TrimSpace(mc.GetMimeType()); mt != "" {
		return strings.ToLower(mt)
	}
	format := mc.GetFormat().String() // e.g. IMAGE_JPEG, VIDEO_MP4, AUDIO_AMR
	kind, sub, _ := strings.Cut(strings.ToLower(format), "_")
	switch kind {
	case "image", "video", "audio":
		return kind + "/" + strings.ReplaceAll(sub, "_", "-")
	}
	return "application/octet-stream"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// MediaDebug is an anonymized description of one attachment, for `msgprune inspect`.
type MediaDebug struct {
	Kind     string // sms, mms, rcs
	Status   int32
	Mime     string
	Format   string
	Size     int64
	HasID    bool
	HasKey   bool
	Width    int64
	Height   int64
	Inline   int  // bytes of thumbnail/data sent inline
	HasThumb bool // a separate thumbnail id
	HasText  bool // the same message also has text
	Age      time.Duration
	NameExt  string
}

// InspectMedia reads up to pages pages of a conversation and describes its attachments.
func (c *Client) InspectMedia(ctx context.Context, conv Conversation, pages int) ([]MediaDebug, int, error) {
	var out []MediaDebug
	var cursor *gmproto.Cursor
	total := 0
	for p := 0; p < pages; p++ {
		var resp *gmproto.ListMessagesResponse
		err := c.retry(ctx, "inspecting", func(ctx context.Context) (err error) {
			resp, err = c.cli.FetchMessages(ctx, conv.ID, messagePageSize, cursor)
			return err
		})
		if err != nil {
			return out, total, err
		}
		for _, m := range resp.GetMessages() {
			total++
			conv := convertMessage(m, conv.ID)
			for _, info := range m.GetMessageInfo() {
				mc, ok := info.GetData().(*gmproto.MessageInfo_MediaContent)
				if !ok {
					continue
				}
				x := mc.MediaContent
				out = append(out, MediaDebug{
					Kind: conv.Kind, Status: int32(m.GetMessageStatus().GetStatus()), Mime: x.GetMimeType(),
					Format: x.GetFormat().String(), Size: x.GetSize(), HasID: x.GetMediaID() != "",
					HasKey: len(x.GetDecryptionKey()) > 0, Width: x.GetDimensions().GetWidth(),
					Height: x.GetDimensions().GetHeight(), Inline: len(x.GetMediaData()),
					HasThumb: x.GetThumbnailMediaID() != "", HasText: conv.HasText, Age: time.Since(conv.Time),
					NameExt: strings.ToLower(filepath.Ext(x.GetMediaName())),
				})
			}
		}
		if resp.GetCursor() == nil || len(resp.GetMessages()) == 0 {
			break
		}
		cursor = resp.GetCursor()
	}
	return out, total, nil
}

// RecentConversations lists the n most recently active inbox conversations (one request).
func (c *Client) RecentConversations(ctx context.Context, n int) ([]Conversation, error) {
	var resp *gmproto.ListConversationsResponse
	err := c.retry(ctx, "listing conversations", func(ctx context.Context) (err error) {
		resp, err = c.cli.ListConversations(ctx, &gmproto.ListConversationsRequest{
			Count: int64(n), Folder: gmproto.ListConversationsRequest_INBOX,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []Conversation
	for _, conv := range resp.GetConversations() {
		out = append(out, convertConversation(conv, "inbox"))
	}
	return out, nil
}
