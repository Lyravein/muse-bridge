// Package web embeds the Option A operator dashboard and packages the MV3
// Chrome extension into a deterministic zip archive served by /admin/extension.zip.
package web

import (
	"archive/zip"
	"bytes"
	"embed"
	"io/fs"
	"path"
	"sort"
	"time"
)

//go:embed all:dashboard
var dashboardFS embed.FS

//go:embed all:extension
var extensionFS embed.FS

// DashboardFS returns the static web console filesystem rooted at dashboard/.
func DashboardFS() (fs.FS, error) {
	return fs.Sub(dashboardFS, "dashboard")
}

// ExtensionZipBytes builds a deterministic ZIP archive containing the MV3
// Chrome extension files.
func ExtensionZipBytes() ([]byte, error) {
	sub, err := fs.Sub(extensionFS, "extension")
	if err != nil {
		return nil, err
	}

	var names []string
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		names = append(names, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fixedTime := time.Unix(0, 0).UTC()
	for _, name := range names {
		data, err := fs.ReadFile(sub, name)
		if err != nil {
			zw.Close()
			return nil, err
		}
		hdr := &zip.FileHeader{
			Name:     path.Clean(name),
			Method:   zip.Deflate,
			Modified: fixedTime,
		}
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			zw.Close()
			return nil, err
		}
		if _, err := w.Write(data); err != nil {
			zw.Close()
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
