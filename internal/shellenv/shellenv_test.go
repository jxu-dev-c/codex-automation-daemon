package shellenv

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCaptureReadsZshrcEachTime(t *testing.T) {
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("zsh not available")
	}
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("ZDOTDIR", dir)
	rc := filepath.Join(dir, ".zshrc")

	_ = os.WriteFile(rc, []byte("echo noise from zshrc\nexport CAD_TEST_VAR=one\n"), 0o644)
	env, err := Capture(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "CAD_TEST_VAR=one") {
		t.Fatalf("first capture missing var")
	}

	_ = os.WriteFile(rc, []byte("export CAD_TEST_VAR=two\nexport CAD_NEW_VAR=added\n"), 0o644)
	env, err = Capture(10 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "CAD_TEST_VAR=two") || !slices.Contains(env, "CAD_NEW_VAR=added") {
		t.Fatalf("edited .zshrc not picked up")
	}
}

func TestMerge(t *testing.T) {
	got := Merge([]string{"PATH=/usr/bin", "HOME=/h"}, "PATH=/opt/bin:/usr/bin", "X=1")
	want := []string{"PATH=/opt/bin:/usr/bin", "HOME=/h", "X=1"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}
