package teetls

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A download key belongs to one configured origin, never to a task or
// a URL supplied by a poll reply. Only Egress receives these mounts.
func (e *Egress) loadDownloadKeys(dir string) error {
	keys := make(map[string]string)
	for name, v := range e.config.Vendors {
		if v.VideoFormat != "openai" {
			continue
		}
		if v.Auth != nil {
			keys[name] = e.upstreamKeys[name]
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, "teetls-video-"+name))
		key := strings.TrimSpace(string(data))
		if err != nil || key == "" || strings.IndexFunc(key, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
			return fmt.Errorf("missing or invalid video download key for %s", name)
		}
		keys[name] = key
	}
	e.downloadKeys = keys
	return nil
}
