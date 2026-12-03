package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegisterAntigravityMCPKeepsOtherServers(t *testing.T) {
	home := t.TempDir()
	if checkAntigravityMCP(home).Registered {
		t.Fatal("registered before any config exists")
	}
	path := antigravityMCPPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"other":{"command":"x"}}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := registerAntigravityMCP(home); err != nil {
		t.Fatal(err)
	}
	if !checkAntigravityMCP(home).Registered {
		t.Error("not registered after registerAntigravityMCP")
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"other"`) {
		t.Errorf("lost the other server: %s", data)
	}
}
