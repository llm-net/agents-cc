package sitefiles

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDirDefaultsToRepoWebsite(t *testing.T) {
	t.Setenv(Env, "")
	root := firmwareRoot()
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("固件模块根 %q 下没有 go.mod: %v", root, err)
	}
	if got, want := Dir(), filepath.Join(root, "..", "website", "public"); got != want {
		t.Fatalf("Dir() = %q，期望 %q", got, want)
	}
}

func TestDirHonorsEnv(t *testing.T) {
	t.Setenv(Env, "/srv/mirror")
	if got := Path("updates", "firmware", "stable.json"); got != "/srv/mirror/updates/firmware/stable.json" {
		t.Fatalf("Path() = %q", got)
	}
}
