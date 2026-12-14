package gm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var _ MessageMediaDownloader = (*Fake)(nil)

const fakeStateFlushInterval = 500 * time.Millisecond

// Fake is an in-memory phone used by the tests and by `msgprune --demo`. Deletions can be
// persisted to a small state file so a demo behaves consistently across commands.
type Fake struct {
	mu          sync.Mutex
	convs       []Conversation
	msgs        map[string][]Message      // per conversation, newest first
	index       map[string]map[string]int // convID -> msgID -> index in msgs[convID]
	deleted     map[string]bool
	alreadyGone map[string]bool
	statePath   string
	dirty       bool
	lastSave    time.Time
	closed      atomic.Bool
	backend     *FakeBackend
	restoring   bool

	PageSize int
	// Test knobs.
	RefuseDeletes bool // DeleteMessage fails with ErrDeleteRefused
	IgnoreDeletes bool // DeleteMessage says yes but the message stays (StillThere keeps finding it)
	FailAfter     int  // if > 0, every delete after this many fails
	Deletes       int  // successful DeleteMessage calls
	Pages         int  // pages of messages served
	StopAfter     int  // if > 0, asking for more pages than this fails with ErrNoResponse
	// MessagesErr / FailMessagesAfter allow injecting errors (such as ErrSignInEnded) during scan.
	MessagesErr       error
	FailMessagesAfter int
	// FileSizes gives the real size of attachments whose size the phone doesn't report, by media
	// ID: what DownloadMedia returns for them. MediaData overrides with exact bytes.
	FileSizes       map[string]int64
	MediaData       map[string][]byte
	DownloadErr     error
	DownloadErrIDs  map[string]error
	onDemandOrigID  map[string]string
	OnDemandFetches int
	// A busy phone: StillThere fails with ErrNoResponse for the next SilentReads calls, and for
	// every call once SilentAfter (if > 0) deletions were made. The next SlowReads calls take
	// ReadDelay to answer.
	SilentReads int
	SilentAfter int
	SlowReads   int
	ReadDelay   time.Duration
	// Deletion notices: none with NoNotices. With NoticeEvery, the phone sends at most one per
	// NoticeEvery and the rest queue up, like a phone that's being throttled.
	NoNotices    bool
	NoticeEvery  time.Duration
	DropNotices  map[string]bool // message IDs whose notice never comes
	NoticesUntil int             // if > 0, only the first this many deletions get a notice
	DeleteErr    error           // if set, DeleteMessage fails with it
	notices      chan string
	nextNotice   time.Time
}

func (f *Fake) reindexConvLocked(convID string) {
	if f.index == nil {
		f.index = map[string]map[string]int{}
	}
	list := f.msgs[convID]
	idx := make(map[string]int, len(list))
	for i, m := range list {
		idx[m.ID] = i
	}
	f.index[convID] = idx
}

// Add puts new messages on the phone, as if they had just been sent or received.
func (f *Fake) Add(msgs ...Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	touched := map[string]bool{}
	for _, m := range msgs {
		f.msgs[m.ConversationID] = append(f.msgs[m.ConversationID], m)
		touched[m.ConversationID] = true
	}
	for convID := range touched {
		list := f.msgs[convID]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
		f.msgs[convID] = list
		f.reindexConvLocked(convID)
	}
}

// NewFake builds a phone from explicit data (messages in any order).
func NewFake(convs []Conversation, msgs []Message) *Fake {
	f := &Fake{
		convs:       convs,
		msgs:        map[string][]Message{},
		index:       map[string]map[string]int{},
		deleted:     map[string]bool{},
		alreadyGone: map[string]bool{},
		PageSize:    50,
		notices:     make(chan string, 1<<16),
	}
	for _, m := range msgs {
		f.msgs[m.ConversationID] = append(f.msgs[m.ConversationID], m)
	}
	for id := range f.msgs {
		list := f.msgs[id]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
		f.reindexConvLocked(id)
	}
	return f
}

func (f *Fake) Conversations(ctx context.Context) ([]Conversation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Conversation, 0, len(f.convs))
	for _, c := range f.convs {
		c.LastTime = time.Time{}
		for _, m := range f.msgs[c.ID] {
			if !f.deleted[m.ID] {
				c.LastTime = m.Time
				break
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *Fake) Messages(ctx context.Context, conv Conversation, from string, page func([]Message, string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	if f.MessagesErr != nil && f.FailMessagesAfter == 0 {
		err := f.MessagesErr
		f.mu.Unlock()
		return err
	}
	var live []Message
	for _, m := range f.msgs[conv.ID] {
		if !f.deleted[m.ID] {
			live = append(live, m)
		}
	}
	size := f.PageSize
	f.mu.Unlock()
	if size <= 0 {
		size = 50
	}
	for start := resumeAt(live, from); start < len(live); start += size {
		if err := ctx.Err(); err != nil {
			return err
		}
		f.mu.Lock()
		if f.FailMessagesAfter > 0 && f.Pages >= f.FailMessagesAfter {
			err := f.MessagesErr
			if err == nil {
				err = ErrSignInEnded
			}
			f.mu.Unlock()
			return err
		}
		if f.StopAfter > 0 && f.Pages >= f.StopAfter {
			f.mu.Unlock()
			return ErrNoResponse
		}
		f.Pages++
		f.mu.Unlock()
		end := min(start+size, len(live))
		next := ""
		if end < len(live) {
			next = fmt.Sprintf("%d:%s", live[end-1].Time.UnixNano(), live[end-1].ID)
		}
		if err := page(live[start:end], next); err != nil {
			return err
		}
	}
	return nil
}

// resumeAt finds where a resume point ("unixnano:id" of the last message read) leaves off.
func resumeAt(live []Message, from string) int {
	if from == "" {
		return 0
	}
	ts, id, _ := strings.Cut(from, ":")
	for i, m := range live {
		if m.ID == id {
			return i + 1
		}
	}
	n, _ := strconv.ParseInt(ts, 10, 64) // that message is gone: carry on with older ones
	for i, m := range live {
		if m.Time.UnixNano() < n {
			return i
		}
	}
	return len(live)
}

func (f *Fake) DeleteMessage(ctx context.Context, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteErr != nil {
		return f.DeleteErr
	}
	if f.RefuseDeletes || (f.FailAfter > 0 && f.Deletes >= f.FailAfter) {
		return ErrDeleteRefused
	}
	if f.alreadyGone[msg.ID] {
		delete(f.alreadyGone, msg.ID)
		f.deleted[msg.ID] = true
		f.dirty = true
		if f.statePath != "" && (f.lastSave.IsZero() || time.Since(f.lastSave) >= fakeStateFlushInterval) {
			_ = f.flushStateLocked()
		}
		return ErrDeleteRefused
	}
	if _, ok := f.index[msg.ConversationID][msg.ID]; !ok || f.deleted[msg.ID] {
		return ErrDeleteRefused
	}
	f.Deletes++
	if f.IgnoreDeletes {
		return nil
	}
	f.deleted[msg.ID] = true
	f.dirty = true
	if !f.NoNotices && !f.DropNotices[msg.ID] && (f.NoticesUntil == 0 || f.Deletes <= f.NoticesUntil) {
		now := time.Now()
		at := now
		if f.NoticeEvery > 0 {
			if f.nextNotice.After(at) {
				at = f.nextNotice
			}
			f.nextNotice = at.Add(f.NoticeEvery)
		}
		id := msg.ID
		if wait := at.Sub(now); wait > 0 {
			time.AfterFunc(wait, func() { f.notices <- id })
		} else {
			f.notices <- id
		}
	}
	if f.statePath != "" && (f.lastSave.IsZero() || time.Since(f.lastSave) >= fakeStateFlushInterval) {
		return f.flushStateLocked()
	}
	return nil
}

func (f *Fake) StillThere(ctx context.Context, msg Message) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	if f.SilentReads > 0 {
		f.SilentReads--
		f.mu.Unlock()
		return false, ErrNoResponse
	}
	if f.SilentAfter > 0 && f.Deletes >= f.SilentAfter {
		f.mu.Unlock()
		return false, ErrNoResponse
	}
	var delay time.Duration
	if f.SlowReads > 0 {
		f.SlowReads--
		delay = f.ReadDelay
	}
	f.mu.Unlock()

	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return false, ctx.Err()
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.index[msg.ConversationID][msg.ID]; ok {
		return !f.deleted[msg.ID], nil
	}
	return false, nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func (f *Fake) DeletedNotices() <-chan string { return f.notices }

func (f *Fake) DownloadMedia(ctx context.Context, m Media) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(m.Key) == 0 {
		return nil, errors.New("no download key for this attachment")
	}
	f.mu.Lock()
	dlErr := f.DownloadErr
	if e, ok := f.DownloadErrIDs[m.ID]; ok {
		dlErr = e
	}
	data, hasData := f.MediaData[m.ID]
	realSize, hasSize := f.FileSizes[m.ID]
	f.mu.Unlock()
	if dlErr != nil {
		return nil, dlErr
	}
	if hasData {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	n := m.Size
	if hasSize {
		n = realSize
	}
	return io.NopCloser(io.LimitReader(zeros{}, n)), nil
}

// DownloadMessageMedia downloads an attachment directly when a key is present, or simulates
// on-demand retrieval from the phone when m.PartID is set.
func (f *Fake) DownloadMessageMedia(ctx context.Context, _ Message, _ int, m Media) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.ID != "" && len(m.Key) > 0 {
		return f.DownloadMedia(ctx, m)
	}
	if m.PartID == "" {
		return nil, errors.New("no download key for this attachment")
	}
	f.mu.Lock()
	f.OnDemandFetches++
	lookupID := m.ID
	if lookupID == "" && f.onDemandOrigID != nil {
		lookupID = f.onDemandOrigID[m.PartID]
	}
	dlErr := f.DownloadErr
	if lookupID != "" {
		if e, ok := f.DownloadErrIDs[lookupID]; ok {
			dlErr = e
		}
	}
	var (
		data     []byte
		hasData  bool
		realSize int64
		hasSize  bool
	)
	if lookupID != "" {
		data, hasData = f.MediaData[lookupID]
		realSize, hasSize = f.FileSizes[lookupID]
	}
	f.mu.Unlock()
	if dlErr != nil {
		return nil, dlErr
	}
	if hasData {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	n := m.Size
	if hasSize {
		n = realSize
	}
	return io.NopCloser(io.LimitReader(zeros{}, n)), nil
}

func (f *Fake) UseSignIn(cookies map[string]string) bool {
	if f.closed.Load() {
		return false
	}
	f.mu.Lock()
	b := f.backend
	f.mu.Unlock()
	if b != nil {
		b.mergeCookies(cookies)
	}
	return true
}

func (f *Fake) Restoring() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restoring
}

func (f *Fake) SetPageSize(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.PageSize = int(n)
}

// SetMessagesFault configures or clears a simulated error after a number of message pages.
func (f *Fake) SetMessagesFault(after int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FailMessagesAfter = after
	f.MessagesErr = err
}

// Flush writes any pending deleted-ID state atomically to disk.
func (f *Fake) Flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirty && f.statePath != "" {
		return f.flushStateLocked()
	}
	return nil
}

func (f *Fake) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed.Store(true)
	if f.dirty && f.statePath != "" {
		return f.flushStateLocked()
	}
	return nil
}

func (f *Fake) flushStateLocked() error {
	if f.statePath == "" {
		return nil
	}
	ids := make([]string, 0, len(f.deleted))
	for id := range f.deleted {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.statePath), 0o700); err != nil {
		return err
	}
	tmp := f.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, f.statePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	f.lastSave = time.Now()
	f.dirty = false
	return nil
}

// ----- FakeBackend --------------------------------------------------------------------------------

// FakeBackend implements Backend in memory (or persisted under StateDir) for deterministic offline testing.
type FakeBackend struct {
	mu         sync.Mutex
	StateDir   string
	Phone      *Fake
	NewPhone   func() *Fake
	buildPhone func() (*Fake, error)

	Paired          bool
	ActiveSignIn    bool
	Account         string
	Cookies         map[string]string
	PairingGone     bool
	PairingReplaced bool
	SignInEnded     bool
	QRMode          bool

	Emoji            string
	QRCode           string
	ConfirmCh        <-chan struct{}
	ConfirmDelay     time.Duration
	PairErr          error
	WrongEmoji       bool
	PairingCancelled bool
	PairingTimeout   bool
	NoDevicesFound   bool
	NetworkErr       error
	RejectSignIn     bool
	RejectedCookies  map[string]bool
	AccountByCookie  map[string]string
	OpenErr          error
	UnpairErr        error
	RestoringFlag    bool
	WindowCookies    map[string]string
}

type persistedFakeBackend struct {
	Paired          bool              `json:"paired"`
	ActiveSignIn    bool              `json:"active_sign_in"`
	Account         string            `json:"account,omitempty"`
	Cookies         map[string]string `json:"cookies,omitempty"`
	PairingGone     bool              `json:"pairing_gone,omitempty"`
	PairingReplaced bool              `json:"pairing_replaced,omitempty"`
	SignInEnded     bool              `json:"sign_in_ended,omitempty"`
	QRMode          bool              `json:"qr_mode,omitempty"`
}

func (b *FakeBackend) backendStatePath() string {
	if b.StateDir == "" {
		return ""
	}
	return filepath.Join(b.StateDir, "fake-backend.json")
}

func (b *FakeBackend) loadBackendLocked() error {
	path := b.backendStatePath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st persistedFakeBackend
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("fake backend state %s is damaged: %w", path, err)
	}
	b.Paired = st.Paired
	b.ActiveSignIn = st.ActiveSignIn
	b.Account = st.Account
	b.Cookies = maps.Clone(st.Cookies)
	b.PairingGone = st.PairingGone
	b.PairingReplaced = st.PairingReplaced
	b.SignInEnded = st.SignInEnded
	b.QRMode = st.QRMode
	return nil
}

func (b *FakeBackend) saveBackendLocked() error {
	path := b.backendStatePath()
	if path == "" {
		return nil
	}
	if !b.Paired {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	st := persistedFakeBackend{
		Paired:          b.Paired,
		ActiveSignIn:    b.ActiveSignIn,
		Account:         b.Account,
		Cookies:         b.Cookies,
		PairingGone:     b.PairingGone,
		PairingReplaced: b.PairingReplaced,
		SignInEnded:     b.SignInEnded,
		QRMode:          b.QRMode,
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// FakeConfig configures a deterministic FakeBackend + Fake phone from JSON (--fake-config / MSGPRUNE_FAKE_CONFIG).
type FakeConfig struct {
	Emoji             string            `json:"emoji"`
	Account           string            `json:"account"`
	AccountByCookie   map[string]string `json:"accountByCookie"`
	RejectedCookies   map[string]bool   `json:"rejectedCookies"`
	RejectSignIn      bool              `json:"rejectSignIn"`
	PairingReplaced   bool              `json:"pairingReplaced"`
	PairingGone       bool              `json:"pairingGone"`
	SignInEnded       bool              `json:"signInEnded"`
	FailMessagesAfter int               `json:"failMessagesAfter"`
	MessagesErr       string            `json:"messagesErr"`
	RefuseDeletes     bool              `json:"refuseDeletes"`
	IgnoreDeletes     bool              `json:"ignoreDeletes"`
	FailAfter         int               `json:"failAfter"`
	AlreadyGoneMsgIDs []string          `json:"alreadyGoneMsgIds"`
	FastTimers        bool              `json:"fastTimers"`
	MissingKeyMsgIDs  []string          `json:"missingKeyMsgIds"`
	OnDemandMsgIDs    []string          `json:"onDemandMsgIds,omitempty"`
	ZeroByteMsgIDs    []string          `json:"zeroByteMsgIds"`
	DownloadErr       string            `json:"downloadErr"`
	PinnedConvIDs     []string          `json:"pinnedConvIds"`
	WindowCookies     map[string]string `json:"windowCookies,omitempty"`

	ConfirmDelayMs   int            `json:"confirmDelayMs"`
	Restoring        bool           `json:"restoring"`
	SilentReads      int            `json:"silentReads"`
	SilentAfter      int            `json:"silentAfter"`
	SlowReads        int            `json:"slowReads"`
	ReadDelayMs      int            `json:"readDelayMs"`
	NoNotices        bool           `json:"noNotices"`
	StopAfter        int            `json:"stopAfter"`
	WrongEmoji       bool           `json:"wrongEmoji"`
	PairingCancelled bool           `json:"pairingCancelled"`
	PairingTimeout   bool           `json:"pairingTimeout"`
	NoDevicesFound   bool           `json:"noDevicesFound"`
	NetworkErr       string         `json:"networkErr"`
	Convs            []Conversation `json:"convs"`
	Msgs             []Message      `json:"msgs"`
}

// LoadFakeConfig parses inline JSON or reads a JSON config file.
func LoadFakeConfig(spec string) (FakeConfig, error) {
	var cfg FakeConfig
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return cfg, nil
	}
	var data []byte
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		var err error
		data, err = os.ReadFile(trimmed)
		if err != nil {
			return cfg, fmt.Errorf("reading fake config %s: %w", spec, err)
		}
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing fake config: %w", err)
	}
	return cfg, nil
}

func parseFakeError(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return nil
	case "sign_in_ended":
		return ErrSignInEnded
	case "no_response":
		return ErrNoResponse
	case "unpaired":
		return ErrUnpaired
	case "pairing_replaced":
		return ErrPairingReplaced
	case "network":
		return ErrNetwork
	default:
		return errors.New(s)
	}
}

func loadDeletedState(f *Fake, statePath string) error {
	f.statePath = statePath
	if statePath == "" {
		return nil
	}
	data, err := os.ReadFile(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return fmt.Errorf("fake state %s is damaged: %w", statePath, err)
	}
	for _, id := range ids {
		f.deleted[id] = true
	}
	return nil
}

// BuildFakePhone constructs a Fake phone configured with cfg and persisted at statePath.
func BuildFakePhone(statePath string, cfg FakeConfig) (*Fake, error) {
	var f *Fake
	var err error
	if len(cfg.Convs) > 0 || len(cfg.Msgs) > 0 {
		f = NewFake(cfg.Convs, cfg.Msgs)
		if err := loadDeletedState(f, statePath); err != nil {
			return nil, err
		}
	} else {
		f, err = DemoPhone(statePath)
		if err != nil {
			return nil, err
		}
		if cfg.PinnedConvIDs == nil {
			for i := range f.convs {
				if f.convs[i].ID == "c6" {
					f.convs[i].Pinned = true
				}
			}
		}
	}

	if cfg.PinnedConvIDs != nil {
		pinned := make(map[string]bool, len(cfg.PinnedConvIDs))
		for _, id := range cfg.PinnedConvIDs {
			pinned[id] = true
		}
		for i := range f.convs {
			f.convs[i].Pinned = pinned[f.convs[i].ID]
		}
	}

	missingKey := make(map[string]bool, len(cfg.MissingKeyMsgIDs))
	for _, id := range cfg.MissingKeyMsgIDs {
		missingKey[id] = true
	}
	onDemand := make(map[string]bool, len(cfg.OnDemandMsgIDs))
	for _, id := range cfg.OnDemandMsgIDs {
		onDemand[id] = true
	}
	zeroByte := make(map[string]bool, len(cfg.ZeroByteMsgIDs))
	for _, id := range cfg.ZeroByteMsgIDs {
		zeroByte[id] = true
	}
	for convID, list := range f.msgs {
		for i := range list {
			if len(list[i].Media) == 0 {
				continue
			}
			id := list[i].ID
			mediaCopy := append([]Media(nil), list[i].Media...)
			for j := range mediaCopy {
				med := &mediaCopy[j]
				if zeroByte[id] {
					if f.FileSizes == nil {
						f.FileSizes = map[string]int64{}
					}
					med.Size = 0
					f.FileSizes[med.ID] = 0
					delete(f.MediaData, med.ID)
				}
				switch {
				case missingKey[id]:
					med.Key = nil
					med.PartID = ""
				case onDemand[id]:
					if med.PartID == "" {
						med.PartID = fmt.Sprintf("part-%s-%d", id, j)
					}
					if med.ID != "" {
						if f.onDemandOrigID == nil {
							f.onDemandOrigID = map[string]string{}
						}
						f.onDemandOrigID[med.PartID] = med.ID
					}
					med.Key = nil
					med.ID = ""
				default:
					if med.PartID == "" && len(med.Key) > 0 {
						med.PartID = fmt.Sprintf("part-%s-%d", id, j)
					}
				}
			}
			list[i].Media = mediaCopy
		}
		f.msgs[convID] = list
	}

	for _, id := range cfg.AlreadyGoneMsgIDs {
		if id != "" {
			f.alreadyGone[id] = true
		}
	}

	f.FailMessagesAfter = cfg.FailMessagesAfter
	f.MessagesErr = parseFakeError(cfg.MessagesErr)
	if cfg.DownloadErr != "" {
		f.DownloadErr = parseFakeError(cfg.DownloadErr)
	}
	f.RefuseDeletes = cfg.RefuseDeletes
	f.IgnoreDeletes = cfg.IgnoreDeletes
	f.FailAfter = cfg.FailAfter
	f.SilentReads = cfg.SilentReads
	f.SilentAfter = cfg.SilentAfter
	f.SlowReads = cfg.SlowReads
	if cfg.ReadDelayMs > 0 {
		f.ReadDelay = time.Duration(cfg.ReadDelayMs) * time.Millisecond
	}
	f.NoNotices = cfg.NoNotices
	f.StopAfter = cfg.StopAfter
	f.restoring = cfg.Restoring
	return f, nil
}

// NewFakeBackend builds a disk-backed FakeBackend (persisting fake-backend.json and fake-state.json
// under stateDir when stateDir != "") configured from cfg.
func NewFakeBackend(stateDir string, cfg FakeConfig) (*FakeBackend, error) {
	b := &FakeBackend{StateDir: stateDir}
	if err := b.loadBackendLocked(); err != nil {
		return nil, err
	}
	if cfg.Emoji != "" {
		b.Emoji = cfg.Emoji
	}
	if cfg.Account != "" {
		b.Account = cfg.Account
	}
	if cfg.AccountByCookie != nil {
		b.AccountByCookie = maps.Clone(cfg.AccountByCookie)
	} else {
		b.AccountByCookie = map[string]string{"other-account-sid": "other@example.com"}
	}
	if cfg.RejectedCookies != nil {
		b.RejectedCookies = maps.Clone(cfg.RejectedCookies)
	} else {
		b.RejectedCookies = map[string]bool{"bad": true, "bad-mismatch": true}
	}
	if cfg.RejectSignIn {
		b.RejectSignIn = true
	}
	if cfg.PairingReplaced {
		b.PairingReplaced = true
	}
	if cfg.PairingGone {
		b.PairingGone = true
	}
	if cfg.SignInEnded {
		b.SignInEnded = true
	}
	if cfg.ConfirmDelayMs > 0 {
		b.ConfirmDelay = time.Duration(cfg.ConfirmDelayMs) * time.Millisecond
	}
	if cfg.Restoring {
		b.RestoringFlag = true
	}
	if cfg.WrongEmoji {
		b.WrongEmoji = true
	}
	if cfg.PairingCancelled {
		b.PairingCancelled = true
	}
	if cfg.PairingTimeout {
		b.PairingTimeout = true
	}
	if cfg.NoDevicesFound {
		b.NoDevicesFound = true
	}
	if cfg.NetworkErr != "" {
		b.NetworkErr = errors.New(cfg.NetworkErr)
	}
	if cfg.WindowCookies != nil {
		b.WindowCookies = maps.Clone(cfg.WindowCookies)
	}
	statePath := ""
	if stateDir != "" {
		statePath = filepath.Join(stateDir, "fake-state.json")
	}
	b.buildPhone = func() (*Fake, error) {
		return BuildFakePhone(statePath, cfg)
	}
	return b, nil
}

func (b *FakeBackend) resolveEmailLocked(cookies map[string]string) (string, error) {
	if b.NetworkErr != nil {
		return "", fmt.Errorf("%w: %w", ErrNetwork, b.NetworkErr)
	}
	if len(cookies) == 0 || b.RejectSignIn || b.RejectedCookies[cookies["SID"]] {
		return "", ErrSignInRejected
	}
	if e, ok := b.AccountByCookie[cookies["SID"]]; ok && e != "" {
		return e, nil
	}
	if b.Account != "" {
		return b.Account, nil
	}
	return "fake@example.com", nil
}

func (b *FakeBackend) mergeCookies(cookies map[string]string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Cookies == nil {
		b.Cookies = map[string]string{}
	}
	for k, v := range cookies {
		b.Cookies[k] = v
	}
	_ = b.saveBackendLocked()
}

// WindowSignInCookies returns the cookies simulated for a 1-click Google Sign-In browser window
// in offline tests. When WindowCookies is unset, standard valid fake cookies are returned.
func (b *FakeBackend) WindowSignInCookies() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.WindowCookies) > 0 {
		return maps.Clone(b.WindowCookies)
	}
	return map[string]string{
		"SID":              "fake-window-sid",
		"HSID":             "fake-window-hsid",
		"SSID":             "fake-window-ssid",
		"APISID":           "fake-window-apisid",
		"SAPISID":          "fake-window-sapisid",
		"OSID":             "fake-window-osid",
		"__Secure-1PSIDTS": "fake-window-1psidts",
	}
}

func (b *FakeBackend) HasPairing(_ string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Paired
}

func (b *FakeBackend) HasActiveSignIn(_ string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Paired && b.ActiveSignIn && !b.SignInEnded && !b.PairingGone
}

func (b *FakeBackend) Open(ctx context.Context, _ string, _ zerolog.Logger, _ Notice) (Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.NetworkErr != nil {
		err := fmt.Errorf("%w: %w", ErrNetwork, b.NetworkErr)
		b.mu.Unlock()
		return nil, err
	}
	if !b.Paired {
		b.mu.Unlock()
		return nil, ErrNotPaired
	}
	if b.PairingGone {
		b.mu.Unlock()
		return nil, ErrUnpaired
	}
	if b.PairingReplaced {
		b.mu.Unlock()
		return nil, ErrPairingReplaced
	}
	if b.SignInEnded || !b.ActiveSignIn {
		b.mu.Unlock()
		return nil, ErrSignInEnded
	}
	if b.OpenErr != nil {
		err := b.OpenErr
		b.mu.Unlock()
		return nil, err
	}
	if b.Phone == nil {
		switch {
		case b.buildPhone != nil:
			phone, err := b.buildPhone()
			if err != nil {
				b.mu.Unlock()
				return nil, err
			}
			b.Phone = phone
		case b.NewPhone != nil:
			b.Phone = b.NewPhone()
		default:
			b.Phone = NewFake(nil, nil)
		}
	}
	phone := b.Phone
	restoring := b.RestoringFlag
	b.mu.Unlock()

	phone.closed.Store(false)
	phone.mu.Lock()
	phone.backend = b
	phone.restoring = restoring
	phone.mu.Unlock()
	return phone, nil
}

func (b *FakeBackend) PairWithGoogle(ctx context.Context, _ string, _ zerolog.Logger, cookies map[string]string, cb PairCallbacks) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	email, err := b.resolveEmailLocked(cookies)
	if err != nil {
		b.mu.Unlock()
		return err
	}
	noDevices := b.NoDevicesFound
	emoji := b.Emoji
	if emoji == "" {
		emoji = "🥳"
	}
	confirmCh := b.ConfirmCh
	confirmDelay := b.ConfirmDelay
	wrongEmoji := b.WrongEmoji
	cancelled := b.PairingCancelled
	timeout := b.PairingTimeout
	pairErr := b.PairErr
	b.mu.Unlock()

	if cb.OnAccount != nil {
		cb.OnAccount(email)
	}
	if noDevices {
		return fmt.Errorf("no phone is linked to %s in Google Messages", email)
	}
	if cb.OnEmoji != nil {
		cb.OnEmoji(emoji)
	}
	if confirmCh != nil {
		select {
		case <-confirmCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	} else if confirmDelay > 0 {
		t := time.NewTimer(confirmDelay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
	switch {
	case pairErr != nil:
		return pairErr
	case wrongEmoji:
		return errors.New("a different emoji was tapped on the phone; run `msgprune pair` to try again")
	case cancelled:
		return errors.New("pairing was cancelled on the phone")
	case timeout:
		return errors.New("the phone wasn't confirmed in time; run `msgprune pair` to try again")
	}
	if cb.OnConfirmed != nil {
		cb.OnConfirmed()
	}

	b.mu.Lock()
	b.Paired = true
	b.ActiveSignIn = true
	b.SignInEnded = false
	b.PairingGone = false
	b.PairingReplaced = false
	b.QRMode = false
	b.Account = email
	b.Cookies = maps.Clone(cookies)
	err = b.saveBackendLocked()
	b.mu.Unlock()
	return err
}

func (b *FakeBackend) PairWithQR(ctx context.Context, sessionPath string, _ zerolog.Logger, showQR func(code string, attempt int), maxAttempts int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if b.NetworkErr != nil {
		err := fmt.Errorf("%w: %w", ErrNetwork, b.NetworkErr)
		b.mu.Unlock()
		return err
	}
	code := b.QRCode
	if code == "" {
		code = "https://support.google.com/messages/?p=web_computer#?c=FAKE_QR_CODE"
	}
	confirmCh := b.ConfirmCh
	confirmDelay := b.ConfirmDelay
	pairErr := b.PairErr
	timeout := b.PairingTimeout
	cancelled := b.PairingCancelled
	b.mu.Unlock()

	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	if showQR != nil {
		showQR(code, 1)
	}
	if confirmCh != nil {
		select {
		case <-confirmCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	} else if confirmDelay > 0 {
		t := time.NewTimer(confirmDelay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
	switch {
	case pairErr != nil:
		return pairErr
	case cancelled:
		return errors.New("pairing was cancelled on the phone")
	case timeout:
		return errors.New("timed out waiting for the QR code to be scanned; run `msgprune pair` to try again")
	}

	if sessionPath != "" {
		auth := libgm.NewAuthData()
		auth.Browser = &gmproto.Device{}
		auth.TachyonAuthToken = []byte("fake-qr-token")
		if err := saveAuth(sessionPath, auth); err != nil {
			return err
		}
		_ = os.Remove(sessionPath + ".ended")
	}

	b.mu.Lock()
	b.Paired = true
	b.ActiveSignIn = true
	b.SignInEnded = false
	b.PairingGone = false
	b.PairingReplaced = false
	b.QRMode = true
	b.Account = ""
	b.Cookies = nil
	err := b.saveBackendLocked()
	b.mu.Unlock()
	return err
}

func (b *FakeBackend) CheckSignIn(ctx context.Context, _ string, _ zerolog.Logger, cookies map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.Paired {
		return "", ErrNotPaired
	}
	if b.QRMode {
		return "", errNotGoogleSignIn
	}
	email, err := b.resolveEmailLocked(cookies)
	if err != nil {
		return "", err
	}
	if b.Account != "" && !strings.EqualFold(email, b.Account) {
		return email, fmt.Errorf("%w: that sign-in is for %s, but msgprune was paired using %s", ErrWrongAccount, email, b.Account)
	}
	return email, nil
}

func (b *FakeBackend) RefreshSignIn(ctx context.Context, _ string, _ zerolog.Logger, cookies map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	b.mu.Lock()
	if !b.Paired {
		b.mu.Unlock()
		return "", ErrNotPaired
	}
	if b.QRMode {
		b.mu.Unlock()
		return "", errNotGoogleSignIn
	}
	email, err := b.resolveEmailLocked(cookies)
	if err != nil {
		b.mu.Unlock()
		return "", err
	}
	if b.Account != "" && !strings.EqualFold(email, b.Account) {
		b.mu.Unlock()
		return email, fmt.Errorf("%w: that sign-in is for %s, but msgprune was paired using %s", ErrWrongAccount, email, b.Account)
	}
	b.SignInEnded = false
	b.ActiveSignIn = true
	b.Cookies = maps.Clone(cookies)
	phone := b.Phone
	saveErr := b.saveBackendLocked()
	b.mu.Unlock()
	if saveErr != nil {
		return "", saveErr
	}
	if phone != nil {
		phone.mu.Lock()
		if errors.Is(phone.MessagesErr, ErrSignInEnded) || (phone.MessagesErr == nil && phone.FailMessagesAfter > 0) {
			phone.FailMessagesAfter = 0
			phone.MessagesErr = nil
		}
		phone.mu.Unlock()
	}
	return email, nil
}

func (b *FakeBackend) StoreSignIn(_ string, cookies map[string]string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.Paired {
		return ErrNotPaired
	}
	if b.QRMode {
		return nil
	}
	if b.Cookies == nil {
		b.Cookies = map[string]string{}
	}
	for k, v := range cookies {
		b.Cookies[k] = v
	}
	return b.saveBackendLocked()
}

func (b *FakeBackend) Unpair(ctx context.Context, sessionPath string, _ zerolog.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if sessionPath != "" {
		_ = removeSessionFiles(sessionPath)
	}
	if !b.Paired {
		_ = b.saveBackendLocked()
		return ErrNotPaired
	}
	b.Paired = false
	b.ActiveSignIn = false
	b.SignInEnded = false
	b.PairingGone = false
	b.PairingReplaced = false
	b.QRMode = false
	b.Account = ""
	b.Cookies = nil
	if err := b.saveBackendLocked(); err != nil && b.UnpairErr == nil {
		return err
	}
	return b.UnpairErr
}

// ----- the demo phone -----------------------------------------------------------------------------

// DemoPhone is a realistic made-up phone: ~45 conversations and years of RCS and MMS history.
// Names are invented and numbers use the 555-01xx range reserved for fiction.
func DemoPhone(statePath string) (*Fake, error) {
	rng := rand.New(rand.NewPCG(2026, 11))
	type thread struct {
		people []string
		weight float64 // how chatty (and media-heavy) the conversation is
	}
	threads := []thread{
		{[]string{"Mom", "Dad", "Jordan Lee"}, 10}, {[]string{"Mom"}, 7}, {[]string{"Priya Shah"}, 6},
		{[]string{"Sam Rivera", "Taylor Brooks", "Chris Park", "Priya Shah", "Morgan Diaz", "Riley Chen"}, 6.5},
		{[]string{"Alex Kim"}, 4}, {[]string{"Dad"}, 3}, {[]string{"Morgan Diaz"}, 2.5},
		{[]string{"Avery Johnson", "Drew Patel", "Quinn Murphy"}, 2.5}, {[]string{"Riley Chen"}, 1.8},
		{[]string{"Jordan Lee"}, 1.6}, {[]string{"Casey Nguyen"}, 1.2}, {[]string{"Harper Wells"}, 1},
		{[]string{"Rowan Ellis"}, 0.8}, {[]string{"Skyler Gray"}, 0.6}, {[]string{"Logan Reyes"}, 0.5},
		{[]string{"Emerson Hall"}, 0.4},
	}
	for i := 0; i < 29; i++ {
		threads = append(threads, thread{[]string{fmt.Sprintf("(415) 555-01%02d", 20+i)}, 0.05 + float64(i%5)*0.04})
	}
	start := time.Date(2014, 3, 1, 9, 0, 0, 0, time.Local)
	rcsSince := time.Date(2020, 6, 1, 0, 0, 0, 0, time.Local)
	end := time.Date(2026, 11, 24, 20, 0, 0, 0, time.Local)
	span := end.Sub(start)

	var convs []Conversation
	var msgs []Message
	fileSizes := map[string]int64{}
	n := 0
	for i, t := range threads {
		conv := Conversation{ID: fmt.Sprintf("c%d", i+1), Name: joinNames(t.people), IsGroup: len(t.people) > 1,
			Members: t.people, Folder: "inbox"}
		if i == 9 || i == 13 {
			conv.Folder = "archive"
		}
		convs = append(convs, conv)
		count := int(t.weight * 3200)
		for k := 0; k < count; k++ {
			n++
			when := start.Add(time.Duration(math.Pow(rng.Float64(), 0.7) * float64(span)))
			rcs := when.After(rcsSince) && rng.Float64() < 0.9
			msg := Message{ID: fmt.Sprintf("m%d", n), ConversationID: conv.ID, Time: when,
				Outgoing: rng.Float64() < 0.45, OnPhone: true, Kind: "sms"}
			if rcs {
				msg.Kind = "rcs"
			}
			r := rng.Float64()
			switch {
			case r < 0.80: // plain text
				msg.HasText = true
			case r < 0.955: // photo
				msg.Media = []Media{demoMedia(rng, n, "image/jpeg", rcs)}
				if !rcs {
					msg.Kind = "mms"
					msg.HasText = rng.Float64() < 0.25 // MMS can carry a caption in the same message
				}
			case r < 0.985: // video
				msg.Media = []Media{demoMedia(rng, n, "video/mp4", rcs)}
				if !rcs {
					msg.Kind = "mms"
				}
			case r < 0.995: // voice note
				msg.Media = []Media{demoMedia(rng, n, "audio/mp4", rcs)}
			default: // a file
				msg.Media = []Media{demoMedia(rng, n, "application/pdf", rcs)}
			}
			if len(msg.Media) > 0 && !msg.Outgoing && rng.Float64() < 0.03 {
				msg.OnPhone = false // never downloaded / expired
			}
			if len(msg.Media) > 0 {
				for j := range msg.Media {
					msg.Media[j].PartID = fmt.Sprintf("part-%s-%d", msg.ID, j)
				}
				fileSizes[msg.Media[0].ID] = msg.Media[0].Size
				if end.Sub(when) > 30*24*time.Hour {
					// Like the real thing: Google only reports sizes for recent attachments.
					msg.Media[0].Size = 0
				}
			}
			msgs = append(msgs, msg)
		}
	}
	f := NewFake(convs, msgs)
	f.FileSizes = fileSizes
	f.PageSize = 100
	f.statePath = statePath
	if statePath != "" {
		if data, err := os.ReadFile(statePath); err == nil {
			var ids []string
			if err := json.Unmarshal(data, &ids); err != nil {
				return nil, fmt.Errorf("demo state %s is damaged: %w", statePath, err)
			}
			for _, id := range ids {
				f.deleted[id] = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return f, nil
}

func demoMedia(rng *rand.Rand, n int, mime string, rcs bool) Media {
	const kb, mb = 1000.0, 1000.0 * 1000
	var median, spread, lo, hi float64
	ext := "jpg"
	switch mime {
	case "image/jpeg":
		median, spread, lo, hi = 2.6*mb, 0.45, 0.4*mb, 9*mb
		if !rcs {
			median, spread, lo, hi = 420*kb, 0.5, 40*kb, 1.2*mb
		}
	case "video/mp4":
		ext = "mp4"
		median, spread, lo, hi = 38*mb, 0.9, 2*mb, 400*mb
		if !rcs {
			median, spread, lo, hi = 1.4*mb, 0.4, 0.3*mb, 3.5*mb
		}
	case "audio/mp4":
		ext = "m4a"
		median, spread, lo, hi = 400*kb, 0.6, 20*kb, 6*mb
	default:
		ext = "pdf"
		median, spread, lo, hi = 900*kb, 1.0, 30*kb, 40*mb
	}
	size := math.Exp(math.Log(median) + spread*rng.NormFloat64())
	size = math.Max(lo, math.Min(hi, size))
	w, h := int64(0), int64(0)
	switch mime {
	case "image/jpeg":
		w, h = 4032, 3024
		if !rcs {
			w, h = 1024, 768
		}
		size = float64(w*h) * 0.21 * math.Exp(0.3*rng.NormFloat64())
	case "video/mp4":
		w, h = 1920, 1080
		if !rcs {
			w, h = 640, 480
		}
	}
	return Media{ID: fmt.Sprintf("media%d", n), Name: fmt.Sprintf("file%d.%s", n, ext), MimeType: mime,
		Size: max(int64(size), 1), Key: []byte{1}, Width: w, Height: h}
}

func joinNames(people []string) string {
	if len(people) <= 4 {
		out := ""
		for i, p := range people {
			if i > 0 {
				out += ", "
			}
			out += p
		}
		return out
	}
	return joinNames(people[:4]) + fmt.Sprintf(" +%d more", len(people)-4)
}
