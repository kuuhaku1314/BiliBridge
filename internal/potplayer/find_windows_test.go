package potplayer

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestFindExeUsesOpenWithRegistration(t *testing.T) {
	dir := t.TempDir()
	portable := filepath.Join(dir, "Portable Players.exe archive", exeName)
	if err := os.MkdirAll(filepath.Dir(portable), 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "PotPlayerMini.exe")
	for _, file := range []string{old, portable} {
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	path, err := findExe(func(root registry.Key, key, name string) string {
		if root == registry.CLASSES_ROOT && name == "" {
			switch key {
			case `potplayer\shell\open\command`:
				return `"` + old + `" "%1"`
			case `Applications\PotPlayerMini64.exe\shell\open\command`:
				return `"` + portable + `" "%1"`
			}
		}
		return ""
	}, func(string) string { return "" })
	if err != nil || path != portable {
		t.Fatalf("FindExe returned %q, %v; want %q", path, err, portable)
	}
}

func TestFindExeUsesDefaultVideoPlayer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ProgramFiles", dir)
	t.Setenv("ProgramFiles(x86)", dir)
	for _, name := range []string{exeName, "OtherPlayer.exe"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	want := filepath.Join(dir, exeName)
	got, err := findExe(func(registry.Key, string, string) string { return "" }, func(ext string) string {
		if ext == ".mkv" {
			return want
		}
		return filepath.Join(dir, "OtherPlayer.exe")
	})
	if err != nil || got != want {
		t.Fatalf("found %q, %v; want %q", got, err, want)
	}
}
