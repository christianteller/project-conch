// Project Conch: blinks a Govee bulb and buzzes your phone when a work task
// is assigned to you, until you acknowledge it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const usage = `Usage: conch [-env FILE] COMMAND

  setup        answer a few questions to pick your bulbs and fill in .env
  bulbs        list your Govee bulbs by name
  check        check the settings without starting anything
  test-blink   blink your chosen bulbs for 10 seconds, then restore them
  test-alert   send a fake task to your phone and bulbs, wait for Acknowledge
  login        sign in to Microsoft (only if GRAPH_ENABLED=true)
  run          run the service
`

func main() {
	env := flag.String("env", ".env", "settings file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, flag.Arg(0), *env); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, name, env string) error {
	switch name {
	case "setup":
		return Setup(env, os.Stdin, os.Stdout)
	case "bulbs", "discover", "check", "test-blink", "test-alert", "login", "run":
	default:
		return fmt.Errorf("unknown command %q\n\n%s", name, usage)
	}

	cfg, err := LoadConfig(env)
	if err != nil {
		return err
	}
	switch name {
	case "bulbs", "discover":
		return printBulbs(cfg, os.Stdout)
	case "check":
		if err := cfg.CheckRun(); err != nil {
			return err
		}
		fmt.Printf("Settings look good.\n  bulbs: %s\n  phone: %v   ntfy alerts in: %v   email: %v   local API: %v\n",
			strings.Join(cfg.Bulbs, ", "), cfg.NotifyTopic != "", cfg.AlertTopic != "", cfg.GraphEnabled, cfg.HTTPAddr != "")
		return nil
	case "login":
		if cfg.GraphClientID == "" {
			return fmt.Errorf("set GRAPH_CLIENT_ID first")
		}
		if err := NewGraph(cfg, nil).Login(ctx); err != nil {
			return err
		}
		fmt.Println("Signed in.")
		return nil
	case "test-blink", "test-alert":
		return runTest(ctx, cfg, name == "test-alert")
	}

	if err := cfg.CheckRun(); err != nil {
		return err
	}
	st, err := OpenStore(cfg.StateFile)
	if err != nil {
		return err
	}
	app := NewApp(cfg, st, nil)
	app.resolve = func() ([]NamedLight, bool) { return ResolveBulbs(cfg) }
	log.Printf("Project Conch is running, %d task(s) open", len(st.Open()))
	return app.Run(ctx)
}

// Run blocks until ctx ends or the local API fails to start.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	start := func(f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	start(func() { a.lightLoop(ctx) })
	start(func() { a.notifyLoop(ctx) })
	start(func() { a.ntfyLoop(ctx, nil) })
	if a.cfg.GraphEnabled {
		start(func() { NewGraph(a.cfg, a).Loop(ctx) })
	}
	var err error
	if a.cfg.HTTPAddr != "" {
		err = a.serveHTTP(ctx)
	} else {
		<-ctx.Done()
	}
	cancel()
	wg.Wait() // lets the bulb go back to normal
	return err
}

// runTest uses a throwaway state file, so it never touches real tasks.
func runTest(ctx context.Context, cfg *Config, phone bool) error {
	if len(cfg.Bulbs) == 0 && !phone {
		return fmt.Errorf("no bulbs chosen yet: run setup first")
	}
	if phone && (cfg.NotifyTopic == "" || cfg.AckTopic == "") {
		return fmt.Errorf("set NTFY_NOTIFY_TOPIC and NTFY_ACK_TOPIC first (run setup to make some)")
	}
	dir, err := os.MkdirTemp("", "conch-test")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	st, err := OpenStore(filepath.Join(dir, "state.json"))
	if err != nil {
		return err
	}
	lights, ok := ResolveBulbs(cfg)
	if !ok && len(lights) == 0 && !phone {
		return fmt.Errorf("none of your bulbs could be found: run the bulbs command to see what's there")
	}
	for _, l := range lights {
		fmt.Println("Using", l.Name)
	}
	c := *cfg
	c.AlertTopic = "" // leave real alerts to the real service
	limit := 10 * time.Second
	if phone {
		limit = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	app := NewApp(&c, st, lights)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); app.lightLoop(ctx) }()
	if phone {
		ready := make(chan struct{})
		go app.ntfyLoop(ctx, ready)
		select {
		case <-ready:
		case <-time.After(20 * time.Second):
			cancel()
			wg.Wait()
			return fmt.Errorf("could not reach %s", cfg.NtfyServer)
		}
		go app.notifyLoop(ctx)
	}
	app.Alert("TEST-1", "test", "")
	if phone {
		fmt.Println("Tap Acknowledge on your phone. Waiting up to 2 minutes...")
	}
	for ctx.Err() == nil && len(st.Open()) > 0 {
		time.Sleep(100 * time.Millisecond)
	}
	acked := len(st.Open()) == 0
	cancel()
	wg.Wait()
	if phone && !acked {
		return fmt.Errorf("no acknowledgment arrived")
	}
	fmt.Println("Done.")
	return nil
}
