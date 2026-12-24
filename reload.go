package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	ossignal "os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// A running program can't see its environment file change, but systemd reads
// it again for the unit's ExecReload command. So that command, "signalbot
// reload", hands the settings it was given to the running bot, over a Unix
// socket in the state directory that only the bot's own user can open.

func init() {
	commands["reload"] = func(args []string) int {
		if len(args) > 0 {
			fmt.Fprintln(os.Stderr, "usage: signalbot reload (systemd runs it: sudo systemctl reload signalbot)")
			return 2
		}
		if err := sendReload(config.StateDir(), 10*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "signalbot reload:", err)
			return 1
		}
		return 0
	}
}

// reloadSocket is the socket's name in the state directory.
const reloadSocket = "reload.sock"

// maxReload caps what a reload may send, in bytes, and reloadTimeout how
// long it may take: checking a new model takes up to 30s.
const (
	maxReload     = 4 << 20
	reloadTimeout = 60 * time.Second
)

// reloadAnswer is the bot's answer to a reload: what was wrong, or "".
type reloadAnswer struct {
	Error string `json:"error"`
}

// sendReload hands this process's reloadable settings to the bot whose
// state directory is dir, waiting up to wait for one still starting, and
// returns what it couldn't apply.
func sendReload(dir string, wait time.Duration) error {
	if dir == "" { // run by hand, without the settings: sending none would undo them all
		return errors.New("STATE_DIRECTORY isn't set: run it as sudo systemctl reload signalbot, from a unit with StateDirectory= as signalbot.service has")
	}
	var conn net.Conn
	var err error
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		if conn, err = net.Dial("unix", filepath.Join(dir, reloadSocket)); err == nil {
			break
		}
		if time.Since(start) >= wait {
			return fmt.Errorf("the running bot can't be reached (%w); if it was started before signalbot was updated, restart it once", err)
		}
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(reloadTimeout))
	if err := json.NewEncoder(conn).Encode(config.Current()); err != nil {
		return err
	}
	var a reloadAnswer
	if err := json.NewDecoder(io.LimitReader(conn, maxReload)).Decode(&a); err != nil {
		return fmt.Errorf("the bot didn't answer: %w", err)
	}
	if a.Error != "" {
		return errors.New(a.Error)
	}
	return nil
}

// listenReloads takes reloads on the socket in dir until stop is called:
// each one's settings go to apply, whose error is the answer. Without a
// state directory there is no socket. One that can't be made is only
// warned about, as the bot runs without it.
func listenReloads(dir string, apply func(map[string]string) error) (stop func()) {
	if dir == "" {
		return func() {}
	}
	path := filepath.Join(dir, reloadSocket)
	if c, err := net.Dial("unix", path); err == nil {
		c.Close()
		logx.Warnf("another bot is running with the same STATE_DIRECTORY, so a reload can't change this one's settings")
		return func() {}
	}
	os.Remove(path) // left by a bot that was killed
	l, err := net.Listen("unix", path)
	if err == nil {
		if err = os.Chmod(path, 0o600); err != nil {
			l.Close()
		}
	}
	if err != nil {
		logx.Warnf("a reload can't change settings, only a restart: %v", err)
		return func() {}
	}
	go func() {
		for {
			conn, err := l.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(time.Second) // such as too many files open
				continue
			}
			go takeReload(conn, apply)
		}
	}()
	return func() { l.Close() } // which removes the socket
}

// takeReload answers one reload.
func takeReload(conn net.Conn, apply func(map[string]string) error) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(reloadTimeout))
	var values map[string]string
	if err := json.NewDecoder(io.LimitReader(conn, maxReload)).Decode(&values); err != nil {
		return // such as another bot's look at whether the socket is live
	}
	var a reloadAnswer
	if err := apply(values); err != nil {
		a.Error = err.Error()
	}
	json.NewEncoder(conn).Encode(a)
}

// reloadSignals gets each SIGHUP, one waiting at most: a reload without
// settings, such as Docker's, where a container's never change. With a
// terminal, SIGHUP means it was closed, and still stops the bot.
func reloadSignals() chan os.Signal {
	c := make(chan os.Signal, 1)
	if tty, err := os.Open("/dev/tty"); err == nil {
		tty.Close()
		return c
	}
	ossignal.Notify(c, syscall.SIGHUP)
	return c
}
