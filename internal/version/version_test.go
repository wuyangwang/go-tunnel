package version

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestGUIVersionMatchesSharedVersion(t *testing.T) {
	path := filepath.Join("..", "..", "cmd", "client-gui", "mygo.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Version != Version {
		t.Errorf("mygo.json version=%q, want %q", cfg.Version, Version)
	}
}
