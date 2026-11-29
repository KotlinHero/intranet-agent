package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDefaultsToNative(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	writeConfig(t, path, `{
		"portal": "https://intranet.example.com",
		"agentId": "3f9c21ab",
		"sshKeyPath": "C:/ProgramData/intranet-agent/id_ed25519"
	}`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SSHMode != SSHModeNative {
		t.Fatalf("SSHMode = %q", cfg.SSHMode)
	}
	want := filepath.Join(dir, "known_hosts")
	if cfg.KnownHostsPath != want {
		t.Fatalf("KnownHostsPath = %q, want %q", cfg.KnownHostsPath, want)
	}
}

func TestLoadExternalRequiresSSHPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	writeConfig(t, path, `{
		"portal": "https://intranet.example.com",
		"agentId": "3f9c21ab",
		"sshMode": "external",
		"sshKeyPath": "C:/ProgramData/intranet-agent/id_ed25519"
	}`)

	if _, err := Load(path); err == nil {
		t.Fatal("external 模式缺少 sshPath 应该报错")
	}
}
