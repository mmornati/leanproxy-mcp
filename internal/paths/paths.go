// Package paths is where LeanProxy's files live under the user's home:
//
//	~/.config/leanproxy_servers.yaml   the config file
//	~/.config/leanproxy/               tokens, pins, tool cache, status files
//	~/.leanproxy/                      logs, usage counters, quarantine, registry cache
package paths

import (
	"os"
	"os/user"
	"path/filepath"
)

// ConfigEnv names the config file to use instead of the default one.
const ConfigEnv = "LEANPROXY_CONFIG"

// ConfigFile is the config file to use when none is given on the command
// line: $LEANPROXY_CONFIG, else the default one under $HOME (or
// %USERPROFILE% when HOME is not set).
func ConfigFile() string {
	if path := os.Getenv(ConfigEnv); path != "" {
		return path
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = os.Getenv("USERPROFILE")
	}
	return ConfigFileIn(home)
}

// ConfigFileIn is the default config file of the user whose home is home.
func ConfigFileIn(home string) string {
	return filepath.Join(home, ".config", "leanproxy_servers.yaml")
}

// ConfigDir returns ~/.config/leanproxy, or elem below it, for home.
func ConfigDir(home string, elem ...string) string {
	return filepath.Join(append([]string{home, ".config", "leanproxy"}, elem...)...)
}

// StateDir returns ~/.leanproxy, or elem below it, for home.
func StateDir(home string, elem ...string) string {
	return filepath.Join(append([]string{home, ".leanproxy"}, elem...)...)
}

// Home is the user's home: os.UserHomeDir, so that a HOME set for a test or
// a sandbox is honored, else the one in the user database.
func Home() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, nil
	}
	usr, err := user.Current()
	if err != nil {
		return "", err
	}
	return usr.HomeDir, nil
}
