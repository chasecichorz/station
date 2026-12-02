package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "Station could not start:", err)
		os.Exit(1)
	}
}

func run() error {
	dir := os.Getenv("STATION_HOME")
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(base, "station")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return err
	}
	term, err := NewTerm()
	if err != nil {
		return fmt.Errorf("this program must run in a terminal")
	}
	app := NewApp(dir, cfg, term)
	term.Raw()
	defer term.Restore()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	go func() {
		<-sig
		app.post <- func() { app.quit = true }
	}()
	resize := make(chan os.Signal, 1)
	signal.Notify(resize, syscall.SIGWINCH)
	go func() {
		for range resize {
			app.post <- func() { app.scr.Invalidate() }
		}
	}()
	app.Run()
	return nil
}
