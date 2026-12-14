// Package adb implements Android USB/ADB diagnostics, storage survey, MMS scanning,
// SHA-256 backup-before-delete, and canary-verified attachment pruning using only the Go
// standard library and stock Android shell tools (`content`, `appops`, `dumpsys`, `getprop`, `sh`).
// Nothing is installed on the phone.
package adb

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// RemoteDir is the temporary directory on the phone for parallel helper scripts.
	// Always cleaned up on exit.
	RemoteDir = "/data/local/tmp/msgprune"

	// MessagesPkg is Google Messages' Android package name.
	MessagesPkg = "com.google.android.apps.messaging"
	// TelephonyPkg is Android's system SMS/MMS provider package name.
	TelephonyPkg = "com.android.providers.telephony"
	// ShellPkg is the adb shell package whose WRITE_SMS app-op is temporarily allowed during prune.
	ShellPkg = "com.android.shell"

	// MsgBoxInbox and MsgBoxSent are the only MMS boxes msgprune will ever modify.
	// Drafts (3), outbox (4), failed (5), and queued (6) are never touched.
	MsgBoxInbox = 1
	MsgBoxSent  = 2

	// PlaceholderPrefix marks text/plain placeholder parts inserted by msgprune.
	PlaceholderPrefix = "msgprune_ph_"

	minFreeAfterBackup     = 5_000_000_000 // leave at least 5 GB spare when backing up
	verifyChunkSize        = 300           // part/message IDs per verification query
	batchMessagesSize      = 250           // messages per parallel prune batch
	defaultWorkers         = 6             // parallel workers on the phone
	defaultDownloadWorkers = 4             // parallel attachment backups over USB
	cleanupTimeout         = 15 * time.Second
)

var (
	mediaCategories = []string{"image", "video", "audio", "other"}

	categoryLabels = map[string]string{
		"image": "Photos",
		"video": "Videos",
		"audio": "Audio",
		"other": "Other files",
	}

	categoryNouns = map[string][2]string{
		"image": {"photo", "photos"},
		"video": {"video", "videos"},
		"audio": {"audio clip", "audio clips"},
		"other": {"file", "files"},
	}

	vcardTypes = map[string]bool{
		"text/x-vcard":     true,
		"text/vcard":       true,
		"text/directory":   true,
		"text/x-vcalendar": true,
		"text/calendar":    true,
	}

	mimeExts = map[string]string{
		"image/jpeg":      ".jpg",
		"image/jpg":       ".jpg",
		"image/png":       ".png",
		"image/gif":       ".gif",
		"image/heic":      ".heic",
		"image/heif":      ".heif",
		"image/webp":      ".webp",
		"image/bmp":       ".bmp",
		"video/mp4":       ".mp4",
		"video/3gpp":      ".3gp",
		"video/3gpp2":     ".3g2",
		"video/quicktime": ".mov",
		"video/webm":      ".webm",
		"audio/amr":       ".amr",
		"audio/mp4":       ".m4a",
		"audio/aac":       ".aac",
		"audio/mpeg":      ".mp3",
		"audio/ogg":       ".ogg",
		"audio/3gpp":      ".3gp",
		"audio/x-wav":     ".wav",
		"audio/wav":       ".wav",
		"text/x-vcard":    ".vcf",
		"text/vcard":      ".vcf",
		"application/pdf": ".pdf",
	}

	indexFields = []string{
		"part_id", "message_id", "conversation", "date", "direction", "type", "size", "sha256", "file",
	}

	providerErrorMarkers = []string{
		"Error while accessing provider",
		"Permission Denial",
		"SecurityException",
		"IllegalArgumentException",
		"SQLiteException",
		"Unknown URI",
		"Unsupported",
	}

	rowPrefixRe   = regexp.MustCompile(`^Row: \d+ `)
	versionNameRe = regexp.MustCompile(`versionName=(\S+)`)
	roleHoldersRe = regexp.MustCompile(`^[\w.;\s]+$`)
	dataFreeRe    = regexp.MustCompile(`Data-Free:\s*(\d+)K\s*/\s*(\d+)K\s*total`)
	appopsModeRe  = regexp.MustCompile(`^(Uid mode:\s*)?WRITE_SMS:\s*(\w+)`)
	appopsDefRe   = regexp.MustCompile(`^Default mode:\s*(\w+)`)
	extSuffixRe   = regexp.MustCompile(`\.([A-Za-z0-9]{1,5})$`)
	placeholderRe = regexp.MustCompile(`^` + regexp.QuoteMeta(PlaceholderPrefix) + `(\d+)_([\d-]+)\.txt$`)
	nonDigitRe    = regexp.MustCompile(`\D`)
	hasLetterAtRe = regexp.MustCompile(`[A-Za-z@]`)
	multiSpaceRe  = regexp.MustCompile(`\s+`)
	winReservedRe = regexp.MustCompile(`^(?i)(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])(\.|$)`)
)

// RunResult holds raw stdout, stderr, and exit code from running an external command.
type RunResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Runner executes external adb commands. Tests can supply a fake Runner to run 100% offline.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (RunResult, error)
	Stream(ctx context.Context, onLine func(line string), name string, args ...string) error
}

type osRunner struct{}

func (osRunner) Run(ctx context.Context, name string, args ...string) (RunResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := RunResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err == nil {
		return res, nil
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

func (osRunner) Stream(ctx context.Context, onLine func(line string), name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}
	_ = pw.Close()

	reader := bufio.NewReader(pr)
	for {
		line, rerr := reader.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
			if onLine != nil {
				onLine(line)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = pr.Close()
			_ = cmd.Wait()
			return rerr
		}
	}
	_ = pr.Close()
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil
		}
		return err
	}
	return nil
}

// Client executes ADB operations using an injectable Runner (defaulting to os/exec).
type Client struct {
	Runner    Runner
	FreeSpace func(path string) (uint64, error)
	FindADB   func(explicit string) (string, error)
}

func (c *Client) runner() Runner {
	if c != nil && c.Runner != nil {
		return c.Runner
	}
	return osRunner{}
}

func (c *Client) freeSpace(path string) (uint64, error) {
	if c != nil && c.FreeSpace != nil {
		return c.FreeSpace(path)
	}
	return freeDiskBytes(path)
}

func (c *Client) resolveADB(explicit string) (string, error) {
	if c != nil && c.FindADB != nil {
		return c.FindADB(explicit)
	}
	if c != nil && c.Runner != nil && strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit), nil
	}
	return FindADB(explicit)
}

// ----- Public Data Types -------------------------------------------------------------------------

// DeviceInfo describes one phone reported by `adb devices -l`.
type DeviceInfo struct {
	Serial string `json:"serial"`
	State  string `json:"state"`
	Model  string `json:"model"`
}

// DoctorReport summarizes USB/ADB readiness, storage survey, and recommended mode.
type DoctorReport struct {
	AdbFound            bool         `json:"adbFound"`
	AdbPath             string       `json:"adbPath,omitempty"`
	Devices             []DeviceInfo `json:"devices"`
	Selected            *DeviceInfo  `json:"selected,omitempty"`
	AndroidVersion      string       `json:"androidVersion,omitempty"`
	DefaultSMS          string       `json:"defaultSms,omitempty"`
	MessagesVersion     string       `json:"messagesVersion,omitempty"`
	GoogleMessagesBytes int64        `json:"googleMessagesBytes"`
	TelephonyStoreBytes int64        `json:"telephonyStoreBytes"`
	PhoneFreeBytes      int64        `json:"phoneFreeBytes"`
	PhoneTotalBytes     int64        `json:"phoneTotalBytes"`
	CanReadSMS          bool         `json:"canReadSms"`
	CanReadMMS          bool         `json:"canReadMms"`
	CanReadParts        bool         `json:"canReadParts"`
	CanReadContacts     bool         `json:"canReadContacts"`
	MMSPhotoVideoCount  int          `json:"mmsPhotoVideoCount"`
	WriteSMSMode        string       `json:"writeSmsMode,omitempty"`
	Recommendation      string       `json:"recommendation"`
	Summary             string       `json:"summary"`
	Error               string       `json:"error,omitempty"`
}

// KindRow summarizes attachments of one media category.
type KindRow struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

// YearRow summarizes attachments sent or received in a calendar year.
type YearRow struct {
	Year  int   `json:"year"`
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

// ConvRow summarizes attachments in one conversation thread.
type ConvRow struct {
	ThreadID int    `json:"threadId"`
	Name     string `json:"name"`
	Group    bool   `json:"group"`
	Count    int    `json:"count"`
	Bytes    int64  `json:"bytes"`
}

// Part describes a single MMS part row from `content://mms/part`.
type Part struct {
	ID       int    `json:"id"`
	MID      int    `json:"mid"`
	ThreadID int    `json:"threadId"`
	DateUnix int64  `json:"dateUnix"`
	MsgBox   int    `json:"msgBox"`
	CT       string `json:"ct"`
	CL       string `json:"cl,omitempty"`
	Name     string `json:"name,omitempty"`
	Size     int64  `json:"size"`
	Category string `json:"category"`
}

func (p Part) isPlaceholder() bool {
	return strings.HasPrefix(p.CL, PlaceholderPrefix)
}

func (p Part) effectiveCategory() string {
	if p.CT != "" {
		cat := Categorize(p.CT)
		if cat == "text" {
			return "text"
		}
		if p.Category == "" {
			return cat
		}
	}
	if p.Category != "" {
		return p.Category
	}
	return Categorize(p.CT)
}

func (p Part) direction() string {
	switch p.MsgBox {
	case MsgBoxInbox:
		return "received"
	case MsgBoxSent:
		return "sent"
	default:
		return fmt.Sprintf("box%d", p.MsgBox)
	}
}

// ScanSummary holds the aggregated USB MMS scan report plus the full in-memory part list.
type ScanSummary struct {
	ScannedAt       time.Time      `json:"scannedAt"`
	Device          DeviceInfo     `json:"device"`
	SMSCount        int            `json:"smsCount"`
	MMSCount        int            `json:"mmsCount"`
	AttachmentCount int            `json:"attachmentCount"`
	TotalBytes      int64          `json:"totalBytes"`
	ByKind          []KindRow      `json:"byKind"`
	ByYear          []YearRow      `json:"byYear"`
	Convs           []ConvRow      `json:"convs"`
	Parts           []Part         `json:"-"`
	ThreadNames     map[int]string `json:"-"`

	threadGroups map[int]bool
}

// Filters restricts which MMS attachments Preview and Prune match.
type Filters struct {
	Types       map[string]bool
	MinSize     int64
	Before      time.Time
	SkipThreads map[int]bool
	OnlyThreads map[int]bool
	Limit       int
}

// PreviewSummary reports what a prune with the given filters would delete.
type PreviewSummary struct {
	Count    int       `json:"count"`
	Messages int       `json:"messages"`
	Bytes    int64     `json:"bytes"`
	ByKind   []KindRow `json:"byKind"`
	Convs    []ConvRow `json:"convs"`
}

// PruneOpts configures how Prune backs up and deletes matched MMS attachments.
type PruneOpts struct {
	Backup      bool
	BackupDir   string
	Placeholder bool
	OnProgress  func(done, total int, line string)
}

// PruneResult summarizes a completed or interrupted prune run.
type PruneResult struct {
	Deleted   int    `json:"deleted"`
	Messages  int    `json:"messages"`
	Bytes     int64  `json:"bytes"`
	Failed    int    `json:"failed"`
	Saved     int    `json:"saved"`
	BackupDir string `json:"backupDir,omitempty"`
	Journal   string `json:"journal,omitempty"`
}

// ----- ADB Discovery -----------------------------------------------------------------------------

// FindADB locates the Android platform-tools `adb` binary across explicit path, environment,
// PATH, and common Windows, macOS, and Linux install locations.
func FindADB(explicit string) (string, error) {
	home, _ := os.UserHomeDir()
	return findADBWith(explicit, os.Getenv, exec.LookPath, runtime.GOOS, home, os.Stat, filepath.Glob)
}

func findADBWith(
	explicit string,
	getenv func(string) string,
	lookPath func(string) (string, error),
	goos string,
	home string,
	stat func(string) (os.FileInfo, error),
	glob func(string) ([]string, error),
) (string, error) {
	isValid := func(path string) bool {
		if path == "" {
			return false
		}
		info, err := stat(path)
		if err != nil || info.IsDir() {
			return false
		}
		if goos != "windows" && info.Mode()&0o111 == 0 {
			return false
		}
		return true
	}

	candidates := make([]string, 0, 12)
	if s := strings.TrimSpace(explicit); s != "" {
		candidates = append(candidates, s)
	}
	if s := strings.TrimSpace(getenv("MSGPRUNE_ADB")); s != "" {
		candidates = append(candidates, s)
	}
	if p, err := lookPath("adb"); err == nil && p != "" {
		candidates = append(candidates, p)
	}

	switch goos {
	case "windows":
		if local := strings.TrimSpace(getenv("LOCALAPPDATA")); local != "" {
			candidates = append(candidates, local+`\Android\Sdk\platform-tools\adb.exe`)
		}
		userProfile := strings.TrimSpace(getenv("USERPROFILE"))
		if userProfile == "" {
			userProfile = home
		}
		if userProfile != "" {
			candidates = append(candidates, userProfile+`\AppData\Local\Android\Sdk\platform-tools\adb.exe`)
			for _, pat := range []string{
				userProfile + `\Downloads\platform-tools*\platform-tools\adb.exe`,
				userProfile + `\Downloads\platform-tools*\adb.exe`,
			} {
				if matches, err := glob(pat); err == nil {
					sort.Strings(matches)
					candidates = append(candidates, matches...)
				}
			}
		}
		candidates = append(candidates, `C:\Android\platform-tools\adb.exe`)
	case "darwin":
		candidates = append(candidates, "/opt/homebrew/bin/adb", "/usr/local/bin/adb")
		if home != "" {
			candidates = append(candidates, home+"/Library/Android/sdk/platform-tools/adb")
		}
	default:
		if home != "" {
			candidates = append(candidates, home+"/Android/Sdk/platform-tools/adb")
		}
		candidates = append(candidates, "/usr/local/bin/adb", "/usr/bin/adb")
	}

	for _, cand := range candidates {
		if isValid(cand) {
			return cand, nil
		}
	}

	return "", errors.New(adbInstallHelp(goos))
}

func adbInstallHelp(goos string) string {
	switch goos {
	case "windows":
		return "adb (Android platform-tools) isn't installed. Install with: winget install Google.PlatformTools"
	case "darwin":
		return "adb (Android platform-tools) isn't installed. Install with: brew install --cask android-platform-tools"
	default:
		return "adb (Android platform-tools) isn't installed. Install with: sudo apt install adb"
	}
}

// ----- Device Helper & Raw ADB Commands ----------------------------------------------------------

type deviceHandle struct {
	runner      Runner
	adbPath     string
	serial      string
	model       string
	remoteReady bool
}

func (d *deviceHandle) adbArgs(extra ...string) []string {
	args := make([]string, 0, 2+len(extra))
	args = append(args, "-s", d.serial)
	args = append(args, extra...)
	return args
}

func (d *deviceHandle) shell(ctx context.Context, cmd string, check bool) (string, error) {
	res, err := d.runner.Run(ctx, d.adbPath, d.adbArgs("shell", "-T", cmd)...)
	if err != nil {
		return "", err
	}
	out := string(res.Stdout)
	errText := string(res.Stderr)
	if check {
		problem := detectProviderError(out, errText)
		if problem != "" || res.ExitCode != 0 {
			detail := problem
			if detail == "" {
				detail = strings.TrimSpace(errText)
			}
			if detail == "" {
				detail = strings.TrimSpace(out)
			}
			snippet := cmd
			if len(snippet) > 200 {
				snippet = snippet[:200]
			}
			return out, fmt.Errorf("phone command failed: %s\n%s", snippet, detail)
		}
	}
	return out, nil
}

func (d *deviceHandle) shellBytes(ctx context.Context, cmd string) ([]byte, string, int, error) {
	res, err := d.runner.Run(ctx, d.adbPath, d.adbArgs("shell", "-T", cmd)...)
	if err != nil {
		return nil, "", -1, err
	}
	return res.Stdout, string(res.Stderr), res.ExitCode, nil
}

func (d *deviceHandle) push(ctx context.Context, local, remote string) error {
	res, err := d.runner.Run(ctx, d.adbPath, d.adbArgs("push", local, remote)...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return fmt.Errorf("adb push failed: %s", msg)
	}
	return nil
}

func (d *deviceHandle) getprop(ctx context.Context, name string) string {
	out, _ := d.shell(ctx, shellQuote([]string{"getprop", name}), false)
	return strings.TrimSpace(out)
}

func (d *deviceHandle) query(ctx context.Context, uri string, projection []string, where, sortExpr string) ([]map[string]string, error) {
	args := []string{"content", "query", "--uri", uri, "--projection", strings.Join(projection, ":")}
	if where != "" {
		args = append(args, "--where", where)
	}
	if sortExpr != "" {
		args = append(args, "--sort", sortExpr)
	}
	out, err := d.shell(ctx, shellQuote(args), true)
	if err != nil {
		return nil, err
	}
	return parseQueryOutput(out, projection)
}

func (d *deviceHandle) readURI(ctx context.Context, uri string) ([]byte, string, int, error) {
	return d.shellBytes(ctx, shellQuote([]string{"content", "read", "--uri", uri}))
}

func (d *deviceHandle) ensureRemoteDir(ctx context.Context) error {
	if d.remoteReady {
		return nil
	}
	if _, err := d.shell(ctx, shellQuote([]string{"mkdir", "-p", RemoteDir}), true); err != nil {
		return err
	}
	d.remoteReady = true
	return nil
}

func (d *deviceHandle) pushTextLF(ctx context.Context, text, remoteName string) (string, error) {
	if err := d.ensureRemoteDir(ctx); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "msgprune-adb-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	lf := normalizeLF(text)
	local := filepath.Join(tmp, remoteName)
	if err := os.WriteFile(local, []byte(lf), 0o600); err != nil {
		return "", err
	}
	remote := RemoteDir + "/" + remoteName
	if err := d.push(ctx, local, remote); err != nil {
		return "", err
	}
	return remote, nil
}

func (d *deviceHandle) runParallel(ctx context.Context, workerScripts []string, onLine func(string), tag string) ([]string, error) {
	if err := d.ensureRemoteDir(ctx); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "msgprune-adb-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	names := make([]string, 0, len(workerScripts))
	var mainBuf strings.Builder
	for i, body := range workerScripts {
		name := fmt.Sprintf("%s_w%d.sh", tag, i)
		local := filepath.Join(tmp, name)
		if err := os.WriteFile(local, []byte(normalizeLF(body)), 0o600); err != nil {
			return nil, err
		}
		names = append(names, name)
		mainBuf.WriteString("sh " + RemoteDir + "/" + name + " &\n")
	}
	mainBuf.WriteString("wait\n")
	mainName := fmt.Sprintf("%s_main.sh", tag)
	if err := os.WriteFile(filepath.Join(tmp, mainName), []byte(mainBuf.String()), 0o600); err != nil {
		return nil, err
	}

	for _, name := range append(names, mainName) {
		if err := d.push(ctx, filepath.Join(tmp, name), RemoteDir+"/"+name); err != nil {
			return nil, err
		}
	}

	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_, _ = d.shell(cleanCtx, fmt.Sprintf("rm -f %s/%s_*", RemoteDir, tag), false)
	}()

	var stray []string
	streamErr := d.runner.Stream(ctx, func(line string) {
		if strings.HasPrefix(line, "R ") {
			if onLine != nil {
				onLine(line)
			}
			return
		}
		if strings.TrimSpace(line) != "" {
			stray = append(stray, line)
		}
	}, d.adbPath, d.adbArgs("shell", "-T", fmt.Sprintf("sh %s/%s 2>&1", RemoteDir, mainName))...)

	return stray, streamErr
}

func (d *deviceHandle) cleanupRemote() {
	cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_, _ = d.shell(cleanCtx, "rm -rf "+RemoteDir, false)
	d.remoteReady = false
}

// ----- Device Listing & Parsing ------------------------------------------------------------------

func listDevices(ctx context.Context, r Runner, adbPath string) ([]DeviceInfo, error) {
	res, err := r.Run(ctx, adbPath, "devices", "-l")
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stdout))
		}
		return nil, fmt.Errorf("adb devices failed: %s", msg)
	}
	return parseDevicesOutput(string(res.Stdout)), nil
}

func parseDevicesOutput(out string) []DeviceInfo {
	entries := []DeviceInfo{}
	for _, raw := range strings.Split(normalizeLF(out), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		dev := DeviceInfo{
			Serial: fields[0],
			State:  fields[1],
		}
		for _, f := range fields[2:] {
			if strings.HasPrefix(f, "model:") {
				dev.Model = strings.ReplaceAll(strings.TrimPrefix(f, "model:"), "_", " ")
			}
		}
		entries = append(entries, dev)
	}
	return entries
}

const noDeviceHelp = "No phone found over USB. Turn on USB debugging in Developer options, " +
	"plug the phone in with a data cable, unlock the screen, and tap Allow on the USB debugging prompt."

func describeDevices(entries []DeviceInfo) string {
	if len(entries) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		m := e.Model
		if m == "" {
			m = "?"
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", m, e.Serial, e.State))
	}
	return strings.Join(parts, ", ")
}

func stateHelp(e DeviceInfo) string {
	label := e.Model
	if label == "" {
		label = e.Serial
	}
	switch e.State {
	case "unauthorized":
		return fmt.Sprintf("%s is connected but hasn't trusted this computer yet. Unlock the phone and tap \"Allow\" on the \"Allow USB debugging?\" prompt (unplug and replug if you don't see it).", label)
	case "offline":
		return fmt.Sprintf("%s is offline. Unplug and replug the USB cable, then try again.", label)
	default:
		return fmt.Sprintf("%s is in state %q; it needs to be 'device'.", label, e.State)
	}
}

func pickDevice(entries []DeviceInfo, wanted string) (DeviceInfo, error) {
	wanted = strings.TrimSpace(wanted)
	var entry DeviceInfo
	if wanted != "" {
		var exact, byModel []DeviceInfo
		wl := strings.ToLower(wanted)
		for _, e := range entries {
			if e.Serial == wanted {
				exact = append(exact, e)
			}
			if e.Model != "" && strings.Contains(strings.ToLower(e.Model), wl) {
				byModel = append(byModel, e)
			}
		}
		matches := exact
		if len(matches) == 0 {
			matches = byModel
		}
		if len(matches) == 0 {
			return DeviceInfo{}, fmt.Errorf("no connected phone matches %q (connected: %s)", wanted, describeDevices(entries))
		}
		if len(matches) > 1 {
			return DeviceInfo{}, fmt.Errorf("%q matches more than one phone; use the serial instead (%s)", wanted, describeDevices(matches))
		}
		entry = matches[0]
	} else {
		if len(entries) == 0 {
			return DeviceInfo{}, errors.New(noDeviceHelp)
		}
		var ready []DeviceInfo
		for _, e := range entries {
			if e.State == "device" {
				ready = append(ready, e)
			}
		}
		if len(ready) == 0 {
			return entries[0], errors.New(stateHelp(entries[0]))
		}
		if len(ready) > 1 {
			return DeviceInfo{}, fmt.Errorf("more than one phone is connected; pick one by serial (%s)", describeDevices(ready))
		}
		entry = ready[0]
	}
	if entry.State != "device" {
		return entry, errors.New(stateHelp(entry))
	}
	return entry, nil
}

// ----- Content Query & Diskstats Parsers ---------------------------------------------------------

func detectProviderError(out, errText string) string {
	head := out
	if len(head) > 2000 {
		head = head[:2000]
	}
	blob := errText + "\n" + head
	for _, marker := range providerErrorMarkers {
		if strings.Contains(blob, marker) {
			var lines []string
			for _, ln := range strings.Split(normalizeLF(strings.TrimSpace(blob)), "\n") {
				if strings.TrimSpace(ln) != "" {
					lines = append(lines, ln)
					if len(lines) == 6 {
						break
					}
				}
			}
			return strings.Join(lines, "\n")
		}
	}
	return ""
}

// parseQueryOutput parses Android `content query` output for a known ordered projection.
// Values are unescaped, so parsing advances column by column using `, <nextCol>=`.
// Free-text columns should be placed last; multi-line values continue until the next `Row: N `.
func parseQueryOutput(text string, columns []string) ([]map[string]string, error) {
	text = normalizeLF(text)
	text = strings.TrimSuffix(text, "\n")
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed == "No result found." {
		return []map[string]string{}, nil
	}

	var rawRows []string
	for _, line := range strings.Split(text, "\n") {
		if rowPrefixRe.MatchString(line) {
			rawRows = append(rawRows, line)
		} else if len(rawRows) > 0 {
			rawRows[len(rawRows)-1] += "\n" + line
		}
	}

	rows := make([]map[string]string, 0, len(rawRows))
	for _, raw := range rawRows {
		row, err := parseQueryRow(raw, columns)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func parseQueryRow(raw string, columns []string) (map[string]string, error) {
	loc := rowPrefixRe.FindStringIndex(raw)
	if loc == nil {
		return nil, fmt.Errorf("unexpected content query row %q", truncate(raw, 80))
	}
	body := raw[loc[1]:]
	row := make(map[string]string, len(columns))
	pos := 0
	for i, col := range columns {
		prefix := col + "="
		if !strings.HasPrefix(body[pos:], prefix) {
			return nil, fmt.Errorf("unexpected content query output near %q", truncate(body[pos:], 60))
		}
		start := pos + len(prefix)
		var val string
		if i+1 < len(columns) {
			sep := ", " + columns[i+1] + "="
			idx := strings.Index(body[start:], sep)
			if idx < 0 {
				return nil, fmt.Errorf("couldn't find column %q in %q", columns[i+1], truncate(body, 120))
			}
			val = body[start : start+idx]
			pos = start + idx + 2
		} else {
			val = body[start:]
		}
		if val == "NULL" {
			row[col] = ""
		} else {
			row[col] = val
		}
	}
	return row, nil
}

type diskstatsSurvey struct {
	GoogleMessagesBytes int64
	TelephonyStoreBytes int64
	PhoneFreeBytes      int64
	PhoneTotalBytes     int64
}

func parseDiskstats(out string) diskstatsSurvey {
	var res diskstatsSurvey
	lines := strings.Split(normalizeLF(out), "\n")
	var names []string
	var datas []int64
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "Package Names:"):
			_ = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "Package Names:"))), &names)
		case strings.HasPrefix(line, "App Data Sizes:"):
			_ = json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "App Data Sizes:"))), &datas)
		}
	}
	if len(names) > 0 && len(datas) > 0 {
		for i, pkg := range names {
			if i >= len(datas) {
				break
			}
			switch pkg {
			case MessagesPkg:
				res.GoogleMessagesBytes = datas[i]
			case TelephonyPkg:
				res.TelephonyStoreBytes = datas[i]
			}
		}
	}
	if m := dataFreeRe.FindStringSubmatch(out); len(m) == 3 {
		if freeK, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			res.PhoneFreeBytes = freeK * 1024
		}
		if totalK, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			res.PhoneTotalBytes = totalK * 1024
		}
	}
	return res
}

type writeSMSState struct {
	Package string `json:"package,omitempty"`
	UID     string `json:"uid,omitempty"`
	Default string `json:"default,omitempty"`
	Raw     string `json:"raw,omitempty"`
}

func parseWriteSMSMode(out string) writeSMSState {
	st := writeSMSState{Raw: strings.TrimSpace(out)}
	for _, raw := range strings.Split(normalizeLF(out), "\n") {
		line := strings.TrimSpace(raw)
		if m := appopsModeRe.FindStringSubmatch(line); len(m) == 3 {
			if m[1] != "" {
				st.UID = m[2]
			} else {
				st.Package = m[2]
			}
			continue
		}
		if m := appopsDefRe.FindStringSubmatch(line); len(m) == 2 {
			st.Default = m[1]
		}
	}
	return st
}

func (s writeSMSState) displayMode() string {
	if s.Package != "" {
		return s.Package
	}
	if s.UID != "" {
		return s.UID
	}
	if s.Default != "" {
		return s.Default + " (default)"
	}
	return "unknown"
}

// ----- Doctor ------------------------------------------------------------------------------------

// Doctor inspects ADB availability, connected phones, storage usage (`dumpsys diskstats`),
// provider readability, and recommends whether to use Wireless or USB mode.
func Doctor(ctx context.Context, adbPath, device string) (DoctorReport, error) {
	return (&Client{}).Doctor(ctx, adbPath, device)
}

// Doctor runs the USB/ADB phone doctor through this Client.
func (c *Client) Doctor(ctx context.Context, adbPath, device string) (DoctorReport, error) {
	rep := DoctorReport{
		Devices:        []DeviceInfo{},
		Recommendation: "connect",
	}

	resolved, err := c.resolveADB(adbPath)
	if err != nil {
		rep.Error = err.Error()
		rep.Summary = err.Error()
		return rep, nil
	}
	rep.AdbFound = true
	rep.AdbPath = resolved

	entries, err := listDevices(ctx, c.runner(), resolved)
	if err != nil {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		rep.Error = err.Error()
		rep.Summary = err.Error()
		return rep, nil
	}
	rep.Devices = entries

	selected, err := pickDevice(entries, device)
	if err != nil {
		if selected.Serial != "" {
			selCopy := selected
			rep.Selected = &selCopy
		}
		rep.Error = err.Error()
		rep.Summary = err.Error()
		return rep, nil
	}

	dev := &deviceHandle{
		runner:  c.runner(),
		adbPath: resolved,
		serial:  selected.Serial,
		model:   selected.Model,
	}

	if propModel := dev.getprop(ctx, "ro.product.model"); propModel != "" {
		selected.Model = propModel
		dev.model = propModel
	}
	if dev.model == "" {
		dev.model = dev.serial
	}
	selCopy := selected
	rep.Selected = &selCopy
	rep.AndroidVersion = dev.getprop(ctx, "ro.build.version.release")

	if pkgOut, _ := dev.shell(ctx, shellQuote([]string{"dumpsys", "package", MessagesPkg}), false); pkgOut != "" {
		if m := versionNameRe.FindStringSubmatch(pkgOut); len(m) == 2 {
			rep.MessagesVersion = m[1]
		}
	}
	rep.DefaultSMS = readDefaultSMS(ctx, dev)

	if dsOut, _ := dev.shell(ctx, "dumpsys diskstats", false); dsOut != "" {
		survey := parseDiskstats(dsOut)
		rep.GoogleMessagesBytes = survey.GoogleMessagesBytes
		rep.TelephonyStoreBytes = survey.TelephonyStoreBytes
		rep.PhoneFreeBytes = survey.PhoneFreeBytes
		rep.PhoneTotalBytes = survey.PhoneTotalBytes
	}

	if _, err := dev.query(ctx, "content://sms", []string{"_id"}, "_id<0", ""); err == nil {
		rep.CanReadSMS = true
	}
	if _, err := dev.query(ctx, "content://mms", []string{"_id"}, "_id<0", ""); err == nil {
		rep.CanReadMMS = true
	}
	if _, err := dev.query(ctx, "content://mms/part", []string{"_id"}, "_id<0", ""); err == nil {
		if rows, err := dev.query(ctx, "content://mms/part", []string{"_id", "ct"}, "", ""); err == nil {
			var mediaIDs []string
			for _, r := range rows {
				ct := strings.ToLower(r["ct"])
				if strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "video/") {
					mediaIDs = append(mediaIDs, r["_id"])
				}
			}
			rep.MMSPhotoVideoCount = len(mediaIDs)
			if len(mediaIDs) == 0 {
				rep.CanReadParts = true
			} else {
				// Probe up to 5 recent media parts so a single missing backing file
				// doesn't produce a false negative for provider readability.
				for i := len(mediaIDs) - 1; i >= 0 && i >= len(mediaIDs)-5; i-- {
					data, _, rc, rerr := dev.readURI(ctx, "content://mms/part/"+mediaIDs[i])
					if rerr == nil && rc == 0 && len(data) > 0 {
						rep.CanReadParts = true
						break
					}
				}
			}
		}
	}
	if _, err := dev.query(ctx, "content://com.android.contacts/data/phones", []string{"_id"}, "_id<0", ""); err == nil {
		rep.CanReadContacts = true
	}

	if opOut, _ := dev.shell(ctx, shellQuote([]string{"appops", "get", ShellPkg, "WRITE_SMS"}), false); opOut != "" {
		rep.WriteSMSMode = parseWriteSMSMode(opOut).displayMode()
	}

	if ctx.Err() != nil {
		return rep, ctx.Err()
	}

	rep.Recommendation, rep.Summary = recommendMode(rep)
	return rep, nil
}

func readDefaultSMS(ctx context.Context, dev *deviceHandle) string {
	holders, _ := dev.shell(ctx, "cmd role get-role-holders android.app.role.SMS", false)
	holders = strings.TrimSpace(holders)
	if holders == "" || !roleHoldersRe.MatchString(holders) {
		holders, _ = dev.shell(ctx, "settings get secure sms_default_application", false)
		holders = strings.TrimSpace(holders)
	}
	if holders == "" || strings.EqualFold(holders, "null") {
		return ""
	}
	first := strings.TrimSpace(strings.Split(holders, ";")[0])
	if strings.EqualFold(first, "null") {
		return ""
	}
	return first
}

func recommendMode(rep DoctorReport) (string, string) {
	if !rep.CanReadMMS || !rep.CanReadParts {
		if rep.DefaultSMS == "" || rep.DefaultSMS == MessagesPkg {
			return "wireless", "USB couldn't read the MMS attachment store on this phone. Use Wireless Google Messages mode instead."
		}
		return "connect", "USB connected, but this phone blocked reading the MMS attachment store."
	}

	gm := rep.GoogleMessagesBytes
	tel := rep.TelephonyStoreBytes
	if gm > 0 && gm > 2*max(tel, int64(1)) && (rep.DefaultSMS == "" || rep.DefaultSMS == MessagesPkg) {
		return "wireless", fmt.Sprintf(
			"Most messages storage (%s) is inside Google Messages (RCS photos/videos). "+
				"The Android SMS/MMS store is %s (%d MMS photos/videos). "+
				"Use Wireless mode for RCS media, or scan USB to clean MMS attachments.",
			fmtSize(gm), fmtSize(tel), rep.MMSPhotoVideoCount,
		)
	}

	if tel > 0 || rep.MMSPhotoVideoCount > 0 {
		if rep.DefaultSMS != "" && rep.DefaultSMS != MessagesPkg {
			return "usb", fmt.Sprintf(
				"Your default SMS app (%s) stores attachments in Android's SMS/MMS store (%s, %d MMS photos/videos). "+
					"USB mode can prune MMS attachments while keeping all message text.",
				rep.DefaultSMS, fmtSize(tel), rep.MMSPhotoVideoCount,
			)
		}
		return "usb", fmt.Sprintf(
			"Android's SMS/MMS store holds %s (%d MMS photos/videos). "+
				"USB mode can back up and prune MMS attachments while keeping every word of text.",
			fmtSize(tel), rep.MMSPhotoVideoCount,
		)
	}

	if rep.DefaultSMS == MessagesPkg {
		return "wireless", "No MMS photos or videos found in the Android SMS/MMS store. Use Wireless mode to inspect Google Messages RCS media."
	}
	return "usb", "Phone is ready over USB, with no MMS photos or videos currently found."
}

// ----- Scanning ----------------------------------------------------------------------------------

type mmsRecord struct {
	ID       int
	ThreadID int
	DateUnix int64
	MsgBox   int
}

type threadRecord struct {
	ID        int
	Addresses []string
	Label     string
	Group     bool
}

// Scan reads conversations, contacts, MMS messages, and attachment sizes over USB/ADB.
// It caches measured part sizes in `<dataDir>/usb-sizes.json` (`0600`) and saves the scan in
// `<dataDir>/usb-scan.json` (`0600`), cleaning up `/data/local/tmp/msgprune` on exit.
func Scan(ctx context.Context, adbPath, device, dataDir string, onProgress func(done, total int, line string)) (*ScanSummary, error) {
	return (&Client{}).Scan(ctx, adbPath, device, dataDir, onProgress)
}

// Scan runs the USB MMS scanner through this Client.
func (c *Client) Scan(ctx context.Context, adbPath, device, dataDir string, onProgress func(done, total int, line string)) (*ScanSummary, error) {
	resolved, err := c.resolveADB(adbPath)
	if err != nil {
		return nil, err
	}
	entries, err := listDevices(ctx, c.runner(), resolved)
	if err != nil {
		return nil, err
	}
	selected, err := pickDevice(entries, device)
	if err != nil {
		return nil, err
	}
	dev := &deviceHandle{
		runner:  c.runner(),
		adbPath: resolved,
		serial:  selected.Serial,
		model:   selected.Model,
	}
	if propModel := dev.getprop(ctx, "ro.product.model"); propModel != "" {
		selected.Model = propModel
		dev.model = propModel
	}
	if dev.model == "" {
		dev.model = dev.serial
	}
	defer dev.cleanupRemote()

	reportProgress := func(done, total int, line string) {
		if onProgress != nil {
			onProgress(done, total, line)
		}
	}

	reportProgress(0, 0, "Reading conversations…")
	contacts := loadContacts(ctx, dev)
	threads, err := loadThreads(ctx, dev, contacts)
	if err != nil {
		return nil, err
	}

	reportProgress(0, 0, "Reading MMS messages and attachments…")
	mmsMap, parts, err := loadMMSAndParts(ctx, dev)
	if err != nil {
		return nil, err
	}
	smsRows, err := dev.query(ctx, "content://sms", []string{"_id"}, "", "")
	if err != nil {
		return nil, err
	}

	if err := measurePartSizes(ctx, dev, parts, dataDir, defaultWorkers, reportProgress); err != nil {
		return nil, err
	}

	threadNames := make(map[int]string, len(threads))
	threadGroups := make(map[int]bool, len(threads))
	for tid, t := range threads {
		threadNames[tid] = t.Label
		threadGroups[tid] = t.Group
	}

	summary := buildScanSummary(selected, len(smsRows), len(mmsMap), parts, threadNames, threadGroups)
	if dataDir != "" {
		if err := SaveScan(dataDir, summary); err != nil {
			return nil, err
		}
	}
	return summary, nil
}

func loadContacts(ctx context.Context, dev *deviceHandle) map[string]string {
	rows, err := dev.query(ctx, "content://com.android.contacts/data/phones", []string{"data1", "display_name"}, "", "")
	if err != nil {
		return map[string]string{}
	}
	names := make(map[string]string, len(rows))
	for _, r := range rows {
		key := normAddress(r["data1"])
		dn := strings.TrimSpace(r["display_name"])
		if key != "" && dn != "" {
			if _, exists := names[key]; !exists {
				names[key] = dn
			}
		}
	}
	return names
}

func loadThreads(ctx context.Context, dev *deviceHandle, contacts map[string]string) (map[int]threadRecord, error) {
	canonRows, err := dev.query(ctx, "content://mms-sms/canonical-addresses", []string{"_id", "address"}, "", "")
	if err != nil {
		return nil, err
	}
	canon := make(map[int]string, len(canonRows))
	for _, r := range canonRows {
		if id, ok := parseInt(r["_id"]); ok {
			canon[id] = r["address"]
		}
	}
	convRows, err := dev.query(ctx, "content://mms-sms/conversations?simple=true", []string{"_id", "recipient_ids"}, "", "")
	if err != nil {
		return nil, err
	}
	threads := make(map[int]threadRecord, len(convRows))
	for _, r := range convRows {
		tid, ok := parseInt(r["_id"])
		if !ok {
			continue
		}
		var addrs []string
		for _, tok := range strings.Fields(r["recipient_ids"]) {
			if cid, ok := parseInt(tok); ok {
				if addr, exists := canon[cid]; exists {
					addrs = append(addrs, addr)
				}
			}
		}
		threads[tid] = threadRecord{
			ID:        tid,
			Addresses: addrs,
			Label:     makeThreadLabel(addrs, contacts),
			Group:     len(addrs) > 1,
		}
	}
	return threads, nil
}

func loadMMSAndParts(ctx context.Context, dev *deviceHandle) (map[int]mmsRecord, []Part, error) {
	mmsRows, err := dev.query(ctx, "content://mms", []string{"_id", "thread_id", "date", "msg_box"}, "", "_id ASC")
	if err != nil {
		return nil, nil, err
	}
	mmsMap := make(map[int]mmsRecord, len(mmsRows))
	for _, r := range mmsRows {
		mid, ok := parseInt(r["_id"])
		if !ok {
			continue
		}
		tid, _ := parseInt(r["thread_id"])
		box, _ := parseInt(r["msg_box"])
		dateVal, _ := strconv.ParseInt(strings.TrimSpace(r["date"]), 10, 64)
		mmsMap[mid] = mmsRecord{
			ID:       mid,
			ThreadID: tid,
			DateUnix: normalizeMMSDate(dateVal),
			MsgBox:   box,
		}
	}

	partRows, err := dev.query(ctx, "content://mms/part", []string{"_id", "mid", "ct", "cl", "name"}, "", "_id ASC")
	if err != nil {
		return nil, nil, err
	}
	parts := make([]Part, 0, len(partRows))
	for _, r := range partRows {
		pid, ok := parseInt(r["_id"])
		if !ok {
			continue
		}
		mid, ok := parseInt(r["mid"])
		if !ok {
			continue
		}
		m, exists := mmsMap[mid]
		if !exists {
			continue // orphaned part or draft being composed
		}
		ct := r["ct"]
		parts = append(parts, Part{
			ID:       pid,
			MID:      mid,
			ThreadID: m.ThreadID,
			DateUnix: m.DateUnix,
			MsgBox:   m.MsgBox,
			CT:       ct,
			CL:       r["cl"],
			Name:     r["name"],
			Category: Categorize(ct),
		})
	}
	return mmsMap, parts, nil
}

// ----- Size Cache (`usb-sizes.json`) & Parallel Measuring ----------------------------------------

type sizeCacheEntry struct {
	MID  int
	CT   string
	Size int64
}

func sizeCachePath(dataDir string) string {
	return filepath.Join(dataDir, "usb-sizes.json")
}

func loadSizeCache(dataDir string) map[string]sizeCacheEntry {
	out := map[string]sizeCacheEntry{}
	if dataDir == "" {
		return out
	}
	raw, err := os.ReadFile(sizeCachePath(dataDir))
	if err != nil {
		return out
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return out
	}
	for k, elem := range top {
		var tuple []json.RawMessage
		if err := json.Unmarshal(elem, &tuple); err != nil || len(tuple) < 3 {
			continue
		}
		mid, ok1 := parseStrictJSONInt(tuple[0])
		var ct string
		ok2 := json.Unmarshal(tuple[1], &ct) == nil
		size, ok3 := parseStrictJSONInt64(tuple[2])
		if ok1 && ok2 && ok3 && size >= 0 {
			out[k] = sizeCacheEntry{MID: mid, CT: ct, Size: size}
		}
	}
	return out
}

func parseStrictJSONInt(raw json.RawMessage) (int, bool) {
	v, ok := parseStrictJSONInt64(raw)
	if !ok {
		return 0, false
	}
	return int(v), true
}

func parseStrictJSONInt64(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	// Reject booleans, strings, objects, arrays, floats (decimal/exponent).
	if s[0] != '-' && (s[0] < '0' || s[0] > '9') {
		return 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func saveSizeCache(dataDir string, cache map[string]sizeCacheEntry) error {
	if dataDir == "" {
		return nil
	}
	wire := make(map[string][3]any, len(cache))
	for k, e := range cache {
		wire[k] = [3]any{e.MID, e.CT, e.Size}
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	return writeFileAtomic(sizeCachePath(dataDir), data, 0o600)
}

func measurePartSizes(
	ctx context.Context,
	dev *deviceHandle,
	parts []Part,
	dataDir string,
	workers int,
	onProgress func(done, total int, line string),
) error {
	cache := loadSizeCache(dataDir)
	var todoIdx []int
	for i := range parts {
		p := &parts[i]
		if p.effectiveCategory() == "text" || p.isPlaceholder() {
			continue
		}
		if hit, ok := cache[strconv.Itoa(p.ID)]; ok && hit.MID == p.MID && hit.CT == p.CT && hit.Size >= 0 {
			p.Size = hit.Size
		} else {
			todoIdx = append(todoIdx, i)
		}
	}
	if len(todoIdx) == 0 {
		return nil
	}

	byID := make(map[int]*Part, len(todoIdx))
	for _, idx := range todoIdx {
		byID[parts[idx].ID] = &parts[idx]
	}

	if workers < 1 {
		workers = 1
	}
	if workers > len(todoIdx) {
		workers = len(todoIdx)
	}

	scripts := make([]string, 0, workers)
	for w := 0; w < workers; w++ {
		var idBuf strings.Builder
		for j := w; j < len(todoIdx); j += workers {
			idBuf.WriteString(strconv.Itoa(parts[todoIdx[j]].ID))
			idBuf.WriteByte('\n')
		}
		remoteIDs, err := dev.pushTextLF(ctx, idBuf.String(), fmt.Sprintf("sizes_ids_%d.txt", w))
		if err != nil {
			return err
		}
		script := fmt.Sprintf(
			"while read id; do\n"+
				"  n=$(content read --uri content://mms/part/$id 2>/dev/null | wc -c)\n"+
				"  echo \"R $id $n\"\n"+
				"done < %s\n",
			remoteIDs,
		)
		scripts = append(scripts, script)
	}

	total := len(todoIdx)
	measured := 0
	if onProgress != nil {
		onProgress(0, total, fmt.Sprintf("Measuring attachment sizes: 0/%d", total))
	}

	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_, _ = dev.shell(cleanCtx, "rm -f "+RemoteDir+"/sizes_ids_*", false)
		_ = saveSizeCache(dataDir, cache)
	}()

	_, err := dev.runParallel(ctx, scripts, func(line string) {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return
		}
		pid, ok1 := parseInt(fields[1])
		size, ok2 := strconv.ParseInt(fields[2], 10, 64)
		if !ok1 || ok2 != nil || size < 0 {
			return
		}
		p, exists := byID[pid]
		if !exists {
			return
		}
		p.Size = size
		cache[strconv.Itoa(pid)] = sizeCacheEntry{MID: p.MID, CT: p.CT, Size: size}
		measured++
		if onProgress != nil {
			onProgress(measured, total, fmt.Sprintf("Measuring attachment sizes: %d/%d", measured, total))
		}
		if measured%2000 == 0 {
			_ = saveSizeCache(dataDir, cache)
		}
	}, "sizes")
	if err != nil {
		return err
	}
	if err := saveSizeCache(dataDir, cache); err != nil {
		return err
	}
	return nil
}

func buildScanSummary(
	dev DeviceInfo,
	smsCount, mmsCount int,
	parts []Part,
	threadNames map[int]string,
	threadGroups map[int]bool,
) *ScanSummary {
	s := &ScanSummary{
		ScannedAt:    time.Now().UTC(),
		Device:       dev,
		SMSCount:     smsCount,
		MMSCount:     mmsCount,
		ByKind:       []KindRow{},
		ByYear:       []YearRow{},
		Convs:        []ConvRow{},
		Parts:        parts,
		ThreadNames:  threadNames,
		threadGroups: threadGroups,
	}

	kindCounts := map[string]int{}
	kindBytes := map[string]int64{}
	yearCounts := map[int]int{}
	yearBytes := map[int]int64{}
	convCounts := map[int]int{}
	convBytes := map[int]int64{}

	for _, p := range parts {
		if !isPrunablePart(p) {
			continue
		}
		cat := p.effectiveCategory()
		s.AttachmentCount++
		s.TotalBytes += p.Size
		kindCounts[cat]++
		kindBytes[cat] += p.Size

		year := 0
		if p.DateUnix > 0 {
			year = time.Unix(p.DateUnix, 0).Year()
		}
		yearCounts[year]++
		yearBytes[year] += p.Size

		convCounts[p.ThreadID]++
		convBytes[p.ThreadID] += p.Size
	}

	s.ByKind = buildKindRows(kindCounts, kindBytes)
	s.ByYear = buildYearRows(yearCounts, yearBytes)
	s.Convs = buildConvRows(convCounts, convBytes, threadNames, threadGroups)
	return s
}

type persistedScan struct {
	Summary      ScanSummary    `json:"summary"`
	Parts        []Part         `json:"parts"`
	ThreadNames  map[int]string `json:"threadNames,omitempty"`
	ThreadGroups map[int]bool   `json:"threadGroups,omitempty"`
}

// SaveScan writes the full scan summary (including Parts and ThreadNames) atomically to `<dataDir>/usb-scan.json` (`0600`).
func SaveScan(dataDir string, inv *ScanSummary) error {
	if dataDir == "" || inv == nil {
		return nil
	}
	p := persistedScan{
		Summary:      *inv,
		Parts:        inv.Parts,
		ThreadNames:  inv.ThreadNames,
		ThreadGroups: inv.threadGroups,
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dataDir, "usb-scan.json"), data, 0o600)
}

// LoadScan reads `<dataDir>/usb-scan.json` written by Scan.
func LoadScan(dataDir string) (*ScanSummary, error) {
	if dataDir == "" {
		return nil, os.ErrNotExist
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "usb-scan.json"))
	if err != nil {
		return nil, err
	}
	var p persistedScan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	s := p.Summary
	if s.ByKind == nil {
		s.ByKind = []KindRow{}
	}
	if s.ByYear == nil {
		s.ByYear = []YearRow{}
	}
	if s.Convs == nil {
		s.Convs = []ConvRow{}
	}
	s.Parts = p.Parts
	s.ThreadNames = p.ThreadNames
	if s.ThreadNames == nil {
		s.ThreadNames = map[int]string{}
	}
	s.threadGroups = p.ThreadGroups
	if s.threadGroups == nil {
		s.threadGroups = map[int]bool{}
		for _, c := range s.Convs {
			s.threadGroups[c.ThreadID] = c.Group
		}
	}
	return &s, nil
}

// ----- Selection & Preview -----------------------------------------------------------------------

func isPrunableBox(box int) bool {
	return box == MsgBoxInbox || box == MsgBoxSent
}

// isPrunablePart enforces Safety Invariants #1 and #2:
// only inbox/sent messages (MsgBox 1 or 2), never text/plain, application/smil,
// any text category, or msgprune_ph_* placeholder parts.
func isPrunablePart(p Part) bool {
	if !isPrunableBox(p.MsgBox) {
		return false
	}
	if p.isPlaceholder() {
		return false
	}
	ct := baseContentType(p.CT)
	if ct == "text/plain" || ct == "application/smil" {
		return false
	}
	return p.effectiveCategory() != "text"
}

func selectParts(inv *ScanSummary, f Filters) []Part {
	if inv == nil || len(inv.Parts) == 0 {
		return nil
	}
	ordered := make([]Part, len(inv.Parts))
	copy(ordered, inv.Parts)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].DateUnix != ordered[j].DateUnix {
			return ordered[i].DateUnix < ordered[j].DateUnix
		}
		if ordered[i].MID != ordered[j].MID {
			return ordered[i].MID < ordered[j].MID
		}
		return ordered[i].ID < ordered[j].ID
	})

	var matched []Part
	for _, p := range ordered {
		if !isPrunablePart(p) {
			continue
		}
		cat := p.effectiveCategory()
		if f.Types != nil {
			if !f.Types[cat] {
				continue
			}
		}
		if p.Size <= 0 || (f.MinSize > 0 && p.Size < f.MinSize) {
			continue
		}
		if !f.Before.IsZero() {
			if p.DateUnix <= 0 || !time.Unix(p.DateUnix, 0).Before(f.Before) {
				continue
			}
		}
		if len(f.OnlyThreads) > 0 && !f.OnlyThreads[p.ThreadID] {
			continue
		}
		if len(f.SkipThreads) > 0 && f.SkipThreads[p.ThreadID] {
			continue
		}
		matched = append(matched, p)
	}

	return limitWholeMessages(matched, f.Limit)
}

type messageGroup struct {
	MID   int
	Parts []Part
}

func groupByMessage(parts []Part) []messageGroup {
	if len(parts) == 0 {
		return nil
	}
	idxByMID := make(map[int]int)
	groups := make([]messageGroup, 0)
	for _, p := range parts {
		if idx, ok := idxByMID[p.MID]; ok {
			groups[idx].Parts = append(groups[idx].Parts, p)
		} else {
			idxByMID[p.MID] = len(groups)
			groups = append(groups, messageGroup{MID: p.MID, Parts: []Part{p}})
		}
	}
	return groups
}

func limitWholeMessages(parts []Part, limit int) []Part {
	if limit <= 0 || len(parts) == 0 {
		return parts
	}
	groups := groupByMessage(parts)
	out := make([]Part, 0, min(len(parts), limit+4))
	for _, g := range groups {
		if len(out) >= limit {
			break
		}
		out = append(out, g.Parts...)
	}
	return out
}

// Preview computes what a prune with Filters f would remove, without touching the phone.
func Preview(inv *ScanSummary, f Filters) PreviewSummary {
	prev := PreviewSummary{
		ByKind: []KindRow{},
		Convs:  []ConvRow{},
	}
	targets := selectParts(inv, f)
	if len(targets) == 0 {
		return prev
	}

	kindCounts := map[string]int{}
	kindBytes := map[string]int64{}
	convCounts := map[int]int{}
	convBytes := map[int]int64{}
	mids := map[int]struct{}{}

	for _, p := range targets {
		cat := p.effectiveCategory()
		prev.Count++
		prev.Bytes += p.Size
		mids[p.MID] = struct{}{}
		kindCounts[cat]++
		kindBytes[cat] += p.Size
		convCounts[p.ThreadID]++
		convBytes[p.ThreadID] += p.Size
	}
	prev.Messages = len(mids)

	names := inv.ThreadNames
	groups := inv.threadGroups
	if groups == nil {
		groups = map[int]bool{}
		for _, c := range inv.Convs {
			groups[c.ThreadID] = c.Group
		}
	}
	if names == nil {
		names = map[int]string{}
		for _, c := range inv.Convs {
			names[c.ThreadID] = c.Name
		}
	}

	prev.ByKind = buildKindRows(kindCounts, kindBytes)
	prev.Convs = buildConvRows(convCounts, convBytes, names, groups)
	return prev
}

// ----- Prune (Backup-Before-Delete, WRITE_SMS Guard, Canary, Journal) ----------------------------

// Prune removes matched MMS attachments over USB/ADB while enforcing all safety invariants:
// inbox/sent only, never text/SMIL/placeholders, single-row delete URIs only, SHA-256 verified
// backup before delete (with >=5 GB free space check), temporary WRITE_SMS app-op restored on
// exit/cancel (with --uid escalation if needed), first-message canary verification, and JSONL journal.
func Prune(ctx context.Context, adbPath, device, dataDir string, inv *ScanSummary, f Filters, opts PruneOpts) (PruneResult, error) {
	return (&Client{}).Prune(ctx, adbPath, device, dataDir, inv, f, opts)
}

// Prune runs the USB MMS pruner through this Client.
func (c *Client) Prune(ctx context.Context, adbPath, device, dataDir string, inv *ScanSummary, f Filters, opts PruneOpts) (PruneResult, error) {
	var res PruneResult
	if inv == nil && dataDir != "" {
		if loaded, err := LoadScan(dataDir); err == nil {
			inv = loaded
		}
	}
	targets := selectParts(inv, f)
	if len(targets) == 0 {
		return res, nil
	}

	if strings.TrimSpace(device) == "" && inv != nil && inv.Device.Serial != "" {
		device = inv.Device.Serial
	}

	resolved, err := c.resolveADB(adbPath)
	if err != nil {
		return res, err
	}
	entries, err := listDevices(ctx, c.runner(), resolved)
	if err != nil {
		return res, err
	}
	selected, err := pickDevice(entries, device)
	if err != nil {
		return res, err
	}
	dev := &deviceHandle{
		runner:  c.runner(),
		adbPath: resolved,
		serial:  selected.Serial,
		model:   selected.Model,
	}
	if dev.model == "" {
		dev.model = dev.serial
	}
	defer dev.cleanupRemote()

	var journal *pruneJournal
	if dataDir != "" {
		stamp := time.Now().Format("20060102-150405")
		jpath := filepath.Join(dataDir, "journals", stamp+"-usb-prune.jsonl")
		journal, err = openJournal(jpath)
		if err != nil {
			return res, fmt.Errorf("cannot open journal in %s: %w", dataDir, err)
		}
		res.Journal = jpath
	}

	var deletedParts []Part
	var failedParts []Part
	backupFailedCount := 0

	defer func() {
		if journal != nil {
			journal.write("run_end", map[string]any{
				"deleted":       len(deletedParts),
				"bytes":         sumPartBytes(deletedParts),
				"failed":        len(failedParts),
				"saved":         res.Saved,
				"backup_failed": backupFailedCount,
			})
			_ = journal.close()
		}
	}()

	backupDir := strings.TrimSpace(opts.BackupDir)
	if opts.Backup && backupDir == "" {
		if dataDir == "" {
			return res, errors.New("backup directory is required when backup is enabled")
		}
		backupDir = filepath.Join(dataDir, "usb-backups", strings.ReplaceAll(safeName(dev.model+"-"+dev.serial, 80), " ", "-"))
	}

	if journal != nil {
		var bdir any
		if opts.Backup {
			bdir = backupDir
		}
		journal.write("run_start", map[string]any{
			"device":      selected,
			"limit":       f.Limit,
			"placeholder": opts.Placeholder,
			"backup_dir":  bdir,
			"candidates":  len(targets),
			"bytes":       sumPartBytes(targets),
		})
	}

	// Step 1: SHA-256 verified backup before deleting anything.
	if opts.Backup {
		store, err := openBackupStore(backupDir)
		if err != nil {
			if journal != nil {
				journal.write("aborted", map[string]any{"error": err.Error(), "deleted": 0})
			}
			return res, err
		}
		res.BackupDir = backupDir

		okIDs, bFailed, err := c.backupAll(ctx, dev, inv, targets, store, defaultDownloadWorkers, journal, opts.OnProgress)
		if err != nil {
			if journal != nil {
				journal.write("aborted", map[string]any{"error": err.Error(), "deleted": 0})
			}
			return res, err
		}
		res.Saved = len(okIDs)
		backupFailedCount = len(bFailed)
		res.Failed += backupFailedCount

		// Safety invariant #4: NEVER delete any part whose backup failed.
		kept := make([]Part, 0, len(okIDs))
		for _, p := range targets {
			if okIDs[p.ID] {
				kept = append(kept, p)
			}
		}
		targets = kept
		if journal != nil {
			journal.sync()
		}
		if len(targets) == 0 {
			if backupFailedCount > 0 {
				return res, fmt.Errorf("%d attachment(s) couldn't be backed up; nothing was deleted from the phone", backupFailedCount)
			}
			return res, nil
		}
	}

	groups := groupByMessage(targets)
	if len(groups) == 0 {
		return res, nil
	}

	// Step 2: Enable WRITE_SMS app-op with guaranteed defer restoration (even on cancel/error).
	access, err := acquireWriteAccess(ctx, dev, journal)
	if err != nil {
		if journal != nil {
			journal.write("aborted", map[string]any{"error": err.Error(), "deleted": 0})
		}
		return res, err
	}
	defer access.restore()

	totalTargets := len(targets)
	reportPrune := func(line string) {
		if opts.OnProgress != nil {
			opts.OnProgress(len(deletedParts)+len(failedParts), totalTargets, line)
		}
	}

	// Step 3: Canary — process ONLY the first message alone and read back to verify it worked.
	reportPrune("Testing change on first message…")
	dCanary, fCanary, err := processBatch(ctx, dev, groups[:1], opts.Placeholder, 1, journal, true)
	if err != nil {
		if journal != nil {
			journal.write("aborted", map[string]any{"error": err.Error(), "deleted": len(deletedParts)})
		}
		updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
		return res, err
	}
	deletedParts = append(deletedParts, dCanary...)
	if len(fCanary) > 0 {
		if err := access.escalate(ctx); err != nil {
			failedParts = append(failedParts, fCanary...)
			updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
			if journal != nil {
				journal.write("aborted", map[string]any{"error": err.Error(), "deleted": len(deletedParts)})
			}
			return res, err
		}
		dCanary2, fCanary2, err := processBatch(ctx, dev, groups[:1], opts.Placeholder, 1, journal, true)
		if err != nil {
			if journal != nil {
				journal.write("aborted", map[string]any{"error": err.Error(), "deleted": len(deletedParts)})
			}
			updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
			return res, err
		}
		deletedParts = append(deletedParts, dCanary2...)
		fCanary = fCanary2
	}
	if len(fCanary) > 0 {
		failedParts = append(failedParts, fCanary...)
		updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
		msg := "the phone didn't accept the change on the first message, so msgprune stopped there. " +
			"Android ignores writes to the SMS/MMS store unless WRITE_SMS is honoured"
		if opts.Placeholder {
			msg += " (if only the placeholder note failed, retry without placeholder notes)"
		}
		if journal != nil {
			journal.write("aborted", map[string]any{"error": msg, "deleted": len(deletedParts)})
		}
		return res, errors.New(msg)
	}
	reportPrune(fmt.Sprintf("Pruned %d/%d attachments", len(deletedParts), totalTargets))

	// Step 4: Remaining messages in batches.
	for start := 1; start < len(groups); start += batchMessagesSize {
		if err := ctx.Err(); err != nil {
			if journal != nil {
				journal.write("interrupted", map[string]any{"deleted": len(deletedParts)})
			}
			updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
			return res, err
		}
		end := min(start+batchMessagesSize, len(groups))
		dBatch, fBatch, err := processBatch(ctx, dev, groups[start:end], opts.Placeholder, defaultWorkers, journal, false)
		deletedParts = append(deletedParts, dBatch...)
		failedParts = append(failedParts, fBatch...)
		updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
		if err != nil {
			if journal != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() != nil {
					journal.write("interrupted", map[string]any{"deleted": len(deletedParts)})
				} else {
					journal.write("aborted", map[string]any{"error": err.Error(), "deleted": len(deletedParts)})
				}
			}
			return res, err
		}
		reportPrune(fmt.Sprintf("Pruned %d/%d attachments", len(deletedParts), totalTargets))
		if len(fBatch) > 0 && len(dBatch) == 0 {
			msg := "the phone stopped accepting changes; stopping early"
			if journal != nil {
				journal.write("aborted", map[string]any{"error": msg, "deleted": len(deletedParts)})
			}
			return res, errors.New(msg)
		}
	}

	updatePruneResult(&res, deletedParts, failedParts, backupFailedCount)
	return res, nil
}

func updatePruneResult(res *PruneResult, deleted, failed []Part, backupFailed int) {
	mids := make(map[int]struct{}, len(deleted))
	var bytesDeleted int64
	for _, p := range deleted {
		mids[p.MID] = struct{}{}
		bytesDeleted += p.Size
	}
	res.Deleted = len(deleted)
	res.Messages = len(mids)
	res.Bytes = bytesDeleted
	res.Failed = len(failed) + backupFailed
}

// ----- WRITE_SMS App-Op Guard --------------------------------------------------------------------

type writeAccess struct {
	dev          *deviceHandle
	journal      *pruneJournal
	before       writeSMSState
	uidEscalated bool
}

func acquireWriteAccess(ctx context.Context, dev *deviceHandle, journal *pruneJournal) (*writeAccess, error) {
	out, _ := dev.shell(ctx, shellQuote([]string{"appops", "get", ShellPkg, "WRITE_SMS"}), false)
	before := parseWriteSMSMode(out)
	if journal != nil {
		journal.write("appops_before", map[string]any{"state": before})
	}
	wa := &writeAccess{dev: dev, journal: journal, before: before}
	if err := wa.set(ctx, "allow", false); err != nil {
		return nil, err
	}
	return wa, nil
}

func (w *writeAccess) set(ctx context.Context, mode string, uid bool) error {
	args := []string{"appops", "set"}
	if uid {
		args = append(args, "--uid")
	}
	args = append(args, ShellPkg, "WRITE_SMS", mode)
	_, err := w.dev.shell(ctx, shellQuote(args), true)
	return err
}

func (w *writeAccess) escalate(ctx context.Context) error {
	if w.uidEscalated {
		return nil
	}
	if err := w.set(ctx, "allow", true); err != nil {
		return err
	}
	w.uidEscalated = true
	return nil
}

func (w *writeAccess) restore() {
	restoreCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	fallback := w.before.Default
	if fallback == "" {
		fallback = "ignore"
	}
	pkgMode := w.before.Package
	if pkgMode == "" {
		pkgMode = fallback
	}
	_ = w.set(restoreCtx, pkgMode, false)
	if w.uidEscalated {
		uidMode := w.before.UID
		if uidMode == "" {
			uidMode = fallback
		}
		_ = w.set(restoreCtx, uidMode, true)
	}
	if w.journal != nil {
		if out, err := w.dev.shell(restoreCtx, shellQuote([]string{"appops", "get", ShellPkg, "WRITE_SMS"}), false); err == nil {
			w.journal.write("appops_after", map[string]any{"state": parseWriteSMSMode(out)})
		}
	}
}

// ----- SHA-256 Backup Store ----------------------------------------------------------------------

type backupStore struct {
	root      string
	indexPath string
	mu        sync.Mutex
	known     map[int]map[string]string
}

func openBackupStore(root string) (*backupStore, error) {
	if st, err := os.Stat(root); err == nil && !st.IsDir() {
		return nil, fmt.Errorf("cannot prepare backup folder %s: path is a file, not a directory", root)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("cannot prepare backup folder %s: %w", root, err)
	}
	s := &backupStore{
		root:      root,
		indexPath: filepath.Join(root, "index.csv"),
		known:     map[int]map[string]string{},
	}
	raw, err := os.ReadFile(s.indexPath)
	if err == nil {
		if bytes.IndexByte(raw, 0) >= 0 {
			return nil, fmt.Errorf("cannot prepare backup folder %s: corrupt index.csv (contains NUL byte)", root)
		}
		cr := csv.NewReader(bytes.NewReader(raw))
		cr.FieldsPerRecord = -1
		records, cerr := cr.ReadAll()
		if cerr != nil {
			return nil, fmt.Errorf("cannot prepare backup folder %s: %w", root, cerr)
		}
		if len(records) > 0 {
			header := records[0]
			for _, rec := range records[1:] {
				row := make(map[string]string, len(header))
				for i, col := range header {
					if i < len(rec) {
						row[col] = rec[i]
					}
				}
				if pid, ok := parseInt(row["part_id"]); ok {
					s.known[pid] = row
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot prepare backup folder %s: %w", root, err)
	}
	return s, nil
}

func (s *backupStore) hasGoodCopy(p Part) bool {
	s.mu.Lock()
	row, ok := s.known[p.ID]
	s.mu.Unlock()
	if !ok {
		return false
	}
	sz, err := strconv.ParseInt(strings.TrimSpace(row["size"]), 10, 64)
	if err != nil || sz != p.Size {
		return false
	}
	rel := strings.TrimSpace(row["file"])
	if rel == "" {
		return false
	}
	full := filepath.Join(s.root, filepath.FromSlash(rel))
	info, err := os.Stat(full)
	return err == nil && !info.IsDir() && info.Size() == p.Size
}

func (s *backupStore) record(row map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, statErr := os.Stat(s.indexPath)
	isNew := errors.Is(statErr, os.ErrNotExist)

	fh, err := os.OpenFile(s.indexPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := csv.NewWriter(fh)
	if isNew {
		if err := w.Write(indexFields); err != nil {
			_ = fh.Close()
			return err
		}
	}
	rec := make([]string, len(indexFields))
	for i, col := range indexFields {
		rec[i] = row[col]
	}
	if err := w.Write(rec); err != nil {
		_ = fh.Close()
		return err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	if pid, ok := parseInt(row["part_id"]); ok {
		s.known[pid] = row
	}
	return nil
}

func extForPart(p Part) string {
	for _, cand := range []string{p.Name, p.CL} {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if m := extSuffixRe.FindStringSubmatch(cand); len(m) == 2 {
			return "." + strings.ToLower(m[1])
		}
	}
	ct := baseContentType(p.CT)
	if ext, ok := mimeExts[ct]; ok {
		return ext
	}
	if exts, err := mime.ExtensionsByType(ct); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ".bin"
}

func backupRelPath(inv *ScanSummary, p Part) string {
	name := threadLabelFor(inv, p.ThreadID)
	folder := safeName(fmt.Sprintf("%s [%d]", name, p.ThreadID), 90)
	stamp := "unknown-date"
	if p.DateUnix > 0 {
		stamp = time.Unix(p.DateUnix, 0).Format("2006-01-02_15-04-05")
	}
	file := fmt.Sprintf("%s_%s_p%d%s", stamp, p.direction(), p.ID, extForPart(p))
	return filepath.ToSlash(filepath.Join("attachments", folder, file))
}

type backupOutcome struct {
	part Part
	row  map[string]string
	err  string
}

func fetchOneBackup(ctx context.Context, dev *deviceHandle, inv *ScanSummary, store *backupStore, p Part) backupOutcome {
	data, errText, rc, err := dev.readURI(ctx, fmt.Sprintf("content://mms/part/%d", p.ID))
	if err != nil {
		return backupOutcome{part: p, err: err.Error()}
	}
	if rc != 0 || int64(len(data)) != p.Size {
		return backupOutcome{
			part: p,
			err:  fmt.Sprintf("expected %d bytes, got %d (exit %d) %s", p.Size, len(data), rc, truncate(strings.TrimSpace(errText), 200)),
		}
	}

	rel := backupRelPath(inv, p)
	fullPath := filepath.Join(store.root, filepath.FromSlash(rel))
	tmpPath := fullPath + ".partial"

	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		return backupOutcome{part: p, err: err.Error()}
	}
	fh, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return backupOutcome{part: p, err: err.Error()}
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmpPath)
		return backupOutcome{part: p, err: err.Error()}
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmpPath)
		return backupOutcome{part: p, err: err.Error()}
	}
	if err := fh.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return backupOutcome{part: p, err: err.Error()}
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		_ = os.Remove(tmpPath)
		return backupOutcome{part: p, err: err.Error()}
	}

	var dateStr string
	if p.DateUnix > 0 {
		when := time.Unix(p.DateUnix, 0)
		_ = os.Chtimes(fullPath, when, when)
		dateStr = when.Format("2006-01-02 15:04:05")
	}
	sum := sha256.Sum256(data)
	row := map[string]string{
		"part_id":      strconv.Itoa(p.ID),
		"message_id":   strconv.Itoa(p.MID),
		"conversation": threadLabelFor(inv, p.ThreadID),
		"date":         dateStr,
		"direction":    p.direction(),
		"type":         p.CT,
		"size":         strconv.FormatInt(p.Size, 10),
		"sha256":       hex.EncodeToString(sum[:]),
		"file":         rel,
	}
	return backupOutcome{part: p, row: row}
}

func (c *Client) backupAll(
	ctx context.Context,
	dev *deviceHandle,
	inv *ScanSummary,
	parts []Part,
	store *backupStore,
	workers int,
	journal *pruneJournal,
	onProgress func(done, total int, line string),
) (map[int]bool, []Part, error) {
	ok := make(map[int]bool, len(parts))
	var todo []Part
	var need uint64
	for _, p := range parts {
		if store.hasGoodCopy(p) {
			ok[p.ID] = true
		} else {
			todo = append(todo, p)
			if p.Size > 0 {
				need += uint64(p.Size)
			}
		}
	}

	// Enforce >=5 GB free space after backup; skip gracefully if unsupported on this OS.
	free, err := c.freeSpace(store.root)
	if err != nil {
		if !errors.Is(err, errors.ErrUnsupported) {
			return nil, nil, fmt.Errorf("cannot check free space for backup folder %s: %w", store.root, err)
		}
	} else {
		if free < need || free-need < minFreeAfterBackup {
			return nil, nil, fmt.Errorf(
				"not enough free space for backups: need %s, %s free, and msgprune keeps %s spare",
				fmtSize(int64(need)), fmtSize(int64(free)), fmtSize(minFreeAfterBackup),
			)
		}
	}

	if len(todo) == 0 {
		return ok, nil, nil
	}

	if workers < 1 {
		workers = 1
	}
	if workers > len(todo) {
		workers = len(todo)
	}

	jobs := make(chan Part, len(todo))
	results := make(chan backupOutcome, len(todo))
	for _, p := range todo {
		jobs <- p
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				if ctx.Err() != nil {
					results <- backupOutcome{part: p, err: ctx.Err().Error()}
					continue
				}
				results <- fetchOneBackup(ctx, dev, inv, store, p)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var failed []Part
	done := 0
	total := len(todo)
	for out := range results {
		done++
		if out.row != nil {
			if err := store.record(out.row); err != nil {
				failed = append(failed, out.part)
				if journal != nil {
					journal.write("backup_failed", map[string]any{
						"part": out.part.ID, "mid": out.part.MID, "error": err.Error(),
					})
				}
			} else {
				ok[out.part.ID] = true
				if journal != nil {
					journal.write("backed_up", map[string]any{
						"part":   out.part.ID,
						"mid":    out.part.MID,
						"size":   out.part.Size,
						"sha256": out.row["sha256"],
						"file":   out.row["file"],
					})
				}
			}
		} else {
			failed = append(failed, out.part)
			if journal != nil {
				journal.write("backup_failed", map[string]any{
					"part": out.part.ID, "mid": out.part.MID, "error": out.err,
				})
			}
		}
		if onProgress != nil {
			onProgress(done, total, fmt.Sprintf("Backing up attachments: %d/%d", done, total))
		}
	}
	if ctx.Err() != nil {
		return ok, failed, ctx.Err()
	}
	return ok, failed, nil
}

// ----- Batch Deletion & Placeholder Insertion ----------------------------------------------------

func placeholderCoverage(rows []map[string]string) map[int]map[int]bool {
	cov := map[int]map[int]bool{}
	for _, r := range rows {
		m := placeholderRe.FindStringSubmatch(r["cl"])
		if len(m) != 3 {
			continue
		}
		mid, ok := parseInt(m[1])
		if !ok {
			continue
		}
		if cov[mid] == nil {
			cov[mid] = map[int]bool{}
		}
		for _, tok := range strings.Split(m[2], "-") {
			if pid, ok := parseInt(tok); ok {
				cov[mid][pid] = true
			}
		}
	}
	return cov
}

func isCovered(parts []Part, cov map[int]bool) bool {
	if len(cov) == 0 {
		return false
	}
	for _, p := range parts {
		if !cov[p.ID] {
			return false
		}
	}
	return true
}

func queryPartsOfMessages(ctx context.Context, dev *deviceHandle, mids []int) ([]map[string]string, error) {
	unique := uniqueSortedInts(mids)
	var rows []map[string]string
	for i := 0; i < len(unique); i += verifyChunkSize {
		chunk := unique[i:min(i+verifyChunkSize, len(unique))]
		r, err := dev.query(ctx, "content://mms/part", []string{"_id", "mid", "cl"},
			"mid IN ("+joinInts(chunk, ",")+")", "")
		if err != nil {
			return nil, err
		}
		rows = append(rows, r...)
	}
	return rows, nil
}

func queryStillPresent(ctx context.Context, dev *deviceHandle, partIDs []int) (map[int]bool, error) {
	unique := uniqueSortedInts(partIDs)
	wanted := make(map[int]bool, len(unique))
	for _, id := range unique {
		wanted[id] = true
	}
	present := map[int]bool{}
	for i := 0; i < len(unique); i += verifyChunkSize {
		chunk := unique[i:min(i+verifyChunkSize, len(unique))]
		rows, err := dev.query(ctx, "content://mms/part", []string{"_id"},
			"_id IN ("+joinInts(chunk, ",")+")", "")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if id, ok := parseInt(r["_id"]); ok && wanted[id] {
				present[id] = true
			}
		}
	}
	return present, nil
}

func placeholderText(parts []Part) string {
	counts := map[string]int{}
	var total int64
	for _, p := range parts {
		cat := p.effectiveCategory()
		counts[cat]++
		total += p.Size
	}
	var desc string
	if len(parts) == 1 {
		noun := categoryNouns[parts[0].effectiveCategory()][0]
		if noun == "" {
			noun = "file"
		}
		desc = strings.ToUpper(noun[:1]) + noun[1:]
	} else {
		var bits []string
		for _, cat := range mediaCategories {
			n := counts[cat]
			if n == 0 {
				continue
			}
			noun := categoryNouns[cat][1]
			if n == 1 {
				noun = categoryNouns[cat][0]
			}
			bits = append(bits, fmt.Sprintf("%d %s", n, noun))
		}
		switch len(bits) {
		case 0:
			desc = "Attachment"
		case 1:
			desc = bits[0]
		default:
			desc = strings.Join(bits[:len(bits)-1], ", ") + " and " + bits[len(bits)-1]
		}
	}
	return fmt.Sprintf("[%s removed to save space - %s]", desc, fmtSize(total))
}

func buildInsertLine(mid int, parts []Part) string {
	ids := make([]int, len(parts))
	for i, p := range parts {
		ids[i] = p.ID
	}
	sort.Ints(ids)
	args := []string{
		"content", "insert",
		"--uri", fmt.Sprintf("content://mms/%d/part", mid),
		"--bind", "ct:s:text/plain",
		"--bind", "chset:i:106",
		"--bind", "seq:i:0",
		"--bind", fmt.Sprintf("cid:s:<msgprune_%d_%d>", mid, ids[0]),
		"--bind", fmt.Sprintf("cl:s:%s%d_%s.txt", PlaceholderPrefix, mid, joinInts(ids, "-")),
		"--bind", "text:s:" + placeholderText(parts),
	}
	return shellQuote(args) + fmt.Sprintf("; echo \"R ins %d $?\"", mid)
}

// buildDeleteLine builds a single-row delete URI ONLY (Safety Invariant #3).
func buildDeleteLine(p Part) (string, error) {
	if !isPrunablePart(p) {
		return "", fmt.Errorf("refusing to delete protected part %d (box=%d ct=%q cl=%q)", p.ID, p.MsgBox, p.CT, p.CL)
	}
	args := []string{"content", "delete", "--uri", fmt.Sprintf("content://mms/part/%d", p.ID)}
	return shellQuote(args) + fmt.Sprintf("; echo \"R del %d $?\"", p.ID), nil
}

func runShellLines(ctx context.Context, dev *deviceHandle, lines []string, workers int, tag string, journal *pruneJournal) error {
	if len(lines) == 0 {
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(lines) {
		workers = len(lines)
	}
	scripts := make([]string, workers)
	var builders []strings.Builder
	builders = make([]strings.Builder, workers)
	for i, line := range lines {
		b := &builders[i%workers]
		b.WriteString(line)
		b.WriteByte('\n')
	}
	for i := range builders {
		scripts[i] = builders[i].String()
	}
	stray, err := dev.runParallel(ctx, scripts, nil, tag)
	if len(stray) > 0 && journal != nil {
		limit := min(len(stray), 50)
		journal.write("phone_output", map[string]any{"tag": tag, "lines": stray[:limit]})
	}
	return err
}

func processBatch(
	ctx context.Context,
	dev *deviceHandle,
	batch []messageGroup,
	withPlaceholder bool,
	workers int,
	journal *pruneJournal,
	sequential bool,
) ([]Part, []Part, error) {
	if sequential {
		workers = 1
	}
	mids := make([]int, len(batch))
	for i, g := range batch {
		mids[i] = g.MID
	}
	rows, err := queryPartsOfMessages(ctx, dev, mids)
	if err != nil {
		return nil, nil, err
	}
	present := make(map[int]bool, len(rows))
	for _, r := range rows {
		if id, ok := parseInt(r["_id"]); ok {
			present[id] = true
		}
	}
	cov := placeholderCoverage(rows)

	// Drop parts already gone (e.g. from an earlier interrupted run).
	active := make([]messageGroup, 0, len(batch))
	for _, g := range batch {
		var live []Part
		for _, p := range g.Parts {
			if present[p.ID] && isPrunablePart(p) {
				live = append(live, p)
			}
		}
		if len(live) > 0 {
			active = append(active, messageGroup{MID: g.MID, Parts: live})
		}
	}

	var blocked []messageGroup
	if withPlaceholder {
		var need []messageGroup
		for _, g := range active {
			if !isCovered(g.Parts, cov[g.MID]) {
				need = append(need, g)
			}
		}
		for attempt := 0; attempt < 2 && len(need) > 0; attempt++ {
			lines := make([]string, len(need))
			needMIDs := make([]int, len(need))
			for i, g := range need {
				lines[i] = buildInsertLine(g.MID, g.Parts)
				needMIDs[i] = g.MID
			}
			w := workers
			if attempt > 0 {
				w = 1
			}
			if err := runShellLines(ctx, dev, lines, w, "ins", journal); err != nil {
				return nil, nil, err
			}
			checkRows, err := queryPartsOfMessages(ctx, dev, needMIDs)
			if err != nil {
				return nil, nil, err
			}
			cov = placeholderCoverage(checkRows)
			var stillNeed []messageGroup
			for _, g := range need {
				if isCovered(g.Parts, cov[g.MID]) {
					if journal != nil {
						ids := make([]int, len(g.Parts))
						for i, p := range g.Parts {
							ids[i] = p.ID
						}
						sort.Ints(ids)
						journal.write("placeholder", map[string]any{
							"mid": g.MID, "covers": ids, "text": placeholderText(g.Parts),
						})
					}
				} else {
					stillNeed = append(stillNeed, g)
				}
			}
			need = stillNeed
			if sequential {
				break
			}
		}
		blocked = need
		if journal != nil {
			for _, g := range blocked {
				ids := make([]int, len(g.Parts))
				for i, p := range g.Parts {
					ids[i] = p.ID
				}
				sort.Ints(ids)
				journal.write("placeholder_failed", map[string]any{"mid": g.MID, "parts": ids})
			}
		}
	}

	blockedMIDs := make(map[int]bool, len(blocked))
	for _, g := range blocked {
		blockedMIDs[g.MID] = true
	}

	var targets []Part
	for _, g := range active {
		if !blockedMIDs[g.MID] {
			targets = append(targets, g.Parts...)
		}
	}

	remaining := map[int]bool{}
	if len(targets) > 0 {
		delLines := make([]string, len(targets))
		targetIDs := make([]int, len(targets))
		for i, p := range targets {
			ln, err := buildDeleteLine(p)
			if err != nil {
				return nil, nil, err
			}
			delLines[i] = ln
			targetIDs[i] = p.ID
		}
		if err := runShellLines(ctx, dev, delLines, workers, "del", journal); err != nil {
			return nil, nil, err
		}
		remaining, err = queryStillPresent(ctx, dev, targetIDs)
		if err != nil {
			return nil, nil, err
		}
		if len(remaining) > 0 && !sequential {
			var retryLines []string
			var retryIDs []int
			for _, p := range targets {
				if remaining[p.ID] {
					ln, err := buildDeleteLine(p)
					if err != nil {
						return nil, nil, err
					}
					retryLines = append(retryLines, ln)
					retryIDs = append(retryIDs, p.ID)
				}
			}
			if err := runShellLines(ctx, dev, retryLines, 1, "del", journal); err != nil {
				return nil, nil, err
			}
			remaining, err = queryStillPresent(ctx, dev, retryIDs)
			if err != nil {
				return nil, nil, err
			}
		}
	}

	var deleted, failed []Part
	for _, p := range targets {
		if remaining[p.ID] {
			failed = append(failed, p)
		} else {
			deleted = append(deleted, p)
		}
	}
	for _, g := range blocked {
		failed = append(failed, g.Parts...)
	}

	if journal != nil {
		for _, p := range deleted {
			var dateVal any
			if p.DateUnix > 0 {
				dateVal = time.Unix(p.DateUnix, 0).Format(time.RFC3339)
			}
			journal.write("deleted", map[string]any{
				"part":   p.ID,
				"mid":    p.MID,
				"thread": p.ThreadID,
				"ct":     p.CT,
				"size":   p.Size,
				"date":   dateVal,
			})
		}
		for _, p := range failed {
			journal.write("not_deleted", map[string]any{"part": p.ID, "mid": p.MID})
		}
		journal.sync()
	}

	return deleted, failed, nil
}

// ----- JSONL Journal -----------------------------------------------------------------------------

type pruneJournal struct {
	path string
	mu   sync.Mutex
	fh   *os.File
}

func openJournal(path string) (*pruneJournal, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &pruneJournal{path: path, fh: fh}, nil
}

func (j *pruneJournal) write(event string, fields map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fh == nil {
		return
	}
	rec := make(map[string]any, len(fields)+2)
	rec["t"] = time.Now().Format("2006-01-02T15:04:05")
	rec["event"] = event
	for k, v := range fields {
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	_, _ = j.fh.Write(line)
}

func (j *pruneJournal) sync() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fh != nil {
		_ = j.fh.Sync()
	}
}

func (j *pruneJournal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fh == nil {
		return nil
	}
	_ = j.fh.Sync()
	err := j.fh.Close()
	j.fh = nil
	return err
}

// ----- Small Helpers -----------------------------------------------------------------------------

// Categorize classifies an MMS part MIME content-type into "text", "image", "video", "audio", or "other".
func Categorize(ct string) string {
	base := baseContentType(ct)
	if base == "text/plain" || base == "application/smil" {
		return "text"
	}
	if strings.HasPrefix(base, "image/") {
		return "image"
	}
	if strings.HasPrefix(base, "video/") {
		return "video"
	}
	if strings.HasPrefix(base, "audio/") {
		return "audio"
	}
	if strings.HasPrefix(base, "text/") && !vcardTypes[base] {
		return "text"
	}
	return "other"
}

func baseContentType(ct string) string {
	ct = strings.ToLower(ct)
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.TrimSpace(ct)
}

func normAddress(addr string) string {
	addr = strings.TrimSpace(addr)
	if strings.Contains(addr, "@") {
		return strings.ToLower(addr)
	}
	digits := nonDigitRe.ReplaceAllString(addr, "")
	if len(digits) >= 10 {
		return digits[len(digits)-10:]
	}
	if digits != "" {
		return digits
	}
	return strings.ToLower(addr)
}

func prettyAddress(addr string) string {
	digits := nonDigitRe.ReplaceAllString(addr, "")
	if len(digits) == 11 && strings.HasPrefix(digits, "1") {
		digits = digits[1:]
	}
	if len(digits) == 10 && !hasLetterAtRe.MatchString(addr) {
		return fmt.Sprintf("(%s) %s-%s", digits[:3], digits[3:6], digits[6:])
	}
	if addr != "" {
		return addr
	}
	return "unknown"
}

func makeThreadLabel(addresses []string, contacts map[string]string) string {
	if len(addresses) == 0 {
		return "Unknown"
	}
	names := make([]string, 0, len(addresses))
	for _, a := range addresses {
		if dn := contacts[normAddress(a)]; dn != "" {
			names = append(names, dn)
		} else {
			names = append(names, prettyAddress(a))
		}
	}
	if len(names) <= 4 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(names[:4], ", "), len(names)-4)
}

func threadLabelFor(inv *ScanSummary, tid int) string {
	if inv != nil {
		if inv.ThreadNames != nil {
			if name := inv.ThreadNames[tid]; name != "" {
				return name
			}
		}
		for _, c := range inv.Convs {
			if c.ThreadID == tid && c.Name != "" {
				return c.Name
			}
		}
	}
	return fmt.Sprintf("Conversation %d", tid)
}

func normalizeMMSDate(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v > 100_000_000_000 { // milliseconds -> seconds
		v /= 1000
	}
	return v
}

func normalizeLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func shellQuote(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = shellQuoteOne(a)
	}
	return strings.Join(parts, " ")
}

func shellQuoteOne(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '@' || c == '%' || c == '+' || c == '=' || c == ':' || c == ',' || c == '.' || c == '/' || c == '-') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func safeName(text string, maxlen int) string {
	var b strings.Builder
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) ||
			strings.ContainsRune("_.,()[]+-&'@#", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := multiSpaceRe.ReplaceAllString(b.String(), " ")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, ".")
	if maxlen > 0 {
		runes := []rune(s)
		if len(runes) > maxlen {
			s = string(runes[:maxlen])
		}
	}
	s = strings.TrimRight(s, " .")
	if s == "" {
		return "unknown"
	}
	if winReservedRe.MatchString(s) {
		s = "_" + s
	}
	return s
}

func fmtSize(n int64) string {
	type unit struct {
		name   string
		factor int64
	}
	units := []unit{
		{"TB", 1_000_000_000_000},
		{"GB", 1_000_000_000},
		{"MB", 1_000_000},
		{"KB", 1_000},
	}
	abs := n
	if abs < 0 {
		abs = -abs
	}
	for _, u := range units {
		if abs >= u.factor {
			v := float64(n) / float64(u.factor)
			var num string
			if v < 100 && v > -100 {
				num = fmt.Sprintf("%.1f", v)
			} else {
				num = fmt.Sprintf("%.0f", v)
			}
			num = strings.TrimSuffix(num, ".0")
			return num + " " + u.name
		}
	}
	return fmt.Sprintf("%d B", n)
}

func buildKindRows(counts map[string]int, bytesByKind map[string]int64) []KindRow {
	rows := []KindRow{}
	for _, k := range mediaCategories {
		if n := counts[k]; n > 0 {
			rows = append(rows, KindRow{
				Kind:  k,
				Label: categoryLabels[k],
				Count: n,
				Bytes: bytesByKind[k],
			})
		}
	}
	return rows
}

func buildYearRows(counts map[int]int, bytesByYear map[int]int64) []YearRow {
	rows := make([]YearRow, 0, len(counts))
	for y, n := range counts {
		rows = append(rows, YearRow{
			Year:  y,
			Count: n,
			Bytes: bytesByYear[y],
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Year < rows[j].Year })
	return rows
}

func buildConvRows(counts map[int]int, bytesByConv map[int]int64, names map[int]string, groups map[int]bool) []ConvRow {
	rows := make([]ConvRow, 0, len(counts))
	for tid, n := range counts {
		name := names[tid]
		if name == "" {
			name = fmt.Sprintf("Conversation %d", tid)
		}
		rows = append(rows, ConvRow{
			ThreadID: tid,
			Name:     name,
			Group:    groups[tid],
			Count:    n,
			Bytes:    bytesByConv[tid],
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Bytes != rows[j].Bytes {
			return rows[i].Bytes > rows[j].Bytes
		}
		if rows[i].Count != rows[j].Count {
			return rows[i].Count > rows[j].Count
		}
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].ThreadID < rows[j].ThreadID
	})
	return rows
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	fh, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fh.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func parseInt(s string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	return v, err == nil
}

func uniqueSortedInts(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	cp := make([]int, len(in))
	copy(cp, in)
	sort.Ints(cp)
	out := cp[:0]
	for i, v := range cp {
		if i == 0 || v != cp[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func joinInts(nums []int, sep string) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, sep)
}

func sumPartBytes(parts []Part) int64 {
	var total int64
	for _, p := range parts {
		total += p.Size
	}
	return total
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
