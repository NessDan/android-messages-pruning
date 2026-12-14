package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const runningFileName = "running.json"

type runningInstance struct {
	Port     int    `json:"port"`
	Key      string `json:"key"`
	Instance string `json:"instance"`
	PID      int    `json:"pid"`
}

func runningFilePath(dataDir string) string {
	return filepath.Join(dataDir, runningFileName)
}

// tryReuseRunningInstance checks `<dataDir>/running.json`, probes the live server, and if
// verified re-opens its authenticated URL in the browser.
func tryReuseRunningInstance(ctx context.Context, dataDir string, open func(string) error) (reused bool, url string) {
	data, err := os.ReadFile(runningFilePath(dataDir))
	if err != nil {
		return false, ""
	}
	var info runningInstance
	if err := json.Unmarshal(data, &info); err != nil {
		return false, ""
	}
	if info.Port <= 0 || info.Port > 65535 || info.Key == "" || info.Instance == "" {
		return false, ""
	}
	if !probeRunningInstance(ctx, info) {
		return false, ""
	}
	url = fmt.Sprintf("http://127.0.0.1:%d/#k=%s", info.Port, info.Key)
	if open != nil {
		_ = open(url)
	}
	return true, url
}

func probeRunningInstance(ctx context.Context, info runningInstance) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/api/state", info.Port), nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Msgprune-Key", info.Key)
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	var st struct {
		Instance string `json:"instance"`
	}
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		return false
	}
	return st.Instance != "" && st.Instance == info.Instance
}

func writeRunningInstance(dataDir string, info runningInstance) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := runningFilePath(dataDir)
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// removeRunningInstance deletes `<dataDir>/running.json` only if it still names this instance.
func removeRunningInstance(dataDir, instance string) {
	path := runningFilePath(dataDir)
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var info runningInstance
	if json.Unmarshal(data, &info) == nil && info.Instance != "" && info.Instance != instance {
		return
	}
	_ = os.Remove(path)
}
