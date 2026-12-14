//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func openBrowserNative(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}

func openFolderNative(dir string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", dir).Start()
	}
	return exec.Command("xdg-open", dir).Start()
}

func revealFolderNative(dir string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", "-R", dir).Start()
	}
	return exec.Command("xdg-open", filepath.Dir(dir)).Start()
}

func pickFolderNative(ctx context.Context) (string, bool, error) {
	if runtime.GOOS == "darwin" {
		cmd := exec.CommandContext(ctx, "osascript", "-e", `POSIX path of (choose folder with prompt "Choose backup folder for msgprune")`)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			errText := stderr.String()
			if strings.Contains(errText, "User canceled") || strings.Contains(errText, "(-128)") {
				return "", true, nil
			}
			return "", false, fmt.Errorf("couldn't open the folder picker: %w", err)
		}
		chosen := strings.TrimSpace(stdout.String())
		if len(chosen) > 1 {
			chosen = strings.TrimRight(chosen, "/")
		}
		if chosen == "" {
			return "", true, nil
		}
		return chosen, false, nil
	}

	if zenity, err := exec.LookPath("zenity"); err == nil {
		cmd := exec.CommandContext(ctx, zenity, "--file-selection", "--directory", "--title=Choose backup folder for msgprune")
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && (exitErr.ExitCode() == 1 || exitErr.ExitCode() == 5) {
				return "", true, nil
			}
			return "", false, fmt.Errorf("couldn't open the folder picker: %w", err)
		}
		chosen := strings.TrimSpace(string(out))
		if chosen == "" {
			return "", true, nil
		}
		return chosen, false, nil
	}

	if kdialog, err := exec.LookPath("kdialog"); err == nil {
		home, _ := os.UserHomeDir()
		if home == "" {
			home = "."
		}
		cmd := exec.CommandContext(ctx, kdialog, "--getexistingdirectory", home, "--title", "Choose backup folder for msgprune")
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				return "", true, nil
			}
			return "", false, fmt.Errorf("couldn't open the folder picker: %w", err)
		}
		chosen := strings.TrimSpace(string(out))
		if chosen == "" {
			return "", true, nil
		}
		return chosen, false, nil
	}

	return "", false, errors.New("No native folder picker (zenity or kdialog) is installed; type the folder path directly.")
}
