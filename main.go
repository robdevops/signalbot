// Command signalbot answers Signal messages with a model, on OpenRouter or
// another chat completions API, or only commands with no model.
package main

import (
	"context"
	"fmt"
	"os"
	ossignal "os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/config"
	"github.com/robdevops/signalbot/internal/kit/logx"
)

// version is set at build time: go build -ldflags "-X main.version=v1.2.3"
var version = "dev"

// buildVersion is the -X version, else the version go build stamps from git.
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

// commands are a feature's own subcommands, each a chore that runs instead
// of the bot and gives the exit status, such as "signalbot addon list".
var commands = map[string]func(args []string) int{}

// reloadSignals gets each SIGHUP (systemctl reload), one waiting at most.
// With a terminal, SIGHUP means it was closed, and still stops the bot.
func reloadSignals() <-chan os.Signal {
	c := make(chan os.Signal, 1)
	if tty, err := os.Open("/dev/tty"); err == nil {
		tty.Close()
		return c
	}
	ossignal.Notify(c, syscall.SIGHUP)
	return c
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println("signalbot", buildVersion())
		return
	}
	if len(os.Args) > 1 && commands[os.Args[1]] != nil {
		os.Exit(commands[os.Args[1]](os.Args[2:]))
	}
	if len(os.Args) > 1 && networkFlags[os.Args[1]] != nil {
		networkFlags[os.Args[1]]()
		return
	}
	logx.Init()
	reloads := reloadSignals() // before anything slow, so a reload during startup waits rather than stops the bot
	logx.Noticef("signalbot %s starting", buildVersion())
	cfg := config.Load()
	cfg.Version = buildVersion()
	net, err := newNetwork(cfg.Test)
	if err != nil {
		logx.Critf("config error: %v", err)
		os.Exit(1)
	}
	sigCtx, stop := ossignal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Work outlives the shutdown signal, so replies being written can still
	// be sent; it ends once they finish or time runs out.
	ctx, closeConn := context.WithCancel(context.Background())
	defer closeConn()
	b := bot.New(ctx, cfg, net)
	for _, register := range enabled() {
		if err := register(b); err != nil {
			logx.Critf("config error: %v", err)
			os.Exit(1)
		}
	}
	go func() {
		<-sigCtx.Done()
		stop() // a second signal now kills the process at once
		logx.Noticef("shutting down: finishing replies in flight")
		b.Shutdown(8 * time.Second) // under Docker's default 10s stop timeout
		closeConn()
	}()
	go func() {
		for range reloads {
			b.Reload()
		}
	}()
	b.Run()
	logx.Noticef("stopped")
}
