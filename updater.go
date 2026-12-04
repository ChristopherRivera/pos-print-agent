package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type UpdateCheckResult struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	DownloadURL     string `json:"download_url,omitempty"`
	Notes           string `json:"notes,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	Error           string `json:"error,omitempty"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Version string        `json:"version"`
	HTMLURL string        `json:"html_url"`
	URL     string        `json:"url"`
	Body    string        `json:"body"`
	Notes   string        `json:"notes"`
	Assets  []githubAsset `json:"assets"`
}

func parseSemver(v string) [3]int {
	clean := strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(clean, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		numStr := strings.SplitN(parts[i], "-", 2)[0]
		n, _ := strconv.Atoi(numStr)
		out[i] = n
	}
	return out
}

func isNewerVersion(latest, current string) bool {
	a := parseSemver(latest)
	b := parseSemver(current)
	for i := 0; i < 3; i++ {
		if a[i] > b[i] {
			return true
		}
		if a[i] < b[i] {
			return false
		}
	}
	return false
}

func githubAuthToken() string {
	if tok := strings.TrimSpace(os.Getenv("OPTICA_PRINT_GITHUB_TOKEN")); tok != "" {
		return tok
	}
	return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
}

func pickPlatformAssetURL(assets []githubAsset) string {
	var targetHint string
	switch runtime.GOOS {
	case "windows":
		targetHint = "windows"
	case "linux":
		targetHint = "linux"
	case "darwin":
		if runtime.GOARCH == "arm64" {
			targetHint = "arm64"
		} else {
			targetHint = "macos_amd64"
		}
	}

	for _, a := range assets {
		lower := strings.ToLower(a.Name)
		if targetHint != "" && strings.Contains(lower, targetHint) {
			return a.BrowserDownloadURL
		}
	}
	if runtime.GOOS == "windows" {
		for _, a := range assets {
			if strings.HasSuffix(strings.ToLower(a.Name), ".exe") {
				return a.BrowserDownloadURL
			}
		}
	}
	return ""
}

func checkForUpdates(customURL string) UpdateCheckResult {
	targetURL := strings.TrimSpace(customURL)
	if targetURL == "" {
		targetURL = strings.TrimSpace(os.Getenv("OPTICA_PRINT_UPDATE_URL"))
	}
	if targetURL == "" {
		targetURL = getAgentConfig().UpdateURL
	}
	if targetURL == "" {
		targetURL = defaultGitHubUpdateURL
	}

	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest("GET", targetURL, nil)
	if err != nil {
		return UpdateCheckResult{CurrentVersion: appVersion, Error: err.Error()}
	}
	req.Header.Set("User-Agent", "OpticaPrint/"+appVersion)
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok := githubAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := client.Do(req)
	if err != nil {
		return UpdateCheckResult{
			CurrentVersion: appVersion,
			Error:          fmt.Sprintf("No se pudo conectar con GitHub: %v", err),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return UpdateCheckResult{
			CurrentVersion: appVersion,
			Error:          fmt.Sprintf("GitHub respondió HTTP %d", resp.StatusCode),
		}
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return UpdateCheckResult{
			CurrentVersion: appVersion,
			Error:          fmt.Sprintf("Respuesta inválida: %v", err),
		}
	}

	latest := rel.Version
	if latest == "" {
		latest = rel.TagName
	}
	latest = strings.TrimPrefix(strings.TrimSpace(latest), "v")

	dlURL := rel.URL
	if dlURL == "" {
		dlURL = pickPlatformAssetURL(rel.Assets)
	}

	notes := rel.Notes
	if notes == "" {
		notes = rel.Body
	}

	return UpdateCheckResult{
		CurrentVersion:  appVersion,
		LatestVersion:   latest,
		UpdateAvailable: latest != "" && isNewerVersion(latest, appVersion),
		DownloadURL:     dlURL,
		Notes:           notes,
		ReleaseURL:      rel.HTMLURL,
	}
}

func applySelfUpdate(downloadURL string) error {
	if strings.TrimSpace(downloadURL) == "" {
		return fmt.Errorf("no se encontró URL de descarga del binario para %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	exePath, err := os.Executable()
	if err != nil {
		return err
	}

	tmpPath := exePath + ".new"
	oldPath := exePath + ".old"

	client := &http.Client{Timeout: 90 * time.Second}
	req, err := http.NewRequest("GET", downloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "OpticaPrint/"+appVersion)
	if tok := githubAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("error descargando binario: HTTP %d", resp.StatusCode)
	}

	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	out.Close()

	_ = os.Remove(oldPath)
	if err := os.Rename(exePath, oldPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("no se pudo renombrar ejecutable actual: %w", err)
	}
	if err := os.Rename(tmpPath, exePath); err != nil {
		_ = os.Rename(oldPath, exePath)
		return err
	}

	cmd := exec.Command(exePath, os.Args[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("actualizado pero falló el reinicio automático: %w", err)
	}
	os.Exit(0)
	return nil
}
