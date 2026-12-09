// Package media manages generated image files with random capability-style
// filenames, retention-based pruning, and public URL derivation from either
// an explicit base URL or forwarded request headers.
package media

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MediaItem describes one stored media file.
type MediaItem struct {
	Name      string    `json:"name"`
	MIME      string    `json:"mime"`
	Bytes     int64     `json:"bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// Manager owns the media directory and enforces safe filenames.
type Manager struct {
	mu        sync.Mutex
	dir       string
	retention time.Duration
}

// namePattern allows only flat, shell-safe filenames.
var namePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// mimeExts maps supported MIME types to canonical file extensions.
var mimeExts = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// ErrNotFound is returned when a media name does not resolve.
var ErrNotFound = errors.New("media: not found")

// NewManager creates the media directory and returns a Manager. A retention
// of zero or less disables pruning.
func NewManager(mediaDir string, retention time.Duration) (*Manager, error) {
	if mediaDir == "" {
		mediaDir = "data/media"
	}
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		return nil, fmt.Errorf("media: create dir: %w", err)
	}
	return &Manager{dir: mediaDir, retention: retention}, nil
}

// Save writes data atomically under a fresh random img_<hex> name and
// returns the resulting MediaItem.
func (m *Manager) Save(data []byte, mime string) (MediaItem, error) {
	ext, ok := mimeExts[strings.ToLower(strings.TrimSpace(mime))]
	if !ok {
		return MediaItem{}, fmt.Errorf("media: unsupported mime %q", mime)
	}
	name, err := randomName(ext)
	if err != nil {
		return MediaItem{}, fmt.Errorf("media: generate name: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	path := filepath.Join(m.dir, name)
	tmp, err := os.CreateTemp(m.dir, ".media-*")
	if err != nil {
		return MediaItem{}, fmt.Errorf("media: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return MediaItem{}, fmt.Errorf("media: chmod temp: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return MediaItem{}, fmt.Errorf("media: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return MediaItem{}, fmt.Errorf("media: close temp: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return MediaItem{}, fmt.Errorf("media: rename %s: %w", name, err)
	}
	return MediaItem{
		Name:      name,
		MIME:      mime,
		Bytes:     int64(len(data)),
		CreatedAt: time.Now(),
	}, nil
}

// ResolvePath validates name against the safe-filename rules and returns the
// absolute path inside the media directory, or an error for anything that
// could escape it.
func (m *Manager) ResolvePath(name string) (string, error) {
	if name == "" || !namePattern.MatchString(name) ||
		strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("media: unsafe filename %q", name)
	}
	path := filepath.Join(m.dir, name)
	if filepath.Dir(path) != m.dir {
		return "", fmt.Errorf("media: unsafe filename %q", name)
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("media: stat %s: %w", name, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("media: unsafe filename %q", name)
	}
	return path, nil
}

// List returns stored media items, oldest first.
func (m *Manager) List() ([]MediaItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil, fmt.Errorf("media: list: %w", err)
	}
	var out []MediaItem
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if _, err := m.ResolvePath(e.Name()); err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, MediaItem{
			Name:      e.Name(),
			MIME:      mimeFromExt(filepath.Ext(e.Name())),
			Bytes:     info.Size(),
			CreatedAt: info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// Delete removes one media file by name.
func (m *Manager) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.ResolvePath(name)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("media: delete %s: %w", name, err)
	}
	return nil
}

// PruneExpired removes files older than the retention window and returns how
// many were deleted. now is injectable for tests.
func (m *Manager) PruneExpired(now time.Time) (int, error) {
	if m.retention <= 0 {
		return 0, nil
	}
	items, err := m.List()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, item := range items {
		if now.Sub(item.CreatedAt) <= m.retention {
			continue
		}
		if err := m.Delete(item.Name); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// PublicURL builds an externally fetchable /v1/media/ URL. publicBase wins
// when set; otherwise the scheme and host come from the request, honoring
// X-Forwarded-Proto for reverse proxies.
func PublicURL(r *http.Request, publicBase, filename string) string {
	path := "/v1/media/" + filename
	base := strings.TrimRight(strings.TrimSpace(publicBase), "/")
	if base != "" {
		return base + path
	}
	scheme := "http"
	host := ""
	if r != nil {
		// A reverse proxy sets X-Forwarded-Proto and Host headers; prefer
		// them over the inbound request line.
		if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			scheme = proto
		} else if r.TLS != nil {
			scheme = "https"
		}
		if h := strings.TrimSpace(r.Header.Get("Host")); h != "" {
			host = h
		} else {
			host = r.Host
		}
	}
	if host == "" {
		return path
	}
	return scheme + "://" + host + path
}

func randomName(ext string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "img_" + hex.EncodeToString(buf) + ext, nil
}

func mimeFromExt(ext string) string {
	for mime, e := range mimeExts {
		if e == ext {
			return mime
		}
	}
	return "application/octet-stream"
}
