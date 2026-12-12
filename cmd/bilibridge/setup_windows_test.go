package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"
)

func TestPlayerPathAndAlbumInstall(t *testing.T) {
	root := t.TempDir()
	t.Setenv("APPDATA", root)
	t.Setenv("LOCALAPPDATA", root)
	cfg, err := loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "便携播放器 64")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"PotPlayerMini.exe", "PotPlayerMini64.exe"} {
		cfg.PlayerPath = filepath.Join(dir, name)
		if err := os.WriteFile(cfg.PlayerPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if name == "PotPlayerMini.exe" {
			if _, err := cfg.playerExe(); err == nil {
				t.Fatal("accepted 32-bit player")
			}
		}
	}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	saved, err := loadConfig(false)
	if err != nil || saved != cfg {
		t.Fatalf("settings did not survive restart: %v", err)
	}
	exe, err := saved.playerExe()
	if err != nil || exe != cfg.PlayerPath {
		t.Fatalf("manual path ignored: %q %v", exe, err)
	}
	if err := installAlbumParser(exe); err != nil {
		t.Fatal(err)
	}
	if err := updateAlbums(saved, exe); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"Extension/Media/PlayParse/MediaPlayParse - BiliBridge.as",
		"Playlist/B站首页.dpl", "Playlist/我的收藏.dpl", "Playlist/我关注的直播.dpl"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	saved.PlayerPath = filepath.Join(root, "moved", "PotPlayerMini64.exe")
	if _, err := saved.playerExe(); err == nil {
		t.Fatal("a missing manual player silently switched to a different installation")
	}
}

func TestDesktopReleaseAndStartup(t *testing.T) {
	data, err := os.ReadFile("../../browser-extension/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct{ Version string }
	if err := json.Unmarshal(data, &manifest); err != nil || desktopTitle != "BiliBridge v"+manifest.Version {
		t.Fatal("tray and extension versions disagree")
	}
	if unsafe.Sizeof(uintptr(0)) == 8 && unsafe.Sizeof(openFileName{}) != 152 {
		t.Fatal("unexpected OPENFILENAMEW layout for Windows amd64")
	}
	path := `D:\我的软件\BiliBridge portable\bin\BiliBridgeDesktop.exe`
	got, err := startupCommand(path)
	if err != nil || got != `"`+path+`" -desktop` {
		t.Fatalf("unexpected startup command: %q %v", got, err)
	}
	if _, err := startupCommand(strings.Repeat("A", 260)); err == nil {
		t.Fatal("accepted an oversized startup command")
	}
}
