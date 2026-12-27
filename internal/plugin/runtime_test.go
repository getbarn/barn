package plugin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestRecordingFSAlwaysMapsLegacyConfigToBarnConfig(t *testing.T) {
	t.Run("prefers barn.toml over laneway.toml when both exist", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "laneway.toml"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "barn.toml"), []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		rfs := newRecordingFS(dir)
		f, err := rfs.Open("laneway.toml")
		if err != nil {
			t.Fatalf("Open(laneway.toml): %v", err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "new" {
			t.Fatalf("read %q, want barn.toml content %q", got, "new")
		}
		if !unchanged(rfs.recorded()) {
			t.Fatal("recorded reads reported changed before barn.toml was edited")
		}
		if err := os.WriteFile(filepath.Join(dir, "barn.toml"), []byte("updated-content"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unchanged(rfs.recorded()) {
			t.Fatal("recorded reads did not invalidate after barn.toml changed")
		}
	})

	t.Run("ignores laneway.toml when barn.toml is absent and invalidates when barn.toml appears", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "laneway.toml"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		rfs := newRecordingFS(dir)
		if _, err := rfs.Open("laneway.toml"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Open(laneway.toml) = %v, want fs.ErrNotExist", err)
		}
		if !unchanged(rfs.recorded()) {
			t.Fatal("recorded reads reported changed before barn.toml was created")
		}
		if err := os.WriteFile(filepath.Join(dir, "barn.toml"), []byte("created"), 0o644); err != nil {
			t.Fatal(err)
		}
		if unchanged(rfs.recorded()) {
			t.Fatal("recorded reads did not invalidate after barn.toml was created")
		}
	})

	t.Run("maps laneway.local.toml to barn.local.toml", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "barn.local.toml"), []byte("local"), 0o644); err != nil {
			t.Fatal(err)
		}
		rfs := newRecordingFS(dir)
		f, err := rfs.Open("laneway.local.toml")
		if err != nil {
			t.Fatalf("Open(laneway.local.toml): %v", err)
		}
		defer f.Close()
		got, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "local" {
			t.Fatalf("read %q, want %q", got, "local")
		}
	})
}
