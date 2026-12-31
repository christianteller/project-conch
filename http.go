package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// Handler is an optional local API, for scripts or future gadgets.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		want := sha256.Sum256([]byte(a.cfg.HTTPToken))
		return func(w http.ResponseWriter, r *http.Request) {
			got := sha256.Sum256([]byte(r.Header.Get("X-Auth-Token")))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	text := func(r *http.Request) string {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		return strings.TrimSpace(string(b))
	}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /status", auth(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"open": a.store.Open()})
	}))
	mux.HandleFunc("POST /alert", auth(func(w http.ResponseWriter, r *http.Request) {
		id := a.taskID(text(r), fmt.Sprint(time.Now().UnixNano()))
		a.Alert(id, "http", "")
		reply(w, map[string]any{"task": id})
	}))
	mux.HandleFunc("POST /ack", auth(func(w http.ResponseWriter, r *http.Request) {
		id, n := text(r), 0
		if strings.EqualFold(id, "all") {
			n = a.AckAll("http")
		} else if a.Ack(id, "http") {
			n = 1
		}
		reply(w, map[string]any{"acknowledged": n})
	}))
	return mux
}

func (a *App) serveHTTP(ctx context.Context) error {
	srv := &http.Server{Addr: a.cfg.HTTPAddr, Handler: a.Handler(), ReadTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	log.Printf("local API on %s", a.cfg.HTTPAddr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}
