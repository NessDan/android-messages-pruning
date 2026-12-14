package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func windowsExplorerOpenCmdLine(dir string) string {
	clean := strings.ReplaceAll(filepath.Clean(dir), `"`, "")
	return fmt.Sprintf(`explorer.exe "%s"`, clean)
}

func windowsExplorerSelectCmdLine(dir string) string {
	clean := strings.ReplaceAll(filepath.Clean(dir), `"`, "")
	return fmt.Sprintf(`explorer.exe /select,"%s"`, clean)
}

var (
	pickFolder = pickFolderNative
	openFolder = openFolderNative
)

func (a *app) handlePickFolder(w http.ResponseWriter, r *http.Request) {
	if p := strings.TrimSpace(os.Getenv("MSGPRUNE_FAKE_PICK_FOLDER")); p != "" {
		writeJSON(w, map[string]string{"path": p})
		return
	}
	chosen, cancelled, err := pickFolder(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if cancelled || chosen == "" {
		writeJSON(w, map[string]bool{"cancelled": true})
		return
	}
	writeJSON(w, map[string]string{"path": chosen})
}

func (a *app) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	dir, err := normalizeSaveTo(req.Path)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if dir == "" {
		jsonError(w, http.StatusBadRequest, "Enter a folder path first.")
		return
	}
	defaultDir := a.defaultBackupDir()
	if isSamePath(dir, defaultDir) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			jsonError(w, http.StatusInternalServerError, "Couldn't create the backup folder: "+err.Error())
			return
		}
	}
	st, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		jsonError(w, http.StatusNotFound, "That folder doesn't exist yet.")
		return
	}
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Couldn't check the folder: "+err.Error())
		return
	}
	if !st.IsDir() {
		jsonError(w, http.StatusBadRequest, "That path is a file, not a folder.")
		return
	}
	if !a.canOpenFolder(dir) {
		jsonError(w, http.StatusForbidden, "For safety, msgprune only opens its own folders or a msgprune backup folder.")
		return
	}
	target := canonicalPath(dir)
	if err := openFolder(target); err != nil {
		jsonError(w, http.StatusInternalServerError, "Couldn't open the folder: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "path": target})
}

func (a *app) canOpenFolder(dir string) bool {
	if isSameOrWithin(dir, a.c.dir()) {
		return true
	}
	if a.ext != nil && a.ext.Path != "" && isSameOrWithin(dir, a.ext.Path) {
		return true
	}
	if isSameOrWithin(dir, a.defaultBackupDir()) {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "index.csv")); err == nil && !st.IsDir() {
		return true
	}
	return false
}

func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(p)
	if parent != p {
		return filepath.Join(canonicalPath(parent), filepath.Base(p))
	}
	return filepath.Clean(p)
}

func isSamePath(a, b string) bool {
	ca, cb := canonicalPath(a), canonicalPath(b)
	if ca == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func isSameOrWithin(target, base string) bool {
	ct, cb := canonicalPath(target), canonicalPath(base)
	if ct == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		ct = strings.ToLower(ct)
		cb = strings.ToLower(cb)
	}
	rel, err := filepath.Rel(cb, ct)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
