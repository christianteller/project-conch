package main

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg        *Config
	store      *Store
	lights     []NamedLight
	resolve    func() ([]NamedLight, bool) // finds the bulbs; false if some are missing
	wakeLight  chan struct{}
	wakeNotify chan struct{}

	// What was last put back, and when. Only lightLoop uses these.
	restored   map[string]*LightState
	restoredAt time.Time
}

func NewApp(cfg *Config, st *Store, lights []NamedLight) *App {
	return &App{cfg: cfg, store: st, lights: lights,
		wakeLight: make(chan struct{}, 1), wakeNotify: make(chan struct{}, 1)}
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// taskID pulls the work order number out of text. If there is none, it makes
// a stable ID from fallback so the alert still gets through.
func (a *App) taskID(text, fallback string) string {
	if a.cfg.TaskID != nil {
		if id := a.cfg.TaskID.FindString(text); id != "" {
			return strings.ToUpper(id)
		}
	}
	h := fnv.New32a()
	h.Write([]byte(fallback))
	return fmt.Sprintf("TASK-%08X", h.Sum32())
}

func (a *App) Alert(id, source, mailID string) {
	if a.store.Add(id, source, mailID, a.cfg.BlinkMax) {
		log.Printf("ALERT %s (from %s)", id, source)
	} else {
		log.Printf("%s is already open (from %s)", id, source)
	}
	poke(a.wakeLight)
	poke(a.wakeNotify)
}

func (a *App) Ack(id, source string) bool {
	ok := a.store.Ack(id)
	if ok {
		log.Printf("%s acknowledged by %s; %d still open", id, source, len(a.store.Open()))
		poke(a.wakeLight)
	}
	return ok
}

func (a *App) AckAll(source string) int {
	n := 0
	for _, t := range a.store.Open() {
		if a.Ack(t.ID, source) {
			n++
		}
	}
	return n
}

// each runs f on every bulb at once, so they blink together and one bulb that
// is switched off can't hold up the others.
func (a *App) each(f func(l NamedLight) error) {
	var wg sync.WaitGroup
	for _, l := range a.lights {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logErr(l.Name, f(l))
		}()
	}
	wg.Wait()
}

func (a *App) blinkInterval() time.Duration {
	for _, l := range a.lights {
		if _, cloud := l.Light.(*cloudLight); cloud {
			return a.cfg.BlinkIntervalCloud
		}
	}
	return a.cfg.BlinkInterval
}

// lightLoop is the only code that touches the bulbs, so starting, stopping
// and restoring can never overlap.
func (a *App) lightLoop(ctx context.Context) {
	allFound := true
	var lastLook time.Time
	look := func() {
		a.lights, allFound = a.resolve()
		lastLook = time.Now()
	}
	if a.resolve != nil {
		look()
	}
	if len(a.lights) == 0 && allFound {
		return // no bulbs configured
	}
	tick := time.NewTicker(a.blinkInterval())
	defer tick.Stop()
	blinking, on, n := a.store.Light() != nil, false, 0
	for {
		toggle := false
		want := a.store.BlinkWanted(a.cfg.BlinkMax)
		if want && !blinking {
			a.captureLights()
			blinking, on, n, toggle = true, false, 0, true
		} else if !want && blinking {
			a.settleLights()
			blinking = false
		}
		if !toggle {
			select {
			case <-ctx.Done():
				if blinking {
					a.settleLights()
				}
				return
			case <-a.wakeLight:
				continue
			case <-tick.C:
				if !blinking && !allFound && time.Since(lastLook) > time.Minute {
					look()
					tick.Reset(a.blinkInterval())
				}
				toggle = blinking && a.store.BlinkWanted(a.cfg.BlinkMax)
			}
		}
		if toggle {
			on = !on
			// Repeat the color now and then in case a packet was lost.
			paint := on && n%5 == 0
			a.each(func(l NamedLight) error {
				err := l.Power(on)
				if paint {
					err = errors.Join(err, l.Color(RGB{R: 255}, 0), l.Brightness(100))
				}
				return err
			})
			if on {
				n++
			}
		}
	}
}

// cloudLag is how long Govee's cloud may still report the alert color after
// a bulb was put back to normal.
const cloudLag = 30 * time.Second

func (a *App) captureLights() {
	saved := &SavedLight{States: map[string]*LightState{}}
	var mu sync.Mutex
	lost := false
	if a.cfg.AfterAck == "restore" {
		a.each(func(l NamedLight) error {
			var st *LightState
			var err error
			_, cloud := l.Light.(*cloudLight)
			if cloud && time.Since(a.restoredAt) < cloudLag {
				st = a.restored[l.Name]
			}
			if st == nil {
				st, err = l.State()
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				lost = true
				return fmt.Errorf("could not be read, so it will be turned off afterwards: %w", err)
			}
			saved.States[l.Name] = st
			return nil
		})
	}
	// Written to disk so that a crash mid-blink can't save red as "normal".
	a.store.SetLight(saved)
	if lost {
		go relocate(a.lights) // the router may have given a bulb a new address
	}
}

func (a *App) settleLights() {
	saved := a.store.Light()
	if a.cfg.AfterAck != "none" {
		var mu sync.Mutex
		done := map[string]bool{}
		for i := 0; i < 2; i++ { // twice, because UDP packets can get lost
			a.each(func(l NamedLight) error {
				mu.Lock()
				skip := done[l.Name]
				mu.Unlock()
				if skip {
					return nil
				}
				var err error
				if saved != nil && saved.States[l.Name] != nil {
					st := saved.States[l.Name]
					err = errors.Join(l.Color(st.Color, st.Kelvin), l.Brightness(st.Brightness), l.Power(st.OnOff == 1))
				} else {
					err = l.Power(false)
				}
				// The cloud confirms each command, so only repeat what failed.
				if _, cloud := l.Light.(*cloudLight); cloud {
					if err == nil {
						mu.Lock()
						done[l.Name] = true
						mu.Unlock()
					} else if i == 0 {
						time.Sleep(time.Second)
					}
				}
				return err
			})
			time.Sleep(150 * time.Millisecond)
		}
	}
	if saved != nil {
		a.restored, a.restoredAt = saved.States, time.Now()
	}
	a.store.SetLight(nil)
	log.Print("lights back to normal")
}

// notifyLoop sends the first push and the reminders.
func (a *App) notifyLoop(ctx context.Context) {
	if a.cfg.NotifyTopic == "" {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		open := a.store.Open()
		for _, t := range open {
			if time.Now().Before(t.NextNotify) || t.Pushes > a.cfg.RemindMax ||
				(t.Pushes > 0 && a.cfg.RemindEvery == 0) {
				continue
			}
			if err := a.push(ctx, t, len(open)); err != nil {
				log.Printf("push for %s failed, retrying in 30s: %v", t.ID, err)
				a.store.Notified(t.ID, false, time.Now().Add(30*time.Second))
			} else {
				a.store.Notified(t.ID, true, time.Now().Add(a.cfg.RemindEvery))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wakeNotify:
		case <-tick.C:
		}
	}
}
