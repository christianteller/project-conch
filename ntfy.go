package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (a *App) push(ctx context.Context, t Task, open int) error {
	button := func(label, body string) map[string]any {
		return map[string]any{"action": "http", "label": label, "method": "POST",
			"url": a.cfg.NtfyServer + "/" + a.cfg.AckTopic, "body": body, "clear": true}
	}
	actions := []any{button("Acknowledge", t.ID)}
	if open > 1 {
		actions = append(actions, button(fmt.Sprintf("Ack all %d", open), "all"))
	}
	title := "New task assigned"
	if t.Pushes > 0 {
		title = fmt.Sprintf("Still open after %d min", int(time.Since(t.Since).Minutes()))
	}
	// Only the work order number leaves the house, never the email text.
	b, _ := json.Marshal(map[string]any{"topic": a.cfg.NotifyTopic, "title": title,
		"message": t.ID, "priority": 5, "tags": []string{"rotating_light"}, "actions": actions})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", a.cfg.NtfyServer, bytes.NewReader(b))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("ntfy said %s: %s", resp.Status, msg)
	}
	return nil
}

type ntfyEvent struct {
	ID      string `json:"id"`
	Time    int64  `json:"time"`
	Event   string `json:"event"`
	Topic   string `json:"topic"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

// ntfyLoop listens for alerts and button taps on one connection, so they
// arrive in the order they were sent. ready, if set, is closed on connect.
func (a *App) ntfyLoop(ctx context.Context, ready chan struct{}) {
	var topics []string
	for _, t := range []string{a.cfg.AckTopic, a.cfg.AlertTopic} {
		if t != "" {
			topics = append(topics, t)
		}
	}
	if len(topics) == 0 {
		return
	}
	wait := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := a.ntfyStream(ctx, strings.Join(topics, ","), &ready)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait = time.Second
		}
		log.Printf("ntfy connection lost (%v), reconnecting in %s", err, wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}

func (a *App) ntfyStream(ctx context.Context, topics string, ready *chan struct{}) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	u := a.cfg.NtfyServer + "/" + topics + "/json"
	if c := a.store.Cursor(); c.ID != "" {
		u += "?since=" + url.QueryEscape(c.ID) // catch up on anything missed
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	// ntfy sends a keepalive roughly every 45s. Silence means a dead link.
	watchdog := time.AfterFunc(150*time.Second, cancel)
	defer watchdog.Stop()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("ntfy said %s", resp.Status)
	}
	log.Print("listening on ntfy")
	if *ready != nil {
		close(*ready)
		*ready = nil
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		watchdog.Reset(150 * time.Second)
		var e ntfyEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Event == "message" {
			a.handleNtfy(e)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

func (a *App) handleNtfy(e ntfyEvent) {
	// If the server no longer knows our cursor it replays its whole cache.
	// Skip what was already handled so old tasks don't come back.
	c := a.store.Cursor()
	if e.ID == c.ID || e.Time < c.Time {
		return
	}
	switch e.Topic {
	case a.cfg.AckTopic:
		m := strings.TrimSpace(e.Message)
		if l := strings.ToLower(m); l == "all" || l == "ack" {
			a.AckAll("phone")
		} else if !a.Ack(m, "phone") {
			log.Printf("ignoring acknowledgment for something that isn't open")
		}
	case a.cfg.AlertTopic:
		a.Alert(a.taskID(e.Title+" "+e.Message, e.ID), "ntfy", "")
	}
	a.store.SetCursor(Cursor{ID: e.ID, Time: e.Time})
}
