package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/NessDan/android-messages-pruning/internal/ui"
)

// The browser extension that hands the app this browser's Google sign-in, so nobody has to copy
// it by hand (see extension/helper.js for its rules). The app writes the extension to a folder
// for the browser's "Load unpacked", and puts a key of its own in that folder. The key ties the
// two together:
//
//   - msgprune proves to the extension that it knows the key, so the extension asks its question
//     only for the msgprune that wrote its folder, never for another page on this computer.
//   - The extension locks the sign-in with the key, so only this msgprune can read what it hands
//     over: not the page that carries it, and not a program that later answers at this address.
//
//go:embed extension
var extensionFiles embed.FS

// What the key is used for; the extension uses the same words (see extension/helper.js).
const (
	helperProof = "msgprune helper proof v1"
	helperSeal  = "msgprune helper seal v1"
)

// extensionInfo tells the page where the browser extension is.
type extensionInfo struct {
	IDs  []string `json:"ids"`            // the IDs it can have in a browser
	Dir  string   `json:"dir,omitempty"`  // its folder, for "Load unpacked", shortened for showing
	Path string   `json:"path,omitempty"` // the same, in full
	key  []byte   // shared with the extension through its folder; nil if the folder couldn't be written
}

func setUpExtension(dir string, log zerolog.Logger) *extensionInfo {
	id, err := extensionID()
	if err != nil {
		log.Warn().Err(err).Msg("The browser extension's manifest is damaged")
		return nil
	}
	info := &extensionInfo{IDs: []string{id}}
	if err := installExtension(dir); err != nil {
		log.Warn().Err(err).Msg("Couldn't write the browser extension's folder")
		return info
	}
	if info.key, err = installKey(dir); err != nil {
		log.Warn().Err(err).Msg("Couldn't write the browser extension's key")
		return info
	}
	info.Dir, info.Path = ui.Home(dir), dir
	return info
}

// extensionID is the ID browsers give the extension. It comes from the key in the manifest, so
// it's the same wherever the extension is loaded from.
func extensionID() (string, error) {
	data, err := extensionFiles.ReadFile("extension/manifest.json")
	if err != nil {
		return "", err
	}
	var manifest struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", err
	}
	key, err := base64.StdEncoding.DecodeString(manifest.Key)
	if err != nil || len(key) == 0 {
		return "", errors.New("no key in the extension's manifest")
	}
	sum := sha256.Sum256(key)
	id := make([]byte, 0, 32)
	for _, b := range sum[:16] {
		id = append(id, 'a'+b>>4, 'a'+b&15)
	}
	return string(id), nil
}

// installExtension writes the extension's files to dir. It only rewrites what differs, so a
// folder a browser has loaded stays untouched from one run to the next.
func installExtension(dir string) error {
	return fs.WalkDir(extensionFiles, "extension", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(name, "extension")))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := extensionFiles.ReadFile(name)
		if err != nil {
			return err
		}
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
			return nil
		}
		return os.WriteFile(target, data, 0o644)
	})
}

// installKey returns the key in the extension's folder, making one the first time. It stays the
// same from run to run, so an extension that's been added to a browser keeps working.
func installKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, "install.json")
	var file struct {
		Key string `json:"key"`
	}
	if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &file) == nil {
		if key, err := base64.StdEncoding.DecodeString(file.Key); err == nil && len(key) == 32 {
			return key, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	file.Key = base64.StdEncoding.EncodeToString(key)
	data, _ := json.Marshal(file)
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func helperMAC(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}

// proof answers the extension's challenge: only a msgprune with the key can, and the answer is
// good for this address and this run alone.
func (e *extensionInfo) proof(origin, instance, nonce string) string {
	return hex.EncodeToString(helperMAC(e.key, strings.Join([]string{helperProof, origin, instance, nonce}, "\n")))
}

// sealedSignIn is the sign-in as the extension hands it over: AES-256-GCM, with a key made from
// the install key, for one address and one run of msgprune.
type sealedSignIn struct {
	IV   string `json:"iv"`
	Data string `json:"data"`
}

var errNotSealedForUs = errors.New("That sign-in wasn't locked for this msgprune. On the chrome://extensions page, " +
	"remove the msgprune extension and add it again from this msgprune's folder (step 1 shows it).")

// open unlocks a sign-in the extension sealed for this address and this run, a moment ago.
func (e *extensionInfo) open(s sealedSignIn, origin, instance string, now time.Time) (map[string]string, error) {
	block, err := aes.NewCipher(helperMAC(e.key, helperSeal))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	iv, err1 := base64.StdEncoding.DecodeString(s.IV)
	data, err2 := base64.StdEncoding.DecodeString(s.Data)
	if err1 != nil || err2 != nil || len(iv) != gcm.NonceSize() {
		return nil, errNotSealedForUs
	}
	plain, err := gcm.Open(nil, iv, data, []byte(strings.Join([]string{helperSeal, origin, instance}, "\n")))
	if err != nil {
		return nil, errNotSealedForUs
	}
	var msg struct {
		Cookies map[string]string `json:"cookies"`
		At      int64             `json:"at"` // when it was sealed, in milliseconds
	}
	if err := json.Unmarshal(plain, &msg); err != nil {
		return nil, errNotSealedForUs
	}
	if age := now.Sub(time.UnixMilli(msg.At)); age > 10*time.Minute || age < -10*time.Minute {
		return nil, errors.New("That sign-in was handed over too long ago. Try again.")
	}
	return msg.Cookies, nil
}

var helperNonce = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

func (a *app) handleProve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nonce string `json:"nonce"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.ext == nil || a.ext.key == nil {
		jsonError(w, http.StatusNotFound, "This msgprune has no extension set up.")
		return
	}
	if !helperNonce.MatchString(req.Nonce) {
		jsonError(w, http.StatusBadRequest, "That isn't the extension's challenge.")
		return
	}
	writeJSON(w, map[string]string{"proof": a.ext.proof(a.origin(), a.instance, req.Nonce)})
}

// revealFolder shows dir in the file manager, so it's easy to pick in a browser's folder dialog.
var revealFolder = func(dir string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", dir).Start()
	case "windows":
		return exec.Command("explorer", "/select,"+dir).Start()
	}
	return exec.Command("xdg-open", filepath.Dir(dir)).Start()
}

func (a *app) handleShowExtension(w http.ResponseWriter, r *http.Request) {
	if a.ext == nil || a.ext.Path == "" {
		jsonError(w, http.StatusNotFound, "msgprune couldn't write the extension's folder.")
		return
	}
	if err := revealFolder(a.ext.Path); err != nil {
		jsonError(w, http.StatusInternalServerError, "Couldn't open the folder: "+err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
