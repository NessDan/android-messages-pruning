// Package gm is msgprune's view of Google Messages: a few plain types, and Backend/Source
// interfaces implemented by the real connection (client.go, via Messages for Web's protocol) and by
// a fake phone used for tests and --demo (fake.go).
package gm

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// Conversation is a chat, one-to-one or group.
type Conversation struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	IsGroup  bool      `json:"group,omitempty"`
	Members  []string  `json:"members,omitempty"`
	Folder   string    `json:"folder"`
	LastTime time.Time `json:"last_time"`
	Pinned   bool      `json:"pinned,omitempty"`
	Unread   bool      `json:"unread,omitempty"`
}

// Media is one photo, video, audio clip or file attached to a message.
type Media struct {
	ID       string `json:"id"`
	PartID   string `json:"part_id,omitempty"` // message part / ActionMessageID for requesting an attachment from the phone
	Key      []byte `json:"key,omitempty"`     // decryption key, only needed to download a copy
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime,omitempty"`
	Size     int64  `json:"size"`
	Width    int64  `json:"w,omitempty"`
	Height   int64  `json:"h,omitempty"`
}

// Category is "image", "video", "audio" or "other".
func (m Media) Category() string {
	mt := strings.ToLower(m.MimeType)
	switch {
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	}
	return "other"
}

// Message is what msgprune needs to know about a message. The text itself is never kept:
// only whether there was any.
type Message struct {
	ID             string    `json:"id"`
	ConversationID string    `json:"conv"`
	Time           time.Time `json:"time"`
	Outgoing       bool      `json:"out,omitempty"`
	HasText        bool      `json:"has_text,omitempty"` // text, subject or location: never deleted
	OnPhone        bool      `json:"on_phone"`           // false: never downloaded, or expired
	Kind           string    `json:"kind,omitempty"`     // sms, mms or rcs when known
	Media          []Media   `json:"media,omitempty"`
	System         bool      `json:"-"` // tombstones, deleted placeholders and other system rows
}

// MediaSize is the total size of the message's attachments.
func (m Message) MediaSize() int64 {
	var n int64
	for _, x := range m.Media {
		n += x.Size
	}
	return n
}

func categoryPriority(cat string) int {
	switch cat {
	case "video":
		return 4
	case "image":
		return 3
	case "audio":
		return 2
	default:
		return 1
	}
}

// Category of the message: the category of its largest attachment (or highest-priority type when sizes are unknown).
func (m Message) Category() string {
	if len(m.Media) == 0 {
		return "other"
	}
	bestSize := int64(-1)
	bestPrio := -1
	cat := "other"
	for _, x := range m.Media {
		c := x.Category()
		p := categoryPriority(c)
		if x.Size > bestSize || (x.Size == bestSize && p > bestPrio) {
			bestSize, bestPrio, cat = x.Size, p, c
		}
	}
	return cat
}

// Notice is a message for the person running msgprune (phone offline, battery low, ...).
type Notice func(string)

// Source is a phone msgprune can read and delete from.
type Source interface {
	// Conversations lists every conversation (inbox, archive and spam).
	Conversations(ctx context.Context) ([]Conversation, error)
	// Messages pages through a conversation from newest to oldest, starting at from: "" for the
	// newest message, or a resume point that came with an earlier page. Each page comes with the
	// resume point just after it ("" once there's nothing left). An error from page stops paging
	// and is returned as is.
	Messages(ctx context.Context, conv Conversation, from string, page func(batch []Message, next string) error) error
	// DeleteMessage deletes one message from the phone.
	DeleteMessage(ctx context.Context, msg Message) error
	// StillThere re-reads the phone to see whether a message exists.
	StillThere(ctx context.Context, msg Message) (bool, error)
	// DeletedNotices delivers the IDs of messages the phone reports as deleted. After accepting a
	// deletion, the phone sends one once it has done it, so how far these lag behind shows how far
	// behind the phone is. A phone that doesn't send them leaves the channel empty.
	DeletedNotices() <-chan string
	// DownloadMedia streams one attachment.
	DownloadMedia(ctx context.Context, m Media) (io.ReadCloser, error)
	// UseSignIn gives a live connection a fresher copy of the Google sign-in.
	UseSignIn(cookies map[string]string) bool
	// Restoring reports whether the phone said Messages is still restoring from a backup.
	Restoring() bool
	// SetPageSize sets how many messages to ask for per request (<=0 uses default).
	SetPageSize(n int64)
	Close() error
}

// MessageMediaDownloader is optionally implemented by a Source that can retrieve an attachment
// on demand from the phone (via GetFullSizeImage) when the cached inventory doesn't have a key.
type MessageMediaDownloader interface {
	DownloadMessageMedia(ctx context.Context, msg Message, mediaIndex int, m Media) (io.ReadCloser, error)
}

// Inspector is optionally implemented by a Source that can provide anonymized attachment debug info.
type Inspector interface {
	RecentConversations(ctx context.Context, n int) ([]Conversation, error)
	InspectMedia(ctx context.Context, conv Conversation, pages int) ([]MediaDebug, int, error)
}

// PairCallbacks receives progress updates during Google-account pairing.
type PairCallbacks struct {
	OnAccount   func(email string)
	OnEmoji     func(emoji string)
	OnConfirmed func()
}

// Backend abstracts pairing, sign-in lifecycle, opening connections, and unpairing.
type Backend interface {
	HasPairing(sessionPath string) bool
	HasActiveSignIn(sessionPath string) bool
	Open(ctx context.Context, sessionPath string, log zerolog.Logger, notice Notice) (Source, error)
	PairWithGoogle(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string, cb PairCallbacks) error
	PairWithQR(ctx context.Context, sessionPath string, log zerolog.Logger, showQR func(code string, attempt int), maxAttempts int) error
	CheckSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error)
	RefreshSignIn(ctx context.Context, sessionPath string, log zerolog.Logger, cookies map[string]string) (string, error)
	StoreSignIn(sessionPath string, cookies map[string]string) error
	Unpair(ctx context.Context, sessionPath string, log zerolog.Logger) error
}

var (
	ErrNotPaired      = errors.New("msgprune isn't paired with a phone yet: run `msgprune pair` first")
	ErrUnpaired       = errors.New("your phone ended this pairing (or it expired): run `msgprune pair` again")
	ErrNoResponse     = errors.New("your phone didn't answer. Check that it's on, unlocked recently, connected to the internet, and that Messages is installed and set up")
	ErrDeleteRefused  = errors.New("the phone said it couldn't delete the message")
	ErrConnectionLost = errors.New("lost the connection to Google Messages")
	// ErrPairingReplaced: what the phone sends can't be decrypted, so it's using a different pairing.
	ErrPairingReplaced = errors.New("your phone stopped using msgprune's pairing: what it sends can't be decrypted any " +
		"more. Pairing Messages for Web in a browser replaces it (the phone keeps one web pairing at a time), and so " +
		"does removing it in Messages > Device pairing. Run `msgprune pair --force` to pair again")
	// ErrSignInEnded: Google stopped accepting msgprune's copy of the Google sign-in (usually because
	// the browser it was copied from refreshed it). The pairing with the phone is fine; it just needs
	// a freshly copied sign-in (`msgprune pair` asks for one, no emoji needed).
	ErrSignInEnded = errors.New("Google ended msgprune's sign-in (the browser it was copied from refreshed it). " +
		"Run `msgprune pair` and copy the request again; you won't need to tap an emoji")
	// ErrSignInNotRecognised: Google answered, but not as a signed-in account. The copy has expired,
	// or the browser it came from isn't signed in for Messages.
	ErrSignInNotRecognised = errors.New("Google didn't recognise the sign-in (it may have expired)")
	ErrWrongAccount        = errors.New("that sign-in is for a different Google account")
	ErrNetwork             = errors.New("couldn't reach Google Messages")
	ErrSwitchedToGoogle    = errors.New("your phone is set to Google Account pairing; connect with Google Sign-In, or tap 'Switch to QR pairing' under Device pairing on your phone")

	// Canonical aliases.
	ErrNoPairing      = ErrNotPaired
	ErrPairingGone    = ErrUnpaired
	ErrSignInRejected = ErrSignInNotRecognised
)
