package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Task is one work order that has not been acknowledged yet.
type Task struct {
	ID         string    `json:"id"`
	Source     string    `json:"source"`
	Since      time.Time `json:"since"`
	MailIDs    []string  `json:"mail_ids,omitempty"`
	Pushes     int       `json:"pushes"`
	NextNotify time.Time `json:"next_notify"`
}

// SavedLight is what each bulb looked like before blinking began. A bulb that
// could not be read is missing.
type SavedLight struct {
	States map[string]*LightState `json:"states"`
}

type Cursor struct {
	ID   string `json:"id"`
	Time int64  `json:"time"`
}

type stateData struct {
	Tasks    map[string]*Task     `json:"tasks"`
	Light    *SavedLight          `json:"light,omitempty"`
	Cursor   Cursor               `json:"ntfy_cursor"`
	SeenMail map[string]time.Time `json:"seen_mail"`
	LastPoll time.Time            `json:"last_poll"`
}

// Store holds everything that must survive a restart.
type Store struct {
	mu       sync.Mutex
	path     string
	d        stateData
	lastSave time.Time
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		if jerr := json.Unmarshal(b, &s.d); jerr != nil {
			log.Printf("state file is damaged (%v); starting fresh, old copy kept as %s.bad", jerr, path)
			_ = os.Rename(path, path+".bad")
			s.d = stateData{}
		}
	}
	if s.d.Tasks == nil {
		s.d.Tasks = map[string]*Task{}
	}
	if s.d.SeenMail == nil {
		s.d.SeenMail = map[string]time.Time{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.save(); err != nil {
		return nil, fmt.Errorf("cannot write state file: %w", err)
	}
	return s, nil
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(s.d, "", "  ")
	if err != nil {
		return err
	}
	return s.write(b)
}

func (s *Store) write(b []byte) error {
	s.lastSave = time.Now()
	return writeFileAtomic(s.path, b)
}

func (s *Store) saveLogged() {
	if err := s.save(); err != nil {
		log.Printf("could not save state: %v", err)
	}
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Add records a task and reports whether it should alert. A repeat of a task
// that has been open longer than stale alerts again. Tasks nobody touched for
// a week are dropped.
func (s *Store) Add(id, source, mailID string, stale time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.ToUpper(id)
	now := time.Now()
	for k, t := range s.d.Tasks {
		if now.Sub(t.Since) > 7*24*time.Hour {
			delete(s.d.Tasks, k)
		}
	}
	t, exists := s.d.Tasks[id]
	if exists && now.Sub(t.Since) > stale {
		t.Since, t.NextNotify, t.Pushes = now, now, 0
		exists = false
	} else if !exists {
		t = &Task{ID: id, Source: source, Since: now, NextNotify: now}
		s.d.Tasks[id] = t
	}
	if mailID != "" {
		t.MailIDs = append(t.MailIDs, mailID)
	}
	s.saveLogged()
	return !exists
}

// Ack removes one task and reports whether it was open.
func (s *Store) Ack(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.ToUpper(strings.TrimSpace(id))
	if _, ok := s.d.Tasks[id]; !ok {
		return false
	}
	delete(s.d.Tasks, id)
	s.saveLogged()
	return true
}

func (s *Store) Open() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Task, 0, len(s.d.Tasks))
	for _, t := range s.d.Tasks {
		c := *t
		c.MailIDs = append([]string(nil), t.MailIDs...)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// BlinkWanted is true while any open task is younger than max.
func (s *Store) BlinkWanted(max time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.d.Tasks {
		if time.Since(t.Since) < max {
			return true
		}
	}
	return false
}

// Notified schedules the next push. A failed push is retried without
// counting towards the reminder limit.
func (s *Store) Notified(id string, ok bool, next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.d.Tasks[id]; t != nil {
		t.NextNotify = next
		if ok {
			t.Pushes++
			s.saveLogged()
		}
	}
}

func (s *Store) Light() *SavedLight {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d.Light
}

func (s *Store) SetLight(l *SavedLight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.Light = l
	s.saveLogged()
}

func (s *Store) Cursor() Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d.Cursor
}

func (s *Store) SetCursor(c Cursor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.Cursor = c
	s.saveLogged()
}

func (s *Store) MailSeen(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.d.SeenMail[id]
	return ok
}

func (s *Store) MarkMail(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.SeenMail[id] = time.Now()
	s.saveLogged()
}

func (s *Store) LastPoll() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d.LastPoll
}

// SetLastPoll writes to disk at most every ten minutes to spare the SD card.
func (s *Store) SetLastPoll(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.LastPoll = t
	for id, at := range s.d.SeenMail {
		if t.Sub(at) > 72*time.Hour {
			delete(s.d.SeenMail, id)
		}
	}
	if time.Since(s.lastSave) > 10*time.Minute {
		s.saveLogged()
	}
}
