package media

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMedia_PathTraversalBlocked(t *testing.T) {
	m, err := NewManager(t.TempDir(), 7*24*time.Hour)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	for _, name := range []string{"../secret.txt", "a/b.png", "", "..", ".", "/etc/passwd", "..\\x.png"} {
		if _, err := m.ResolvePath(name); err == nil {
			t.Fatalf("ResolvePath(%q) returned nil error, want rejection", name)
		}
	}
}

func TestMedia_SaveListPruneAndPublicURL(t *testing.T) {
	dir := t.TempDir()
	m, err := NewManager(filepath.Join(dir, "media"), time.Hour)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	item, err := m.Save([]byte("png-bytes"), "image/png")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !strings.HasPrefix(item.Name, "img_") || !strings.HasSuffix(item.Name, ".png") {
		t.Fatalf("saved name = %q, want img_<hex>.png", item.Name)
	}
	if len(item.Name) != len("img_")+32+len(".png") {
		t.Fatalf("saved name %q lacks 16-byte (32-hex) entropy suffix", item.Name)
	}
	savedPath, err := m.ResolvePath(item.Name)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	if info, err := os.Stat(savedPath); err != nil {
		t.Fatalf("Stat saved media: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("saved media perm = %o, want 600", perm)
	}
	if item.MIME != "image/png" || item.Bytes != int64(len("png-bytes")) {
		t.Fatalf("item metadata wrong: %+v", item)
	}

	items, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Name != item.Name {
		t.Fatalf("List = %+v, want exactly %q", items, item.Name)
	}

	// Make the only file expired, add a fresh one, prune, expect 1 removed.
	oldPath, err := m.ResolvePath(item.Name)
	if err != nil {
		t.Fatalf("ResolvePath: %v", err)
	}
	stale := time.Now().Add(-2 * time.Hour)
	if err := setModTime(oldPath, stale); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if _, err := m.Save([]byte("fresh"), "image/png"); err != nil {
		t.Fatalf("Save fresh: %v", err)
	}
	removed, err := m.PruneExpired(time.Now())
	if err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if removed != 1 {
		t.Fatalf("PruneExpired removed %d, want 1", removed)
	}
	items, err = m.List()
	if err != nil {
		t.Fatalf("List after prune: %v", err)
	}
	if len(items) != 1 || !strings.HasPrefix(items[0].Name, "img_") {
		t.Fatalf("List after prune = %+v, want the fresh item only", items)
	}
}

func TestMedia_PublicURL(t *testing.T) {
	req := httptest.NewRequest("GET", "http://ignored.example/v1/media/img_abc.png", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Host", "proxy.example")

	if got := PublicURL(req, "", "img_abc.png"); got != "https://proxy.example/v1/media/img_abc.png" {
		t.Fatalf("PublicURL from headers = %q", got)
	}
	if got := PublicURL(req, "http://static.example", "img_abc.png"); got != "http://static.example/v1/media/img_abc.png" {
		t.Fatalf("PublicURL with publicBase = %q", got)
	}
}

func TestMedia_Delete(t *testing.T) {
	m, err := NewManager(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	item, err := m.Save([]byte("x"), "image/png")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := m.Delete(item.Name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := m.ResolvePath(item.Name); err == nil {
		t.Fatal("ResolvePath after Delete returned nil error, want not-found")
	}
}

func setModTime(path string, when time.Time) error {
	return os.Chtimes(path, when, when)
}
