package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/NessDan/android-messages-pruning/internal/adb"
	"github.com/NessDan/android-messages-pruning/internal/ui"
)

func (a *app) adbClient() *adb.Client {
	if a.usbClient != nil {
		return a.usbClient
	}
	return &adb.Client{}
}

func (a *app) findADB(explicit string) (string, error) {
	if a.usbClient != nil && a.usbClient.FindADB != nil {
		return a.usbClient.FindADB(explicit)
	}
	return adb.FindADB(explicit)
}

func (a *app) currentUSBScan() *adb.ScanSummary {
	path := a.c.path("usb-scan.json")
	st, statErr := os.Stat(path)

	a.mu.Lock()
	cached := a.usbScan
	cachedMod := a.usbScanMod
	a.mu.Unlock()

	if statErr != nil {
		return cached
	}
	if cached != nil && cachedMod.Equal(st.ModTime()) {
		return cached
	}
	loaded, err := adb.LoadScan(a.c.dir())
	if err != nil {
		return cached
	}
	a.mu.Lock()
	a.usbScan = loaded
	a.usbScanMod = st.ModTime()
	a.mu.Unlock()
	return loaded
}

func (a *app) storeUSBScan(summary *adb.ScanSummary) {
	var mod time.Time
	if st, err := os.Stat(a.c.path("usb-scan.json")); err == nil {
		mod = st.ModTime()
	}
	a.mu.Lock()
	a.usbScan = summary
	a.usbScanMod = mod
	a.mu.Unlock()
}

func (a *app) handleUSBStatus(w http.ResponseWriter, r *http.Request) {
	p, err := a.findADB("")
	if err != nil {
		writeJSON(w, map[string]any{"adbFound": false, "adbPath": ""})
		return
	}
	writeJSON(w, map[string]any{"adbFound": true, "adbPath": p})
}

func (a *app) handleUSBDoctor(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device  string `json:"device"`
		ADBPath string `json:"adbPath"`
	}
	if err := readOptionalJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rep, err := a.adbClient().Doctor(ctx, req.ADBPath, req.Device)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, rep)
}

func (a *app) handleUSBScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device  string `json:"device"`
		ADBPath string `json:"adbPath"`
	}
	if err := readOptionalJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	err := a.start("usb-scan", func(ctx context.Context, j *job) (any, error) {
		a.update(func() { j.Line = "Connecting to phone over USB…" })
		summary, err := a.adbClient().Scan(ctx, req.ADBPath, req.Device, a.c.dir(), func(done, total int, line string) {
			a.update(func() { j.Done, j.Total, j.Line = done, total, line })
		})
		if err != nil {
			return nil, err
		}
		a.storeUSBScan(summary)
		return summary, nil
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

type usbFilterReq struct {
	Kinds       []string `json:"kinds"`
	MinSize     int64    `json:"minSize"`
	OlderThan   string   `json:"olderThan"`
	Before      string   `json:"before"`
	OnlyThreads []int    `json:"onlyThreads"`
	SkipThreads []int    `json:"skipThreads"`
	Limit       int      `json:"limit"`
}

func (q usbFilterReq) toADBFilters() (adb.Filters, error) {
	f := adb.Filters{Types: map[string]bool{}}
	for _, k := range q.Kinds {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "image", "video", "audio", "other":
			f.Types[strings.ToLower(strings.TrimSpace(k))] = true
		default:
			return f, fmt.Errorf("unknown kind %q", k)
		}
	}
	if len(f.Types) == 0 {
		return f, errors.New("Pick at least one kind of attachment.")
	}
	if q.MinSize < 0 {
		return f, errors.New("Minimum size must be 0 or greater.")
	}
	if q.Limit < 0 {
		return f, errors.New("Limit must be 0 or greater.")
	}
	f.MinSize = q.MinSize
	f.Limit = q.Limit

	cutoff := strings.TrimSpace(q.OlderThan)
	switch {
	case cutoff == "custom":
		custom := strings.TrimSpace(q.Before)
		if custom == "" {
			return f, errors.New("Enter a custom date or age (for example 2024-01-31 or 90d).")
		}
		var err error
		if f.Before, err = ui.ParseCutoff(custom, time.Now()); err != nil {
			return f, err
		}
	case cutoff != "":
		var err error
		if f.Before, err = ui.ParseCutoff(cutoff, time.Now()); err != nil {
			return f, err
		}
	case strings.TrimSpace(q.Before) != "":
		var err error
		if f.Before, err = ui.ParseCutoff(strings.TrimSpace(q.Before), time.Now()); err != nil {
			return f, err
		}
	}

	if len(q.OnlyThreads) > 0 {
		f.OnlyThreads = make(map[int]bool, len(q.OnlyThreads))
		for _, id := range q.OnlyThreads {
			f.OnlyThreads[id] = true
		}
	}
	if len(q.SkipThreads) > 0 {
		f.SkipThreads = make(map[int]bool, len(q.SkipThreads))
		for _, id := range q.SkipThreads {
			f.SkipThreads[id] = true
		}
	}
	return f, nil
}

func (a *app) handleUSBPreview(w http.ResponseWriter, r *http.Request) {
	var q usbFilterReq
	if err := readJSON(r, &q); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := q.toADBFilters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	inv := a.currentUSBScan()
	writeJSON(w, adb.Preview(inv, f))
}

func (a *app) handleUSBPrune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		usbFilterReq
		Device        string `json:"device"`
		ADBPath       string `json:"adbPath"`
		Confirm       string `json:"confirm"`
		Backup        *bool  `json:"backup"`
		BackupDir     string `json:"backupDir"`
		SaveTo        string `json:"saveTo"`
		Placeholder   *bool  `json:"placeholder"`
		NoPlaceholder bool   `json:"noPlaceholder"`
	}
	if err := readJSON(r, &req); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	confirm := strings.ToLower(strings.TrimSpace(req.Confirm))
	if confirm != "delete" && confirm != "prune" {
		jsonError(w, http.StatusBadRequest, "Type delete to confirm.")
		return
	}
	f, err := req.toADBFilters()
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	backup := true
	if req.Backup != nil {
		backup = *req.Backup
	}
	rawBackupDir := strings.TrimSpace(req.BackupDir)
	if rawBackupDir == "" {
		rawBackupDir = strings.TrimSpace(req.SaveTo)
	}
	var backupDir string
	if backup {
		if rawBackupDir == "" {
			backupDir = filepath.Join(a.defaultBackupDir(), "usb-mms")
		} else {
			backupDir, err = normalizeSaveTo(rawBackupDir)
			if err != nil {
				jsonError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}
	placeholder := !req.NoPlaceholder
	if req.Placeholder != nil {
		placeholder = *req.Placeholder
	}

	err = a.start("usb-prune", func(ctx context.Context, j *job) (any, error) {
		inv := a.currentUSBScan()
		if inv == nil {
			return nil, errors.New("No USB scan yet: scan your phone first.")
		}
		prev := adb.Preview(inv, f)
		if prev.Count == 0 {
			return nil, errors.New("Nothing matches these choices any more.")
		}
		a.update(func() { j.Total, j.Line = prev.Count, "Connecting to phone over USB…" })
		res, err := a.adbClient().Prune(ctx, req.ADBPath, req.Device, a.c.dir(), inv, f, adb.PruneOpts{
			Backup:      backup,
			BackupDir:   backupDir,
			Placeholder: placeholder,
			OnProgress: func(done, total int, line string) {
				a.update(func() { j.Done, j.Total, j.Line = done, total, line })
			},
		})
		if res.BackupDir != "" {
			res.BackupDir = ui.Home(res.BackupDir)
		}
		if res.Journal != "" {
			res.Journal = ui.Home(res.Journal)
		}
		if err == nil {
			a.update(func() { j.Done = prev.Count })
		}
		return res, err
	})
	if err != nil {
		jsonError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}
