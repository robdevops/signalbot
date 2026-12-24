package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/config"
)

// clearReloadable unsets the settings a reload applies.
func clearReloadable(t *testing.T) {
	for _, k := range config.Reloadable {
		t.Setenv(k, "")
	}
}

// "signalbot reload" hands its settings to the running bot, and no others,
// and fails with what the bot couldn't apply.
func TestReloadCommand(t *testing.T) {
	clearReloadable(t)
	dir := t.TempDir()
	t.Setenv("STATE_DIRECTORY", dir)
	t.Setenv("MODEL", "a/two")
	t.Setenv("MODEL_API_KEY", "secret")
	got := make(chan map[string]string, 1)
	var fail error
	stop := listenReloads(dir, func(v map[string]string) error { got <- v; return fail })
	defer stop()
	if st, err := os.Stat(filepath.Join(dir, reloadSocket)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("socket %v, %v", st, err)
	}
	if code := commands["reload"](nil); code != 0 {
		t.Fatalf("exit %d", code)
	}
	v := <-got
	if len(v) != len(config.Reloadable) || v["MODEL"] != "a/two" {
		t.Errorf("sent %v", v)
	}
	if _, ok := v["MODEL_API_KEY"]; ok {
		t.Error("the key was sent")
	}
	fail = errors.New("no such model")
	if err := sendReload(dir, 0); err == nil || err.Error() != "no such model" {
		t.Errorf("error %v", err)
	}
	if commands["reload"]([]string{"now"}) != 2 {
		t.Error("arguments accepted")
	}
}

// With no state directory it sends nothing, as its settings aren't the
// service's; with no bot listening, it says what to do.
func TestReloadUnreachable(t *testing.T) {
	if err := sendReload("", 0); err == nil || !strings.Contains(err.Error(), "systemctl reload") {
		t.Errorf("no directory: %v", err)
	}
	if err := sendReload(t.TempDir(), 0); err == nil || !strings.Contains(err.Error(), "restart it once") {
		t.Errorf("no bot: %v", err)
	}
}

// A socket a killed bot left is replaced; a running bot's is left alone.
func TestReloadSocketTaken(t *testing.T) {
	clearReloadable(t)
	dir := t.TempDir()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, reloadSocket), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	first, second := 0, 0
	stop := listenReloads(dir, func(map[string]string) error { first++; return nil })
	defer stop()
	listenReloads(dir, func(map[string]string) error { second++; return nil })()
	if err := sendReload(dir, 0); err != nil || first != 1 || second != 0 {
		t.Errorf("%v, first %d, second %d", err, first, second)
	}
}
