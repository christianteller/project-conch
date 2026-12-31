package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

type NamedLight struct {
	Name string
	Light
}

// Bulb is one Govee light. Names exist only in Govee's cloud and addresses
// only on your network, so the device ID is what joins the two.
type Bulb struct {
	Name   string `json:"name"`
	Device string `json:"device"`
	SKU    string `json:"sku"`
	IP     string `json:"ip"`
}

var scan = scanLAN // replaced in tests

func quiet(string, ...any) {}

// cloudBulbs asks Govee for the names you gave your lights in the app.
func cloudBulbs(key string) ([]Bulb, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", goveeCloud+"/user/devices", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Govee-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, fmt.Errorf("Govee did not accept the API key")
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Govee said %s", resp.Status)
	}
	var r struct {
		Data []struct {
			SKU    string `json:"sku"`
			Device string `json:"device"`
			Name   string `json:"deviceName"`
			Type   string `json:"type"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&r); err != nil {
		return nil, err
	}
	var out []Bulb
	for _, d := range r.Data {
		if d.Type == "devices.types.light" {
			out = append(out, Bulb{Name: strings.TrimSpace(d.Name), Device: d.Device, SKU: d.SKU})
		}
	}
	return out, nil
}

// joinBulbs adds network addresses to the named bulbs, then appends any
// lights that were found on the network but have no name.
func joinBulbs(named []Bulb, found map[string]lanFound) []Bulb {
	out := append([]Bulb(nil), named...)
	for _, f := range found {
		match := false
		for i := range out {
			if f.Device != "" && strings.EqualFold(out[i].Device, f.Device) {
				out[i].IP, match = f.IP, true
			}
		}
		if !match {
			out = append(out, Bulb{Device: f.Device, SKU: f.SKU, IP: f.IP})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].Name == "") != (out[j].Name == "") {
			return out[i].Name != ""
		}
		return out[i].Name+out[i].IP < out[j].Name+out[j].IP
	})
	return out
}

func loadBulbCache(path string) (out []Bulb) {
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return
}

// ResolveBulbs turns the names in GOVEE_BULBS into bulbs it can control. It
// reports false if any could not be found. What it learns is remembered, so
// the bulbs still work when Govee's cloud is down.
func ResolveBulbs(cfg *Config) ([]NamedLight, bool) {
	if len(cfg.Bulbs) == 0 {
		return nil, true
	}
	var lights []NamedLight
	onlyIPs := true
	for _, w := range cfg.Bulbs {
		if net.ParseIP(w) == nil {
			onlyIPs = false
		}
	}
	var known []Bulb
	if !onlyIPs {
		cached := loadBulbCache(cfg.BulbCache)
		named := cached
		if cfg.GoveeAPIKey != "" {
			if fresh, err := cloudBulbs(cfg.GoveeAPIKey); err != nil {
				log.Printf("could not get bulb names, using the remembered ones: %v", err)
			} else {
				named = fresh
				for i := range named {
					for _, c := range cached {
						if strings.EqualFold(c.Device, named[i].Device) {
							named[i].IP = c.IP
						}
					}
				}
			}
		}
		found, err := scan(3*time.Second, quiet)
		logErr("bulb search", err)
		known = joinBulbs(named, found)
		if b, err := json.MarshalIndent(known, "", "  "); err == nil && len(known) > 0 {
			logErr("could not remember the bulbs", writeFileAtomic(cfg.BulbCache, b))
		}
	}
	ok := true
	for _, w := range cfg.Bulbs {
		if net.ParseIP(w) != nil {
			lights = append(lights, NamedLight{w, &lanLight{ip: w, port: 4003}})
			continue
		}
		var hits []Bulb
		for _, b := range known {
			if strings.EqualFold(b.Name, w) || strings.EqualFold(b.Device, w) {
				hits = append(hits, b)
			}
		}
		switch {
		case len(hits) == 0:
			log.Printf("no bulb called %q was found (run the bulbs command to see the names)", w)
			if cfg.GoveeAPIKey == "" {
				log.Print("using names needs GOVEE_API_KEY; without it, use IP addresses")
			}
			ok = false
		case len(hits) > 1:
			log.Printf("%d bulbs are called %q: rename one in the Govee Home app", len(hits), w)
			ok = false
		case hits[0].IP != "":
			lights = append(lights, NamedLight{w, &lanLight{ip: hits[0].IP, device: hits[0].Device, port: 4003}})
		case cfg.GoveeAPIKey != "":
			log.Printf("%s isn't on your network, so it is controlled through Govee's cloud (slower). Is LAN Control on?", w)
			lights = append(lights, NamedLight{w, &cloudLight{key: cfg.GoveeAPIKey, device: hits[0].Device, sku: hits[0].SKU}})
		default:
			log.Printf("%s was not found on your network", w)
			ok = false
		}
	}
	return lights, ok
}

// relocate looks for bulbs whose address changed since the start.
func relocate(lights []NamedLight) {
	found, err := scan(3*time.Second, quiet)
	if err != nil {
		return
	}
	for _, nl := range lights {
		l, ok := nl.Light.(*lanLight)
		if !ok || l.device == "" {
			continue
		}
		for _, f := range found {
			if strings.EqualFold(f.Device, l.device) && f.IP != l.addr() {
				log.Printf("%s moved to %s", nl.Name, f.IP)
				l.setAddr(f.IP)
			}
		}
	}
}

// findBulbs gathers everything the setup and bulbs commands show.
func findBulbs(key string, w io.Writer) []Bulb {
	var named []Bulb
	if key != "" {
		var err error
		if named, err = cloudBulbs(key); err != nil {
			fmt.Fprintln(w, "Could not get your bulb names:", err)
		}
	}
	found, err := scan(8*time.Second, func(f string, a ...any) { fmt.Fprintf(w, f, a...) })
	if err != nil {
		fmt.Fprintln(w, "Could not search your network:", err)
	}
	return joinBulbs(named, found)
}

func showBulbs(bulbs []Bulb, w io.Writer) {
	fmt.Fprintln(w)
	for i, b := range bulbs {
		name, where := b.Name, b.IP
		if name == "" {
			name = "(no name)"
		}
		if where == "" {
			where = "through Govee's cloud (slower), because LAN Control is off or missing"
		}
		fmt.Fprintf(w, "  %d. %-24s %-7s %s\n", i+1, name, b.SKU, where)
	}
}

func printBulbs(cfg *Config, w io.Writer) error {
	bulbs := findBulbs(cfg.GoveeAPIKey, w)
	if len(bulbs) == 0 {
		fmt.Fprintln(w, "\nNo bulbs found. Check that LAN Control is on in the Govee Home app, that one of the\naddresses above is on the same network as the bulb, and that the firewall allows incoming\nUDP on port 4002.")
		return nil
	}
	showBulbs(bulbs, w)
	if cfg.GoveeAPIKey == "" {
		fmt.Fprintln(w, "\nAdd GOVEE_API_KEY to see the names from the Govee Home app.")
	}
	return nil
}
