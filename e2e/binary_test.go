package e2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/client"
	"github.com/getbarn/barn/internal/gitfixture"
	"github.com/getbarn/barn/internal/testkit"
)

// TestBinary drives the compiled `barn` binary end to end: the daemon as a
// subprocess, and the CLI as separate processes talking to it over its socket.
func TestBinary(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the barn binary")
	}
	bin := testkit.BuildBinary(t)
	home := gitfixture.TempDir(t)
	runtimeDir, err := os.MkdirTemp("", "barn-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtimeDir) })
	env := append(os.Environ(), "HOME="+home, "XDG_RUNTIME_DIR="+runtimeDir, "XDG_STATE_HOME=")
	socket := filepath.Join(runtimeDir, "barn", "barn.sock")
	repo := gitfixture.New(t, "shop")

	startDaemon := func() *exec.Cmd {
		t.Helper()
		cmd := exec.Command(bin, "daemon", "--https-addr", "127.0.0.1:0", "--http-addr", "127.0.0.1:0")
		cmd.Env = env
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		waitForDaemon(t, socket)
		return cmd
	}
	stopDaemon := func(cmd *exec.Cmd) {
		t.Helper()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("daemon exited with %v after SIGTERM", err)
		}
		if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socket still exists after shutdown: %v", err)
		}
	}
	barn := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("barn %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	daemon := startDaemon()
	assertContains(t, barn(repo.Dir, "link"), `Linked Project "shop"`)
	stopDaemon(daemon)

	startDaemon()
	assertStatusRows(t, barn(home, "status"), [][2]string{{"shop", repo.Dir}})
}

func waitForDaemon(t *testing.T, socket string) {
	t.Helper()
	c := client.New(socket)
	testkit.WaitUntil(t, 10*time.Second, "the daemon to answer on "+socket, func() bool {
		_, err := c.Projects(context.Background())
		return err == nil
	})
}

func TestTheBarnBinaryCarriesNoFirstPartyPlugins(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}\t{{join .EmbedFiles \" \"}}", "../cmd/barn").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pkg, embedded, _ := strings.Cut(line, "\t")
		if strings.HasPrefix(pkg, "github.com/getbarn/plugins") || strings.HasPrefix(pkg, "github.com/lanewayhq/plugins") {
			t.Errorf("barn links %s, a first-party Plugin's code", pkg)
		}
		for _, f := range strings.Fields(embedded) {
			if strings.HasSuffix(f, ".wasm") || strings.HasSuffix(f, ".wasm.gz") || path.Base(f) == "plugin.json" || strings.HasSuffix(f, ".toml") {
				t.Errorf("barn embeds %s from %s, a Plugin's module or manifest", f, pkg)
			}
		}
	}
}
