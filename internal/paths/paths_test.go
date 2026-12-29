package paths

import (
	"path/filepath"
	"testing"
)

func TestPaths(t *testing.T) {
	home := filepath.Join("/", "home", "u")
	for got, want := range map[string]string{
		ConfigFileIn(home):              "/home/u/.config/leanproxy_servers.yaml",
		ConfigDir(home):                 "/home/u/.config/leanproxy",
		ConfigDir(home, "status"):       "/home/u/.config/leanproxy/status",
		StateDir(home):                  "/home/u/.leanproxy",
		StateDir(home, "logs", "a.log"): "/home/u/.leanproxy/logs/a.log",
	} {
		if got != filepath.FromSlash(want) {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestConfigFile(t *testing.T) {
	t.Setenv(ConfigEnv, "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "/profile")
	if got := ConfigFile(); got != ConfigFileIn("/profile") {
		t.Errorf("USERPROFILE: %s", got)
	}
	t.Setenv("HOME", "/home/u")
	if got := ConfigFile(); got != ConfigFileIn("/home/u") {
		t.Errorf("HOME: %s", got)
	}
	t.Setenv(ConfigEnv, "/etc/custom.yaml")
	if got := ConfigFile(); got != "/etc/custom.yaml" {
		t.Errorf("%s: %s", ConfigEnv, got)
	}
}

func TestHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	if got, err := Home(); err != nil || got != dir {
		t.Errorf("Home() = %s, %v", got, err)
	}
}
