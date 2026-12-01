package main

import (
	"maps"
	"sync"

	"github.com/NessDan/android-messages-pruning/internal/gm"
)

// keeper holds the newest copy of the Google sign-in that Google accepted in this run of
// msgprune, and passes it on: to the connection that's open, and to the next one before it
// opens. In the app, the browser extension keeps handing over fresh copies, which is how a long
// scan stays signed in while the browser goes on refreshing its sign-in.
type keeper struct {
	mu      sync.Mutex
	cookies map[string]string
	live    *gm.Client
}

// put takes a copy that Google just accepted. It reports whether an open connection took it
// (which also saves it with the pairing).
func (k *keeper) put(cookies map[string]string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.cookies = maps.Clone(cookies)
	return k.live != nil && k.live.UseSignIn(cookies)
}

// latest is the newest copy, or nil if this run hasn't been given one.
func (k *keeper) latest() map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return maps.Clone(k.cookies)
}

// attach makes cli the connection that gets fresh copies from now on, starting with the newest.
func (k *keeper) attach(cli *gm.Client) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.live = cli
	if k.cookies != nil {
		cli.UseSignIn(k.cookies)
	}
}
