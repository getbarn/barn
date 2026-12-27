package e2e

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getbarn/barn/internal/gitfixture"
	"github.com/getbarn/barn/internal/testkit"
)

func TestBarnVersionSaysItIsADevelopmentBuildWhenNoVersionWasStampedIn(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	res := d.MustRunCLI(gitfixture.TempDir(t), "version")
	if got := strings.TrimSpace(res.Stdout); got != "barn dev" {
		t.Fatalf("barn version printed %q, want %q", got, "barn dev")
	}
}

func TestBarnVersionPrintsTheVersionAReleaseBuildStampsIn(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the barn binary")
	}
	bin := filepath.Join(t.TempDir(), "barn")
	build := exec.Command("go", "build", "-o", bin,
		"-ldflags", "-X github.com/getbarn/barn/internal/cli.version=v1.2.3", "../cmd/barn")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building barn: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("barn version: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "barn v1.2.3" {
		t.Fatalf("barn version printed %q, want %q", got, "barn v1.2.3")
	}
}
