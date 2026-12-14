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
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ----- Fake FileInfo for FindADB tests -----------------------------------------------------------

type fakeFileInfo struct {
	name string
	mode fs.FileMode
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 100 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestFindADB(t *testing.T) {
	noEnv := func(string) string { return "" }
	noLook := func(string) (string, error) { return "", errors.New("not found") }
	noGlob := func(string) ([]string, error) { return nil, nil }

	t.Run("explicit path preferred", func(t *testing.T) {
		stat := func(p string) (os.FileInfo, error) {
			if p == "/custom/adb" {
				return fakeFileInfo{name: "adb", mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		}
		got, err := findADBWith("/custom/adb", noEnv, noLook, "linux", "/home/u", stat, noGlob)
		if err != nil || got != "/custom/adb" {
			t.Fatalf("got (%q, %v), want (/custom/adb, nil)", got, err)
		}
	})

	t.Run("MSGPRUNE_ADB env var", func(t *testing.T) {
		env := func(k string) string {
			if k == "MSGPRUNE_ADB" {
				return `D:\tools\adb.exe`
			}
			return ""
		}
		stat := func(p string) (os.FileInfo, error) {
			if p == `D:\tools\adb.exe` {
				return fakeFileInfo{name: "adb.exe", mode: 0o644}, nil // no POSIX +x on Windows
			}
			return nil, os.ErrNotExist
		}
		got, err := findADBWith("", env, noLook, "windows", `C:\Users\u`, stat, noGlob)
		if err != nil || got != `D:\tools\adb.exe` {
			t.Fatalf("got (%q, %v), want (D:\\tools\\adb.exe, nil)", got, err)
		}
	})

	t.Run("Windows LOCALAPPDATA and Downloads glob", func(t *testing.T) {
		env := func(k string) string {
			switch k {
			case "LOCALAPPDATA":
				return `C:\Users\u\AppData\Local`
			case "USERPROFILE":
				return `C:\Users\u`
			}
			return ""
		}
		dlMatch := `C:\Users\u\Downloads\platform-tools-latest-windows\platform-tools\adb.exe`
		glob := func(pat string) ([]string, error) {
			if strings.Contains(pat, `Downloads\platform-tools*\platform-tools\adb.exe`) {
				return []string{dlMatch}, nil
			}
			return nil, nil
		}
		stat := func(p string) (os.FileInfo, error) {
			if p == dlMatch {
				return fakeFileInfo{name: "adb.exe", mode: 0o644}, nil
			}
			return nil, os.ErrNotExist
		}
		got, err := findADBWith("", env, noLook, "windows", `C:\Users\u`, stat, glob)
		if err != nil || got != dlMatch {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, dlMatch)
		}
	})

	t.Run("Windows C:\\Android fallback", func(t *testing.T) {
		stat := func(p string) (os.FileInfo, error) {
			if p == `C:\Android\platform-tools\adb.exe` {
				return fakeFileInfo{name: "adb.exe", mode: 0o644}, nil
			}
			return nil, os.ErrNotExist
		}
		got, err := findADBWith("", noEnv, noLook, "windows", `C:\Users\u`, stat, noGlob)
		if err != nil || got != `C:\Android\platform-tools\adb.exe` {
			t.Fatalf("got (%q, %v), want C:\\Android\\platform-tools\\adb.exe", got, err)
		}
	})

	t.Run("macOS homebrew and SDK paths", func(t *testing.T) {
		sdk := "/Users/dev/Library/Android/sdk/platform-tools/adb"
		stat := func(p string) (os.FileInfo, error) {
			if p == sdk {
				return fakeFileInfo{name: "adb", mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		}
		got, err := findADBWith("", noEnv, noLook, "darwin", "/Users/dev", stat, noGlob)
		if err != nil || got != sdk {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, sdk)
		}
	})

	t.Run("Linux rejects non-executable file and suggests apt", func(t *testing.T) {
		sdk := "/home/dev/Android/Sdk/platform-tools/adb"
		stat := func(p string) (os.FileInfo, error) {
			if p == sdk {
				return fakeFileInfo{name: "adb", mode: 0o644}, nil // missing +x
			}
			return nil, os.ErrNotExist
		}
		_, err := findADBWith("", noEnv, noLook, "linux", "/home/dev", stat, noGlob)
		if err == nil || !strings.Contains(err.Error(), "sudo apt install adb") {
			t.Fatalf("expected apt hint error, got %v", err)
		}
	})

	t.Run("Windows and macOS install hints", func(t *testing.T) {
		none := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
		if _, err := findADBWith("", noEnv, noLook, "windows", "", none, noGlob); err == nil || !strings.Contains(err.Error(), "winget") {
			t.Fatalf("expected winget hint, got %v", err)
		}
		if _, err := findADBWith("", noEnv, noLook, "darwin", "", none, noGlob); err == nil || !strings.Contains(err.Error(), "brew") {
			t.Fatalf("expected brew hint, got %v", err)
		}
	})
}

// ----- Parser Unit Tests -------------------------------------------------------------------------

func TestParseQueryOutput(t *testing.T) {
	t.Run("basic and NULL", func(t *testing.T) {
		out := "Row: 0 _id=1, mid=2, ct=image/jpeg, name=NULL\nRow: 1 _id=3, mid=2, ct=text/plain, name=a.txt\n"
		rows, err := parseQueryOutput(out, []string{"_id", "mid", "ct", "name"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("len=%d, want 2", len(rows))
		}
		if rows[0]["_id"] != "1" || rows[0]["mid"] != "2" || rows[0]["ct"] != "image/jpeg" || rows[0]["name"] != "" {
			t.Fatalf("unexpected row[0]: %+v", rows[0])
		}
		if rows[1]["name"] != "a.txt" {
			t.Fatalf("unexpected row[1]: %+v", rows[1])
		}
	})

	t.Run("commas and newlines in last column plus CRLF", func(t *testing.T) {
		out := "Row: 0 _id=7, name=photo, beach, mid=1.jpg\r\nsecond line\r\nRow: 1 _id=8, name=x\r\n"
		rows, err := parseQueryOutput(out, []string{"_id", "name"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("len=%d, want 2", len(rows))
		}
		want := "photo, beach, mid=1.jpg\nsecond line"
		if rows[0]["name"] != want {
			t.Fatalf("got %q, want %q", rows[0]["name"], want)
		}
		if rows[1]["_id"] != "8" || rows[1]["name"] != "x" {
			t.Fatalf("unexpected row[1]: %+v", rows[1])
		}
	})

	t.Run("commas in middle column", func(t *testing.T) {
		out := "Row: 0 _id=7, cl=a, b.jpg, name=z\n"
		rows, err := parseQueryOutput(out, []string{"_id", "cl", "name"})
		if err != nil {
			t.Fatal(err)
		}
		if rows[0]["cl"] != "a, b.jpg" || rows[0]["name"] != "z" {
			t.Fatalf("unexpected row: %+v", rows[0])
		}
	})

	t.Run("empty and no result", func(t *testing.T) {
		for _, in := range []string{"", "\n", "No result found.\n", "No result found.\r\n"} {
			rows, err := parseQueryOutput(in, []string{"_id"})
			if err != nil || len(rows) != 0 {
				t.Fatalf("input %q -> (%v, %v), want empty", in, rows, err)
			}
		}
	})

	t.Run("unexpected output returns error", func(t *testing.T) {
		if _, err := parseQueryOutput("Row: 0 foo=1\n", []string{"_id"}); err == nil {
			t.Fatal("expected parse error for wrong column")
		}
		if _, err := parseQueryOutput("Row: 0 _id=1\n", []string{"_id", "mid"}); err == nil {
			t.Fatal("expected parse error for missing column")
		}
	})
}

func TestParseDiskstats(t *testing.T) {
	sample := strings.Join([]string{
		"Latency: 2ms [512B Data Write]",
		"Data-Free: 314572800K / 499122176K total = 63% free",
		"App Size: 1000",
		`Package Names: ["com.google.android.apps.messaging", "com.android.providers.telephony", "com.example"]`,
		`App Sizes: [104857600, 1048576, 1000]`,
		`App Data Sizes: [64424509440, 17179869184, 2000]`,
		`Cache Sizes: [402653184, 0, 0]`,
	}, "\n")

	got := parseDiskstats(sample)
	if got.GoogleMessagesBytes != 64424509440 {
		t.Fatalf("GoogleMessagesBytes=%d, want 64424509440", got.GoogleMessagesBytes)
	}
	if got.TelephonyStoreBytes != 17179869184 {
		t.Fatalf("TelephonyStoreBytes=%d, want 17179869184", got.TelephonyStoreBytes)
	}
	if got.PhoneFreeBytes != 314572800*1024 {
		t.Fatalf("PhoneFreeBytes=%d, want %d", got.PhoneFreeBytes, int64(314572800)*1024)
	}
	if got.PhoneTotalBytes != 499122176*1024 {
		t.Fatalf("PhoneTotalBytes=%d, want %d", got.PhoneTotalBytes, int64(499122176)*1024)
	}

	empty := parseDiskstats("Latency: 1ms\n")
	if empty != (diskstatsSurvey{}) {
		t.Fatalf("expected zero survey, got %+v", empty)
	}
}

func TestCategorizeAndPlaceholderText(t *testing.T) {
	cases := map[string]string{
		"text/plain":             "text",
		"application/smil":       "text",
		"text/html":              "text",
		"text/x-vCard":           "other",
		"text/vcard":             "other",
		"text/calendar":          "other",
		"image/jpeg; name=x.jpg": "image",
		"video/mp4":              "video",
		"audio/amr":              "audio",
		"application/pdf":        "other",
	}
	for ct, want := range cases {
		if got := Categorize(ct); got != want {
			t.Errorf("Categorize(%q) = %q, want %q", ct, got, want)
		}
	}

	one := []Part{{ID: 1, MID: 1, CT: "image/jpeg", Size: 2_300_000, Category: "image"}}
	if got := placeholderText(one); got != "[Photo removed to save space - 2.3 MB]" {
		t.Fatalf("single placeholder = %q", got)
	}
	many := []Part{
		{ID: 1, MID: 1, CT: "image/jpeg", Size: 2_300_000, Category: "image"},
		{ID: 2, MID: 1, CT: "image/png", Size: 1_000_000, Category: "image"},
		{ID: 3, MID: 1, CT: "video/mp4", Size: 7_000_000, Category: "video"},
	}
	gotMany := placeholderText(many)
	if gotMany != "[2 photos and 1 video removed to save space - 10.3 MB]" {
		t.Fatalf("multi placeholder = %q", gotMany)
	}
	if strings.Contains(gotMany, ":") {
		t.Fatalf("placeholder text must not contain colons (Android content --bind delimiter): %q", gotMany)
	}
}

// ----- In-Memory Offline Fake Android Phone (`Runner`) -------------------------------------------

type fakeMMSRow struct {
	ID       int
	ThreadID int
	Date     int64
	MsgBox   int
}

type fakePartRow struct {
	ID   int
	MID  int
	CT   string
	CL   string
	Name string
	Text string
	Data []byte // nil means missing file / text-only part
}

type fakePhone struct {
	mu sync.Mutex

	devicesOutput string
	model         string
	androidVer    string
	defaultSMS    string
	messagesVer   string
	diskstatsOut  string
	blockMMS      bool
	blockParts    bool
	blockContacts bool

	ignoreAppops bool
	needsUIDMode bool
	appopsPkg    string
	appopsUID    string
	appopsLog    []string

	contacts map[string]string // phone -> display_name
	canon    map[int]string
	threads  map[int]string // tid -> space-separated canon IDs
	smsCount int
	mms      map[int]fakeMMSRow
	parts    map[int]*fakePartRow
	nextPID  int

	corruptReadID map[int]bool // returns truncated data / rc=1 for these part IDs
	failAfterDel  int          // optional: cancel hook

	remoteFiles  map[string][]byte
	pushedFiles  map[string][]byte // persisted record of every pushed file (even after rm -rf)
	remoteExists bool
	deleteURIs   []string
	deleteWhere  []string
	onDeleteHook func(pid int)
}

func newFakePhone() *fakePhone {
	p := &fakePhone{
		devicesOutput: "List of devices attached\nFAKE11PRO              device usb:1-1 product:cheetah model:Pixel_11_Pro device:cheetah\n",
		model:         "Pixel 11 Pro",
		androidVer:    "17",
		defaultSMS:    MessagesPkg,
		messagesVer:   "messages.android_20261104_00_RC00",
		diskstatsOut: strings.Join([]string{
			"Data-Free: 314572800K / 499122176K total = 63% free",
			`Package Names: ["com.google.android.apps.messaging", "com.android.providers.telephony"]`,
			`App Sizes: [104857600, 1048576]`,
			`App Data Sizes: [64424509440, 17179869184]`,
			`Cache Sizes: [402653184, 0]`,
		}, "\n"),
		contacts: map[string]string{
			"(555) 123-0001":    "Mom",
			"555-123-0002":      "Dad",
			"+1 555 123 0003":   "Sis",
			"+1 (555) 123-0005": "Alex, Jr.",
		},
		canon: map[int]string{
			1: "+15551230001",
			2: "+15551230002",
			3: "+15551230003",
			4: "+15559870000",
			5: "5551230005",
		},
		threads: map[int]string{
			1: "1",
			2: "1 2 3",
			3: "4",
			4: "5",
		},
		smsCount:      25,
		mms:           map[int]fakeMMSRow{},
		parts:         map[int]*fakePartRow{},
		nextPID:       100,
		corruptReadID: map[int]bool{},
		remoteFiles:   map[string][]byte{},
		pushedFiles:   map[string][]byte{},
	}

	mkBytes := func(seed byte, n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((int(seed) + i*31) & 0xff)
		}
		return b
	}
	ts := func(day string) int64 {
		t, _ := time.Parse("2006-01-02", day)
		return t.Add(12 * time.Hour).Unix()
	}

	// Msg 1: 2016 inbox photo + SMIL + text (Mom)
	p.mms[1] = fakeMMSRow{ID: 1, ThreadID: 1, Date: ts("2016-03-01"), MsgBox: 1}
	p.parts[1] = &fakePartRow{ID: 1, MID: 1, CT: "application/smil", Text: "<smil/>"}
	p.parts[2] = &fakePartRow{ID: 2, MID: 1, CT: "image/jpeg", Name: "IMG_0001.jpg", CL: "IMG_0001.jpg", Data: mkBytes(1, 250_000)}
	p.parts[3] = &fakePartRow{ID: 3, MID: 1, CT: "text/plain", Text: "Look at this, Mom!"}

	// Msg 2: 2018 sent video + text (Mom) — stored in milliseconds to test normalization!
	p.mms[2] = fakeMMSRow{ID: 2, ThreadID: 1, Date: ts("2018-01-01") * 1000, MsgBox: 2}
	p.parts[4] = &fakePartRow{ID: 4, MID: 2, CT: "video/mp4", Name: "bday.mp4", Data: mkBytes(2, 350_000)}
	p.parts[5] = &fakePartRow{ID: 5, MID: 2, CT: "text/plain", Text: "birthday video"}

	// Msg 3: 2015 DRAFT photo — MUST NEVER BE PRUNED!
	p.mms[3] = fakeMMSRow{ID: 3, ThreadID: 1, Date: ts("2015-01-01"), MsgBox: 3}
	p.parts[6] = &fakePartRow{ID: 6, MID: 3, CT: "image/jpeg", Name: "draft.jpg", Data: mkBytes(3, 500_000)}

	// Msg 4: 2020 tiny photo (below 100KB minSize) + existing placeholder
	p.mms[4] = fakeMMSRow{ID: 4, ThreadID: 1, Date: ts("2020-02-02"), MsgBox: 1}
	p.parts[7] = &fakePartRow{ID: 7, MID: 4, CT: "image/png", Name: "tiny.png", Data: mkBytes(4, 40_000)}
	p.parts[8] = &fakePartRow{ID: 8, MID: 4, CT: "text/plain", CL: PlaceholderPrefix + "4_99.txt", Text: "[Photo removed]"}

	// Msg 5: 2017 group thread (Mom, Dad, Sis) with TWO photos (tests whole-message limit & multi placeholder)
	p.mms[5] = fakeMMSRow{ID: 5, ThreadID: 2, Date: ts("2017-07-07"), MsgBox: 1}
	p.parts[9] = &fakePartRow{ID: 9, MID: 5, CT: "image/jpeg", Name: "a.jpg", Data: mkBytes(5, 200_000)}
	p.parts[10] = &fakePartRow{ID: 10, MID: 5, CT: "image/jpeg", Name: "b.jpg", Data: mkBytes(6, 150_000)}
	p.parts[11] = &fakePartRow{ID: 11, MID: 5, CT: "text/plain", Text: "two pics"}

	// Msg 6: 2019 thread 3 (no contact -> formatted phone number) with missing backing file + audio
	p.mms[6] = fakeMMSRow{ID: 6, ThreadID: 3, Date: ts("2019-04-04"), MsgBox: 1}
	p.parts[12] = &fakePartRow{ID: 12, MID: 6, CT: "image/jpeg", Name: "gone.jpg", Data: nil} // missing file
	p.parts[13] = &fakePartRow{ID: 13, MID: 6, CT: "audio/amr", Name: "voice.amr", Data: mkBytes(7, 180_000)}

	return p
}

func (f *fakePhone) writeAllowedLocked() bool {
	if f.ignoreAppops {
		return false
	}
	if f.needsUIDMode {
		return f.appopsUID == "allow"
	}
	mode := f.appopsUID
	if mode == "" {
		mode = f.appopsPkg
	}
	if mode == "" {
		mode = "ignore"
	}
	return mode == "allow"
}

func (f *fakePhone) Run(ctx context.Context, _ string, args ...string) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if len(args) >= 1 && args[0] == "devices" {
		return RunResult{Stdout: []byte(f.devicesOutput)}, nil
	}
	// Strip "-s <serial>"
	if len(args) >= 2 && args[0] == "-s" {
		args = args[2:]
	}
	if len(args) >= 3 && args[0] == "push" {
		localPath, remotePath := args[1], args[2]
		raw, err := os.ReadFile(localPath)
		if err != nil {
			return RunResult{Stderr: []byte(err.Error()), ExitCode: 1}, nil
		}
		f.remoteFiles[remotePath] = raw
		f.pushedFiles[remotePath] = raw
		f.remoteExists = true
		return RunResult{Stdout: []byte("1 file pushed\n")}, nil
	}
	if len(args) >= 3 && args[0] == "shell" && args[1] == "-T" {
		return f.execShellLocked(args[2]), nil
	}
	return RunResult{Stderr: []byte("unsupported adb args: " + strings.Join(args, " ")), ExitCode: 1}, nil
}

func (f *fakePhone) Stream(ctx context.Context, onLine func(string), _ string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(args) >= 2 && args[0] == "-s" {
		args = args[2:]
	}
	if len(args) < 3 || args[0] != "shell" || args[1] != "-T" {
		return fmt.Errorf("unexpected stream args: %v", args)
	}
	cmd := args[2]
	// Expect: sh /data/local/tmp/msgprune/<tag>_main.sh 2>&1
	fields := strings.Fields(cmd)
	if len(fields) < 2 || fields[0] != "sh" {
		return fmt.Errorf("unexpected stream shell cmd: %q", cmd)
	}
	mainPath := fields[1]
	f.mu.Lock()
	mainData, ok := f.remoteFiles[mainPath]
	f.mu.Unlock()
	if !ok {
		return fmt.Errorf("remote main script missing: %s", mainPath)
	}

	// Execute each worker script referenced in main.sh.
	scanner := bufio.NewScanner(bytes.NewReader(mainData))
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		ln := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(ln, "sh ") {
			continue
		}
		wPath := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(ln, "sh ")), "&")
		wPath = strings.TrimSpace(wPath)
		f.mu.Lock()
		wBody, exists := f.remoteFiles[wPath]
		f.mu.Unlock()
		if !exists {
			return fmt.Errorf("remote worker script missing: %s", wPath)
		}
		if err := f.execWorkerScript(ctx, string(wBody), onLine); err != nil {
			return err
		}
	}
	return nil
}

var doneRedirectRe = regexp.MustCompile(`done\s*<\s*(\S+)`)

func (f *fakePhone) execWorkerScript(ctx context.Context, body string, onLine func(string)) error {
	// Case 1: size measurement loop
	if strings.Contains(body, "while read id") {
		m := doneRedirectRe.FindStringSubmatch(body)
		if len(m) != 2 {
			return fmt.Errorf("malformed size script: %q", body)
		}
		f.mu.Lock()
		idBytes, ok := f.remoteFiles[m[1]]
		f.mu.Unlock()
		if !ok {
			return fmt.Errorf("missing ID list %s", m[1])
		}
		for _, idStr := range strings.Split(strings.TrimSpace(string(idBytes)), "\n") {
			if err := ctx.Err(); err != nil {
				return err
			}
			idStr = strings.TrimSpace(idStr)
			if idStr == "" {
				continue
			}
			pid, _ := strconv.Atoi(idStr)
			f.mu.Lock()
			pr := f.parts[pid]
			size := 0
			if pr != nil && pr.Data != nil {
				size = len(pr.Data)
			}
			f.mu.Unlock()
			if onLine != nil {
				onLine(fmt.Sprintf("R %d %d", pid, size))
			}
		}
		return nil
	}

	// Case 2: line-by-line content insert/delete commands with "; echo ..."
	for _, rawLine := range strings.Split(body, "\n") {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		cmdPart := line
		var echoPrefix string
		if idx := strings.Index(line, `; echo "`); idx >= 0 {
			cmdPart = strings.TrimSpace(line[:idx])
			echoPrefix = strings.TrimSuffix(strings.TrimPrefix(line[idx+len(`; echo "`):], ""), `"`)
		}
		f.mu.Lock()
		res := f.execShellLocked(cmdPart)
		f.mu.Unlock()
		if onLine != nil && echoPrefix != "" {
			outLine := strings.ReplaceAll(echoPrefix, "$?", strconv.Itoa(res.ExitCode))
			onLine(outLine)
		}
	}
	return nil
}

func (f *fakePhone) execShellLocked(cmd string) RunResult {
	toks := splitShellWords(cmd)
	if len(toks) == 0 {
		return RunResult{}
	}
	switch toks[0] {
	case "mkdir":
		f.remoteExists = true
		return RunResult{}
	case "rm":
		if strings.Contains(cmd, RemoteDir+"/sizes_ids_") {
			for k := range f.remoteFiles {
				if strings.HasPrefix(k, RemoteDir+"/sizes_ids_") {
					delete(f.remoteFiles, k)
				}
			}
		} else if strings.Contains(cmd, "-rf "+RemoteDir) {
			f.remoteFiles = map[string][]byte{}
			f.remoteExists = false
		} else if len(toks) >= 3 {
			prefix := strings.TrimSuffix(toks[len(toks)-1], "*")
			for k := range f.remoteFiles {
				if strings.HasPrefix(k, prefix) {
					delete(f.remoteFiles, k)
				}
			}
		}
		return RunResult{}
	case "getprop":
		if len(toks) < 2 {
			return RunResult{}
		}
		switch toks[1] {
		case "ro.product.model":
			return RunResult{Stdout: []byte(f.model + "\n")}
		case "ro.build.version.release":
			return RunResult{Stdout: []byte(f.androidVer + "\n")}
		}
		return RunResult{}
	case "dumpsys":
		if len(toks) >= 2 && toks[1] == "diskstats" {
			return RunResult{Stdout: []byte(f.diskstatsOut + "\n")}
		}
		if len(toks) >= 2 && toks[1] == "package" {
			return RunResult{Stdout: []byte("    versionName=" + f.messagesVer + "\n")}
		}
		return RunResult{}
	case "cmd":
		return RunResult{Stdout: []byte(f.defaultSMS + "\n")}
	case "settings":
		return RunResult{Stdout: []byte(f.defaultSMS + "\n")}
	case "appops":
		return f.execAppopsLocked(toks[1:])
	case "content":
		return f.execContentLocked(toks[1:])
	default:
		return RunResult{Stderr: []byte("unknown shell cmd: " + cmd), ExitCode: 1}
	}
}

func (f *fakePhone) execAppopsLocked(args []string) RunResult {
	f.appopsLog = append(f.appopsLog, strings.Join(args, " "))
	if len(args) >= 1 && args[0] == "get" {
		var lines []string
		if f.appopsUID != "" {
			lines = append(lines, "Uid mode: WRITE_SMS: "+f.appopsUID)
		}
		if f.appopsPkg != "" {
			lines = append(lines, "WRITE_SMS: "+f.appopsPkg+"; time=+2m ago")
		}
		if len(lines) == 0 {
			return RunResult{Stdout: []byte("No operations.\nDefault mode: ignore\n")}
		}
		return RunResult{Stdout: []byte(strings.Join(lines, "\n") + "\n")}
	}
	if len(args) >= 1 && args[0] == "set" {
		rest := args[1:]
		uid := false
		if len(rest) > 0 && rest[0] == "--uid" {
			uid = true
			rest = rest[1:]
		}
		if len(rest) != 3 {
			return RunResult{Stderr: []byte("bad appops set"), ExitCode: 1}
		}
		mode := rest[2]
		if uid {
			if mode == "ignore" {
				f.appopsUID = ""
			} else {
				f.appopsUID = mode
			}
		} else {
			if mode == "ignore" {
				f.appopsPkg = ""
			} else {
				f.appopsPkg = mode
			}
		}
		return RunResult{}
	}
	return RunResult{ExitCode: 1}
}

func (f *fakePhone) execContentLocked(args []string) RunResult {
	if len(args) == 0 {
		return RunResult{ExitCode: 1}
	}
	sub := args[0]
	opts := map[string]string{}
	var binds []string
	for i := 1; i < len(args); i++ {
		if args[i] == "--bind" && i+1 < len(args) {
			binds = append(binds, args[i+1])
			i++
		} else if strings.HasPrefix(args[i], "--") && i+1 < len(args) {
			opts[args[i][2:]] = args[i+1]
			i++
		}
	}
	uri := opts["uri"]

	switch sub {
	case "query":
		return f.contentQueryLocked(uri, strings.Split(opts["projection"], ":"), opts["where"])
	case "read":
		if f.blockParts {
			return RunResult{Stderr: []byte("Permission Denial\n"), ExitCode: 1}
		}
		if !strings.HasPrefix(uri, "content://mms/part/") {
			return RunResult{Stderr: []byte("Unknown URI " + uri), ExitCode: 1}
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(uri, "content://mms/part/"))
		if err != nil {
			return RunResult{Stderr: []byte("bad id"), ExitCode: 1}
		}
		if f.corruptReadID[pid] {
			return RunResult{Stdout: []byte("short"), Stderr: []byte("read error"), ExitCode: 1}
		}
		pr := f.parts[pid]
		if pr == nil || pr.Data == nil {
			return RunResult{Stderr: []byte("FileNotFoundException\n"), ExitCode: 1}
		}
		out := make([]byte, len(pr.Data))
		copy(out, pr.Data)
		return RunResult{Stdout: out}
	case "insert":
		if !f.writeAllowedLocked() {
			return RunResult{} // silently ignored, like real Android
		}
		// Expect content://mms/<mid>/part
		trimmed := strings.TrimPrefix(uri, "content://mms/")
		trimmed = strings.TrimSuffix(trimmed, "/part")
		mid, err := strconv.Atoi(trimmed)
		if err != nil {
			return RunResult{Stderr: []byte("IllegalArgumentException"), ExitCode: 1}
		}
		pr := &fakePartRow{ID: f.nextPID, MID: mid}
		f.nextPID++
		for _, b := range binds {
			segs := strings.SplitN(b, ":", 3)
			if len(segs) != 3 {
				continue
			}
			switch segs[0] {
			case "ct":
				pr.CT = segs[2]
			case "cl":
				pr.CL = segs[2]
			case "text":
				pr.Text = segs[2]
			case "name":
				pr.Name = segs[2]
			}
		}
		f.parts[pr.ID] = pr
		return RunResult{}
	case "delete":
		f.deleteURIs = append(f.deleteURIs, uri)
		if w := opts["where"]; w != "" {
			f.deleteWhere = append(f.deleteWhere, w)
		}
		if !f.writeAllowedLocked() {
			return RunResult{} // silently ignored, like real Android
		}
		if !strings.HasPrefix(uri, "content://mms/part/") {
			return RunResult{Stderr: []byte("IllegalArgumentException: only single-row part delete allowed"), ExitCode: 1}
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(uri, "content://mms/part/"))
		if err != nil {
			return RunResult{Stderr: []byte("bad id"), ExitCode: 1}
		}
		delete(f.parts, pid)
		if f.onDeleteHook != nil {
			f.onDeleteHook(pid)
		}
		return RunResult{}
	default:
		return RunResult{Stderr: []byte("Unsupported"), ExitCode: 1}
	}
}

func (f *fakePhone) contentQueryLocked(uri string, proj []string, where string) RunResult {
	formatRows := func(rows []map[string]string) RunResult {
		if len(rows) == 0 {
			return RunResult{Stdout: []byte("No result found.\n")}
		}
		var buf strings.Builder
		for i, r := range rows {
			fmt.Fprintf(&buf, "Row: %d ", i)
			for j, col := range proj {
				if j > 0 {
					buf.WriteString(", ")
				}
				val := r[col]
				if val == "" {
					val = "NULL"
				}
				fmt.Fprintf(&buf, "%s=%s", col, val)
			}
			buf.WriteByte('\n')
		}
		return RunResult{Stdout: []byte(buf.String())}
	}

	switch uri {
	case "content://com.android.contacts/data/phones":
		if f.blockContacts {
			return RunResult{Stderr: []byte("SecurityException: Permission Denial"), ExitCode: 1}
		}
		if where == "_id<0" {
			return formatRows(nil)
		}
		keys := make([]string, 0, len(f.contacts))
		for k := range f.contacts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var rows []map[string]string
		for _, k := range keys {
			rows = append(rows, map[string]string{"data1": k, "display_name": f.contacts[k]})
		}
		return formatRows(rows)

	case "content://mms-sms/canonical-addresses":
		ids := make([]int, 0, len(f.canon))
		for id := range f.canon {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		var rows []map[string]string
		for _, id := range ids {
			rows = append(rows, map[string]string{"_id": strconv.Itoa(id), "address": f.canon[id]})
		}
		return formatRows(rows)

	case "content://mms-sms/conversations?simple=true":
		ids := make([]int, 0, len(f.threads))
		for id := range f.threads {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		var rows []map[string]string
		for _, id := range ids {
			rows = append(rows, map[string]string{"_id": strconv.Itoa(id), "recipient_ids": f.threads[id]})
		}
		return formatRows(rows)

	case "content://sms":
		if where == "_id<0" {
			return formatRows(nil)
		}
		var rows []map[string]string
		for i := 1; i <= f.smsCount; i++ {
			rows = append(rows, map[string]string{"_id": strconv.Itoa(i)})
		}
		return formatRows(rows)

	case "content://mms":
		if f.blockMMS {
			return RunResult{Stderr: []byte("Error while accessing provider:mms\nPermission Denial"), ExitCode: 1}
		}
		if where == "_id<0" {
			return formatRows(nil)
		}
		ids := make([]int, 0, len(f.mms))
		for id := range f.mms {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		var rows []map[string]string
		for _, id := range ids {
			m := f.mms[id]
			rows = append(rows, map[string]string{
				"_id":       strconv.Itoa(m.ID),
				"thread_id": strconv.Itoa(m.ThreadID),
				"date":      strconv.FormatInt(m.Date, 10),
				"msg_box":   strconv.Itoa(m.MsgBox),
			})
		}
		return formatRows(rows)

	case "content://mms/part":
		if f.blockParts {
			return RunResult{Stderr: []byte("Error while accessing provider:mms\nPermission Denial"), ExitCode: 1}
		}
		if where == "_id<0" {
			return formatRows(nil)
		}
		idFilter := parseInClause(where, "_id")
		midFilter := parseInClause(where, "mid")
		ids := make([]int, 0, len(f.parts))
		for id := range f.parts {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		var rows []map[string]string
		for _, id := range ids {
			pr := f.parts[id]
			if idFilter != nil && !idFilter[pr.ID] {
				continue
			}
			if midFilter != nil && !midFilter[pr.MID] {
				continue
			}
			rows = append(rows, map[string]string{
				"_id":  strconv.Itoa(pr.ID),
				"mid":  strconv.Itoa(pr.MID),
				"ct":   pr.CT,
				"cl":   pr.CL,
				"name": pr.Name,
			})
		}
		return formatRows(rows)
	}
	return RunResult{Stderr: []byte("Unknown URI " + uri), ExitCode: 1}
}

func parseInClause(where, col string) map[int]bool {
	prefix := col + " IN ("
	if !strings.HasPrefix(where, prefix) || !strings.HasSuffix(where, ")") {
		return nil
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(where, prefix), ")")
	set := map[int]bool{}
	for _, tok := range strings.Split(inner, ",") {
		if id, err := strconv.Atoi(strings.TrimSpace(tok)); err == nil {
			set[id] = true
		}
	}
	return set
}

// splitShellWords parses POSIX single-quoted strings produced by shellQuote.
func splitShellWords(s string) []string {
	var out []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
		case inDouble:
			if c == '"' {
				inDouble = false
			} else {
				cur.WriteByte(c)
			}
		case c == '\'':
			inSingle = true
			inToken = true
		case c == '"':
			inDouble = true
			inToken = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out
}

func newTestClient(phone *fakePhone) *Client {
	return &Client{
		Runner: phone,
		FindADB: func(string) (string, error) {
			return "/fake/adb", nil
		},
		FreeSpace: func(string) (uint64, error) {
			return 50_000_000_000, nil // 50 GB free
		},
	}
}

// ----- Doctor Tests ------------------------------------------------------------------------------

func TestDoctor(t *testing.T) {
	ctx := context.Background()

	t.Run("adb missing recommends connect", func(t *testing.T) {
		c := &Client{
			Runner: newFakePhone(),
			FindADB: func(string) (string, error) {
				return "", errors.New("adb not installed")
			},
		}
		rep, err := c.Doctor(ctx, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.AdbFound || rep.Recommendation != "connect" || rep.Error == "" || rep.Devices == nil {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("unauthorized device recommends connect", func(t *testing.T) {
		phone := newFakePhone()
		phone.devicesOutput = "List of devices attached\nFAKE11PRO unauthorized model:Pixel_11_Pro\n"
		rep, err := newTestClient(phone).Doctor(ctx, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !rep.AdbFound || rep.Recommendation != "connect" || !strings.Contains(rep.Error, "Allow USB debugging") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("RCS-heavy Google Messages phone recommends wireless", func(t *testing.T) {
		phone := newFakePhone()
		rep, err := newTestClient(phone).Doctor(ctx, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !rep.AdbFound || rep.Selected == nil || rep.Selected.Serial != "FAKE11PRO" {
			t.Fatalf("bad selection: %+v", rep)
		}
		if rep.AndroidVersion != "17" || rep.DefaultSMS != MessagesPkg || rep.MessagesVersion != phone.messagesVer {
			t.Fatalf("bad metadata: %+v", rep)
		}
		if rep.GoogleMessagesBytes != 64424509440 || rep.TelephonyStoreBytes != 17179869184 {
			t.Fatalf("bad storage: gm=%d tel=%d", rep.GoogleMessagesBytes, rep.TelephonyStoreBytes)
		}
		if !rep.CanReadSMS || !rep.CanReadMMS || !rep.CanReadParts || !rep.CanReadContacts {
			t.Fatalf("expected all providers readable: %+v", rep)
		}
		if rep.MMSPhotoVideoCount != 7 { // parts 2, 4, 6, 7, 9, 10, 12
			t.Fatalf("MMSPhotoVideoCount=%d, want 7", rep.MMSPhotoVideoCount)
		}
		if rep.WriteSMSMode != "ignore (default)" {
			t.Fatalf("WriteSMSMode=%q, want ignore (default)", rep.WriteSMSMode)
		}
		if rep.Recommendation != "wireless" {
			t.Fatalf("Recommendation=%q, want wireless (summary=%q)", rep.Recommendation, rep.Summary)
		}
	})

	t.Run("MMS-heavy phone recommends usb", func(t *testing.T) {
		phone := newFakePhone()
		phone.diskstatsOut = strings.Join([]string{
			"Data-Free: 100000000K / 200000000K total",
			`Package Names: ["com.google.android.apps.messaging", "com.android.providers.telephony"]`,
			`App Sizes: [100, 100]`,
			`App Data Sizes: [2000000000, 18000000000]`,
			`Cache Sizes: [0, 0]`,
		}, "\n")
		rep, err := newTestClient(phone).Doctor(ctx, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.Recommendation != "usb" {
			t.Fatalf("Recommendation=%q, want usb (summary=%q)", rep.Recommendation, rep.Summary)
		}
	})

	t.Run("blocked parts provider marks CanReadParts false and recommends wireless", func(t *testing.T) {
		phone := newFakePhone()
		phone.blockParts = true
		rep, err := newTestClient(phone).Doctor(ctx, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.CanReadParts || rep.Recommendation != "wireless" {
			t.Fatalf("got CanReadParts=%v Recommendation=%q, want false/wireless", rep.CanReadParts, rep.Recommendation)
		}
	})
}

// ----- Scan, Size Cache & LF Script Tests --------------------------------------------------------

func TestScanSizeCacheAndLFScripts(t *testing.T) {
	ctx := context.Background()
	phone := newFakePhone()
	client := newTestClient(phone)
	dataDir := t.TempDir()

	var progressCalls int
	inv, err := client.Scan(ctx, "", "", dataDir, func(done, total int, line string) {
		progressCalls++
	})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if progressCalls == 0 {
		t.Fatal("expected progress callbacks")
	}
	if inv.SMSCount != 25 || inv.MMSCount != 6 {
		t.Fatalf("counts: sms=%d mms=%d, want 25/6", inv.SMSCount, inv.MMSCount)
	}
	// Prunable media parts: 2 (250k), 4 (350k), 7 (40k), 9 (200k), 10 (150k), 12 (0 missing), 13 (180k) = 7 parts, 1,170,000 bytes
	// Draft part 6 (500k) is excluded from ScanSummary totals!
	wantTotal := int64(250_000 + 350_000 + 40_000 + 200_000 + 150_000 + 0 + 180_000)
	if inv.AttachmentCount != 7 || inv.TotalBytes != wantTotal {
		t.Fatalf("attachments=%d bytes=%d, want 7/%d", inv.AttachmentCount, inv.TotalBytes, wantTotal)
	}
	if inv.ThreadNames[1] != "Mom" || inv.ThreadNames[2] != "Mom, Dad, Sis" || inv.ThreadNames[3] != "(555) 987-0000" {
		t.Fatalf("unexpected thread names: %+v", inv.ThreadNames)
	}
	// Check group flag on thread 2
	var foundGroup bool
	for _, c := range inv.Convs {
		if c.ThreadID == 2 && c.Group {
			foundGroup = true
		}
	}
	if !foundGroup {
		t.Fatalf("expected thread 2 to be marked Group=true in Convs: %+v", inv.Convs)
	}
	// Verify every pushed remote script/ID list was strictly LF-only (ZERO '\r' bytes)
	if len(phone.pushedFiles) == 0 {
		t.Fatal("expected remote scripts to be pushed during measurement")
	}
	for remotePath, content := range phone.pushedFiles {
		if bytes.ContainsRune(content, '\r') {
			t.Fatalf("pushed remote file %s contains CR (\\r): %q", remotePath, string(content))
		}
	}
	// Verify remote temp dir cleaned up
	if phone.remoteExists {
		t.Fatal("expected /data/local/tmp/msgprune to be cleaned up after Scan")
	}

	// Verify usb-scan.json persisted and LoadScan round-trips Parts and ThreadNames
	reloaded, err := LoadScan(dataDir)
	if err != nil {
		t.Fatalf("LoadScan failed: %v", err)
	}
	if len(reloaded.Parts) != len(inv.Parts) || reloaded.ThreadNames[1] != "Mom" {
		t.Fatalf("LoadScan mismatch: parts=%d/%d names=%+v", len(reloaded.Parts), len(inv.Parts), reloaded.ThreadNames)
	}

	// Second scan should hit usb-sizes.json cache and push ZERO size scripts!
	phone.pushedFiles = map[string][]byte{}
	inv2, err := client.Scan(ctx, "", "", dataDir, nil)
	if err != nil {
		t.Fatalf("second Scan failed: %v", err)
	}
	if len(phone.pushedFiles) != 0 {
		t.Fatalf("expected 0 pushed files on cached second scan, got %d", len(phone.pushedFiles))
	}
	if inv2.TotalBytes != wantTotal {
		t.Fatalf("cached TotalBytes=%d, want %d", inv2.TotalBytes, wantTotal)
	}

	// Corrupt usb-sizes.json with malformed entries and confirm clean recovery
	badCache := `{"2":[1,"image/jpeg",true],"4":[2,"video/mp4",-5],"9":"oops"}`
	if err := os.WriteFile(sizeCachePath(dataDir), []byte(badCache), 0o600); err != nil {
		t.Fatal(err)
	}
	inv3, err := client.Scan(ctx, "", "", dataDir, nil)
	if err != nil {
		t.Fatalf("Scan after corrupt cache failed: %v", err)
	}
	if inv3.TotalBytes != wantTotal {
		t.Fatalf("recovered TotalBytes=%d, want %d", inv3.TotalBytes, wantTotal)
	}
}

// ----- Preview & Safety Exclusion Tests ----------------------------------------------------------

func TestPreviewFiltersAndExclusions(t *testing.T) {
	ts := func(day string) int64 {
		tm, _ := time.Parse("2006-01-02", day)
		return tm.Unix()
	}
	inv := &ScanSummary{
		ThreadNames: map[int]string{1: "Mom", 2: "Group"},
		Parts: []Part{
			// Protected parts that must NEVER match:
			{ID: 1, MID: 1, ThreadID: 1, DateUnix: ts("2016-01-01"), MsgBox: 1, CT: "text/plain", Size: 500_000, Category: "image"},       // forged category!
			{ID: 2, MID: 1, ThreadID: 1, DateUnix: ts("2016-01-01"), MsgBox: 1, CT: "application/smil", Size: 500_000, Category: "other"}, // forged category!
			{ID: 3, MID: 1, ThreadID: 1, DateUnix: ts("2016-01-01"), MsgBox: 1, CT: "image/jpeg", CL: PlaceholderPrefix + "1_9.txt", Size: 500_000, Category: "image"},
			{ID: 4, MID: 2, ThreadID: 1, DateUnix: ts("2015-01-01"), MsgBox: 3, CT: "image/jpeg", Size: 500_000, Category: "image"}, // draft
			{ID: 5, MID: 3, ThreadID: 1, DateUnix: ts("2015-02-01"), MsgBox: 4, CT: "video/mp4", Size: 500_000, Category: "video"},  // outbox
			{ID: 6, MID: 4, ThreadID: 1, DateUnix: ts("2015-03-01"), MsgBox: 5, CT: "image/jpeg", Size: 500_000, Category: "image"}, // failed
			{ID: 7, MID: 5, ThreadID: 1, DateUnix: ts("2016-02-01"), MsgBox: 1, CT: "image/jpeg", Size: 0, Category: "image"},       // missing file (0 bytes)
			// Eligible parts:
			{ID: 10, MID: 10, ThreadID: 1, DateUnix: ts("2016-06-01"), MsgBox: 1, CT: "image/jpeg", Size: 200_000, Category: "image"},
			{ID: 11, MID: 10, ThreadID: 1, DateUnix: ts("2016-06-01"), MsgBox: 1, CT: "image/jpeg", Size: 150_000, Category: "image"},
			{ID: 12, MID: 11, ThreadID: 2, DateUnix: ts("2019-06-01"), MsgBox: 2, CT: "video/mp4", Size: 800_000, Category: "video"},
			{ID: 13, MID: 12, ThreadID: 2, DateUnix: ts("2022-06-01"), MsgBox: 1, CT: "image/png", Size: 50_000, Category: "image"},
		},
	}

	// Default filter (Types nil -> all media, MinSize 100k): matches 10, 11, 12 only!
	p := Preview(inv, Filters{MinSize: 100_000})
	if p.Count != 3 || p.Messages != 2 || p.Bytes != 1_150_000 {
		t.Fatalf("default preview = %+v, want count=3 msgs=2 bytes=1150000", p)
	}

	// Limit=1 takes oldest WHOLE message (MID 10 has 2 parts -> both kept!)
	pLim := Preview(inv, Filters{MinSize: 100_000, Limit: 1})
	if pLim.Count != 2 || pLim.Messages != 1 || pLim.Bytes != 350_000 {
		t.Fatalf("whole-message limit preview = %+v, want count=2 msgs=1 bytes=350000", pLim)
	}

	// Before + OnlyThreads + Types
	cutoff, _ := time.Parse("2006-01-02", "2020-01-01")
	pFilt := Preview(inv, Filters{
		Types:       map[string]bool{"video": true, "text": true}, // "text" still blocked
		Before:      cutoff,
		OnlyThreads: map[int]bool{2: true},
	})
	if pFilt.Count != 1 || pFilt.Bytes != 800_000 {
		t.Fatalf("filtered preview = %+v, want count=1 bytes=800000", pFilt)
	}

	// SkipThreads
	pSkip := Preview(inv, Filters{MinSize: 100_000, SkipThreads: map[int]bool{1: true}})
	if pSkip.Count != 1 || pSkip.Bytes != 800_000 {
		t.Fatalf("skip preview = %+v, want count=1 bytes=800000", pSkip)
	}
}

// ----- Prune Tests (Canary Pass, SHA-256 Backup, WRITE_SMS Restore, Canary Fail, UID Fallback) ---

func TestPruneCanaryPassBackupSHA256AndWriteSMSRestore(t *testing.T) {
	ctx := context.Background()
	phone := newFakePhone()
	client := newTestClient(phone)
	dataDir := t.TempDir()
	backupDir := filepath.Join(t.TempDir(), "backups")

	// Snapshot original SHA-256 hashes of every binary part.
	origSHA := map[int]string{}
	for pid, pr := range phone.parts {
		if pr.Data != nil {
			sum := sha256.Sum256(pr.Data)
			origSHA[pid] = hex.EncodeToString(sum[:])
		}
	}

	inv, err := client.Scan(ctx, "", "", dataDir, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	phone.pushedFiles = map[string][]byte{} // reset to check prune scripts specifically

	res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
		Backup:      true,
		BackupDir:   backupDir,
		Placeholder: true,
	})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}

	// Expected pruned parts >= 100KB in inbox/sent: 2 (250k), 9 (200k), 10 (150k), 4 (350k), 13 (180k) = 5 parts across 4 messages
	wantDeleted := map[int]bool{2: true, 4: true, 9: true, 10: true, 13: true}
	if res.Deleted != 5 || res.Messages != 4 || res.Failed != 0 || res.Saved != 5 {
		t.Fatalf("unexpected PruneResult: %+v", res)
	}
	if res.Bytes != 250_000+350_000+200_000+150_000+180_000 {
		t.Fatalf("unexpected res.Bytes=%d", res.Bytes)
	}

	// 1. Exactly the expected parts are gone; text/SMIL/draft/tiny/placeholder untouched!
	for pid := range wantDeleted {
		if _, exists := phone.parts[pid]; exists {
			t.Fatalf("expected part %d to be deleted", pid)
		}
	}
	for _, keepID := range []int{1, 3, 5, 6, 7, 8, 11, 12} {
		if _, exists := phone.parts[keepID]; !exists {
			t.Fatalf("protected/unmatched part %d was unexpectedly deleted!", keepID)
		}
	}

	// 2. Placeholders inserted for all 4 pruned messages (MIDs 1, 2, 5, 6)
	phByMID := map[int]string{}
	for _, pr := range phone.parts {
		if strings.HasPrefix(pr.CL, PlaceholderPrefix) && pr.ID >= 100 {
			phByMID[pr.MID] = pr.Text
		}
	}
	if len(phByMID) != 4 {
		t.Fatalf("expected 4 new placeholders, got %d: %+v", len(phByMID), phByMID)
	}
	if phByMID[5] != "[2 photos removed to save space - 350 KB]" {
		t.Fatalf("unexpected multi-photo placeholder: %q", phByMID[5])
	}

	// 3. Single-row delete URIs ONLY (never bulk --where delete)
	if len(phone.deleteWhere) != 0 {
		t.Fatalf("delete must NEVER use --where, got: %v", phone.deleteWhere)
	}
	for _, u := range phone.deleteURIs {
		if !strings.HasPrefix(u, "content://mms/part/") || len(strings.TrimPrefix(u, "content://mms/part/")) == 0 {
			t.Fatalf("non-single-row delete URI: %q", u)
		}
	}

	// 4. All pushed prune scripts are strictly LF-only and remote dir is cleaned up
	if len(phone.pushedFiles) == 0 {
		t.Fatal("expected pushed scripts during prune")
	}
	for remotePath, content := range phone.pushedFiles {
		if bytes.ContainsRune(content, '\r') {
			t.Fatalf("pushed prune script %s contains CR (\\r)", remotePath)
		}
	}
	if phone.remoteExists {
		t.Fatal("expected /data/local/tmp/msgprune cleaned up after prune")
	}

	// 5. Backups verified in index.csv with exact SHA-256 and zero leftover .partial files
	idxFile, err := os.Open(filepath.Join(backupDir, "index.csv"))
	if err != nil {
		t.Fatalf("open index.csv: %v", err)
	}
	defer idxFile.Close()
	recs, err := csv.NewReader(idxFile).ReadAll()
	if err != nil {
		t.Fatalf("read index.csv: %v", err)
	}
	if len(recs) != 6 { // header + 5 parts
		t.Fatalf("index.csv rows=%d, want 6", len(recs))
	}
	header := recs[0]
	colIdx := map[string]int{}
	for i, c := range header {
		colIdx[c] = i
	}
	seenBackups := map[int]bool{}
	for _, rec := range recs[1:] {
		pid, _ := strconv.Atoi(rec[colIdx["part_id"]])
		seenBackups[pid] = true
		gotSHA := rec[colIdx["sha256"]]
		if gotSHA != origSHA[pid] {
			t.Fatalf("part %d sha256 mismatch: index=%s orig=%s", pid, gotSHA, origSHA[pid])
		}
		fileBytes, err := os.ReadFile(filepath.Join(backupDir, filepath.FromSlash(rec[colIdx["file"]])))
		if err != nil {
			t.Fatalf("read backup file for part %d: %v", pid, err)
		}
		sum := sha256.Sum256(fileBytes)
		if hex.EncodeToString(sum[:]) != origSHA[pid] {
			t.Fatalf("backup file bytes for part %d don't match original SHA-256", pid)
		}
	}
	if len(seenBackups) != 5 {
		t.Fatalf("backed up %d parts, want 5", len(seenBackups))
	}
	_ = filepath.WalkDir(backupDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".partial") {
			t.Fatalf("leftover .partial file: %s", path)
		}
		return nil
	})

	// 6. WRITE_SMS app-op restored to default (empty in fakePhone)
	if phone.appopsPkg != "" || phone.appopsUID != "" {
		t.Fatalf("WRITE_SMS not restored: pkg=%q uid=%q", phone.appopsPkg, phone.appopsUID)
	}

	// 7. JSONL journal exists and contains required lifecycle events
	if res.Journal == "" {
		t.Fatal("expected non-empty Journal path")
	}
	jraw, err := os.ReadFile(res.Journal)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	events := map[string]int{}
	for _, ln := range strings.Split(strings.TrimSpace(string(jraw)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			t.Fatalf("invalid journal JSON line %q: %v", ln, err)
		}
		if ev, ok := m["event"].(string); ok {
			events[ev]++
		}
	}
	for _, wantEv := range []string{"run_start", "backed_up", "appops_before", "placeholder", "deleted", "appops_after", "run_end"} {
		if events[wantEv] == 0 {
			t.Fatalf("missing journal event %q in %+v", wantEv, events)
		}
	}
}

func TestPruneCanaryFailStopsAndRestoresWriteSMS(t *testing.T) {
	ctx := context.Background()
	phone := newFakePhone()
	phone.ignoreAppops = true // phone silently ignores writes even after --uid escalation
	client := newTestClient(phone)
	dataDir := t.TempDir()

	inv, err := client.Scan(ctx, "", "", dataDir, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	beforeParts := len(phone.parts)

	res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
		Backup:      false,
		Placeholder: true,
	})
	if err == nil || !strings.Contains(err.Error(), "first message") {
		t.Fatalf("expected canary abort error, got (%+v, %v)", res, err)
	}
	if res.Deleted != 0 {
		t.Fatalf("expected 0 deleted on canary failure, got %d", res.Deleted)
	}
	if len(phone.parts) != beforeParts {
		t.Fatalf("expected phone parts unchanged (%d -> %d)", beforeParts, len(phone.parts))
	}
	// Canary blocked on placeholder for MID 1, so ZERO delete calls should have been made at all!
	if len(phone.deleteURIs) != 0 {
		t.Fatalf("expected 0 delete URIs when canary placeholder failed, got %v", phone.deleteURIs)
	}
	// Both package and --uid WRITE_SMS modes MUST be restored!
	if phone.appopsPkg != "" || phone.appopsUID != "" {
		t.Fatalf("WRITE_SMS not restored after canary fail: pkg=%q uid=%q", phone.appopsPkg, phone.appopsUID)
	}
	// Confirm --uid escalation actually happened before aborting
	var sawUIDAllow, sawUIDRestore bool
	for _, entry := range phone.appopsLog {
		if entry == "set --uid com.android.shell WRITE_SMS allow" {
			sawUIDAllow = true
		}
		if entry == "set --uid com.android.shell WRITE_SMS ignore" {
			sawUIDRestore = true
		}
	}
	if !sawUIDAllow || !sawUIDRestore {
		t.Fatalf("expected --uid allow and restore in appops log: %v", phone.appopsLog)
	}
	if phone.remoteExists {
		t.Fatal("expected remote dir cleaned up after canary fail")
	}
}

func TestPruneUIDModeFallbackSucceedsAndRestores(t *testing.T) {
	ctx := context.Background()
	phone := newFakePhone()
	phone.needsUIDMode = true // package mode ignored; --uid mode accepted!
	client := newTestClient(phone)
	dataDir := t.TempDir()

	inv, err := client.Scan(ctx, "", "", dataDir, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
		Backup:      false,
		Placeholder: false,
	})
	if err != nil {
		t.Fatalf("expected UID fallback prune to succeed, got %v", err)
	}
	if res.Deleted != 5 || res.Failed != 0 {
		t.Fatalf("unexpected PruneResult: %+v", res)
	}
	if phone.appopsPkg != "" || phone.appopsUID != "" {
		t.Fatalf("WRITE_SMS not restored after UID fallback: pkg=%q uid=%q", phone.appopsPkg, phone.appopsUID)
	}
}

func TestPruneBackupSafetyChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("enforces 5GB free space before touching phone", func(t *testing.T) {
		phone := newFakePhone()
		client := newTestClient(phone)
		client.FreeSpace = func(string) (uint64, error) {
			return minFreeAfterBackup + 1000, nil // less than minFree + needed
		}
		dataDir := t.TempDir()
		inv, err := client.Scan(ctx, "", "", dataDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
			Backup:    true,
			BackupDir: filepath.Join(t.TempDir(), "b"),
		})
		if err == nil || !strings.Contains(err.Error(), "not enough free space") {
			t.Fatalf("expected free space error, got %v", err)
		}
		if len(phone.deleteURIs) != 0 {
			t.Fatalf("phone must not be touched when disk is full: %v", phone.deleteURIs)
		}
	})

	t.Run("ErrUnsupported free space check skips gracefully", func(t *testing.T) {
		phone := newFakePhone()
		client := newTestClient(phone)
		client.FreeSpace = func(string) (uint64, error) {
			return 0, errors.ErrUnsupported
		}
		dataDir := t.TempDir()
		inv, err := client.Scan(ctx, "", "", dataDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000, Limit: 1}, PruneOpts{
			Backup:    true,
			BackupDir: filepath.Join(t.TempDir(), "b"),
		})
		if err != nil || res.Deleted != 1 || res.Saved != 1 {
			t.Fatalf("expected graceful skip on ErrUnsupported, got (%+v, %v)", res, err)
		}
	})

	t.Run("part whose backup fails is NEVER deleted", func(t *testing.T) {
		phone := newFakePhone()
		phone.corruptReadID[2] = true // part 2 (MID 1) fails backup read
		client := newTestClient(phone)
		dataDir := t.TempDir()
		inv, err := client.Scan(ctx, "", "", dataDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
			Backup:    true,
			BackupDir: filepath.Join(t.TempDir(), "b"),
		})
		if err != nil {
			t.Fatalf("Prune failed: %v", err)
		}
		if _, exists := phone.parts[2]; !exists {
			t.Fatal("part 2 failed backup and MUST remain on phone!")
		}
		if res.Saved != 4 || res.Deleted != 4 || res.Failed != 1 {
			t.Fatalf("got %+v, want Saved=4 Deleted=4 Failed=1", res)
		}
	})
}

func TestPruneContextCancelRestoresWriteSMS(t *testing.T) {
	t.Run("cancel after canary stops remaining batches and restores WRITE_SMS", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		phone := newFakePhone()
		client := newTestClient(phone)
		dataDir := t.TempDir()

		inv, err := client.Scan(context.Background(), "", "", dataDir, nil)
		if err != nil {
			t.Fatal(err)
		}

		res, err := client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
			Backup:      false,
			Placeholder: false,
			OnProgress: func(done, total int, line string) {
				if done >= 1 {
					cancel()
				}
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if res.Deleted != 1 {
			t.Fatalf("expected 1 canary part deleted before cancel, got %d", res.Deleted)
		}
		if phone.appopsPkg != "" || phone.appopsUID != "" {
			t.Fatalf("WRITE_SMS must be restored even on cancel: pkg=%q uid=%q", phone.appopsPkg, phone.appopsUID)
		}
		if phone.remoteExists {
			t.Fatal("remote dir must be cleaned up even on cancel")
		}
	})

	t.Run("cancel mid-delete still restores WRITE_SMS and cleans remote dir", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		phone := newFakePhone()
		phone.onDeleteHook = func(pid int) {
			if pid == 2 {
				cancel()
			}
		}
		client := newTestClient(phone)
		dataDir := t.TempDir()

		inv, err := client.Scan(context.Background(), "", "", dataDir, nil)
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.Prune(ctx, "", "", dataDir, inv, Filters{MinSize: 100_000}, PruneOpts{
			Backup:      false,
			Placeholder: false,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if phone.appopsPkg != "" || phone.appopsUID != "" {
			t.Fatalf("WRITE_SMS must be restored mid-delete: pkg=%q uid=%q", phone.appopsPkg, phone.appopsUID)
		}
		if phone.remoteExists {
			t.Fatal("remote dir must be cleaned up mid-delete")
		}
	})
}
