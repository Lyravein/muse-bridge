package web_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"strings"
	"testing"

	"muse-bridge/web"
)

func TestWebAssets_DashboardAndExtensionZip(t *testing.T) {
	dfs, err := web.DashboardFS()
	if err != nil {
		t.Fatalf("DashboardFS: %v", err)
	}
	indexBytes, err := fs.ReadFile(dfs, "index.html")
	if err != nil {
		t.Fatalf("read dashboard index.html: %v", err)
	}
	indexHTML := string(indexBytes)
	for _, want := range []string{
		"<html",
		"<title>",
		"<header",
		"<main",
		"Overview &amp; Akun",
		"Side Chats",
		"Log &amp; Tool Calls",
		"Galeri Gambar",
		"Tester &amp; Extension",
	} {
		if !strings.Contains(indexHTML, want) {
			t.Fatalf("dashboard index.html missing %q", want)
		}
	}
	if strings.Contains(indexHTML, "\u2014") {
		t.Fatalf("dashboard index.html contains forbidden em dash")
	}

	for _, asset := range []string{"style.css", "app.js"} {
		data, err := fs.ReadFile(dfs, asset)
		if err != nil {
			t.Fatalf("read dashboard %s: %v", asset, err)
		}
		if len(data) == 0 {
			t.Fatalf("dashboard %s is empty", asset)
		}
		if strings.Contains(string(data), "\u2014") {
			t.Fatalf("dashboard %s contains forbidden em dash", asset)
		}
	}

	zipBytes, err := web.ExtensionZipBytes()
	if err != nil {
		t.Fatalf("ExtensionZipBytes: %v", err)
	}
	zipBytes2, err := web.ExtensionZipBytes()
	if err != nil || !bytes.Equal(zipBytes, zipBytes2) {
		t.Fatalf("expected deterministic ExtensionZipBytes")
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}

	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		if strings.Contains(string(b), "\u2014") {
			t.Fatalf("extension file %s contains forbidden em dash", f.Name)
		}
		files[f.Name] = string(b)
	}

	for _, reqFile := range []string{"manifest.json", "background.js", "popup.html", "popup.js", "README.md"} {
		if _, ok := files[reqFile]; !ok {
			t.Fatalf("extension zip missing %s", reqFile)
		}
	}

	var manifest struct {
		ManifestVersion         int            `json:"manifest_version"`
		Permissions             []string       `json:"permissions"`
		HostPermissions         []string       `json:"host_permissions"`
		OptionalHostPermissions []string       `json:"optional_host_permissions"`
		Action                  map[string]any `json:"action"`
	}
	if err := json.Unmarshal([]byte(files["manifest.json"]), &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if manifest.ManifestVersion != 3 {
		t.Fatalf("manifest_version expected 3, got %d", manifest.ManifestVersion)
	}
	assertSliceEqual(t, "permissions", manifest.Permissions, []string{"cookies", "storage", "alarms"})
	assertSliceEqual(t, "host_permissions", manifest.HostPermissions, []string{"https://muse.ai/*"})
	assertSliceEqual(t, "optional_host_permissions", manifest.OptionalHostPermissions, []string{
		"https://*/*",
		"http://127.0.0.1/*",
		"http://localhost/*",
	})
	for _, p := range append(manifest.HostPermissions, manifest.OptionalHostPermissions...) {
		if p == "http://*/*" {
			t.Fatalf("manifest.json must not declare http://*/*")
		}
	}

	if gotPopup, _ := manifest.Action["default_popup"].(string); gotPopup != "popup.html" {
		t.Fatalf("manifest.json action.default_popup expected popup.html, got %q", gotPopup)
	}
	if !strings.Contains(files["background.js"], "chrome.permissions.onAdded") {
		t.Fatalf("background.js must handle chrome.permissions.onAdded for auto-sync after permission grant")
	}
	if !strings.Contains(files["popup.js"], "draftGatewayUrl") || !strings.Contains(files["popup.js"], "chrome.tabs.create") {
		t.Fatalf("popup.js must support draft saving and open-in-tab fallback")
	}
	for _, name := range []string{"background.js", "popup.js"} {
		src := files[name]
		if !strings.Contains(src, "isAllowedGatewayURL") || !strings.Contains(src, "127.0.0.1") || !strings.Contains(src, "localhost") {
			t.Fatalf("%s must enforce isAllowedGatewayURL for https or loopback only", name)
		}
	}
	if strings.Contains(files["popup.html"], "http://<ip>") {
		t.Fatalf("popup.html must not suggest insecure http://<ip>")
	}
}

func assertSliceEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s expected %v, got %v", label, want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s[%d] expected %q, got %q", label, i, want[i], got[i])
		}
	}
}
