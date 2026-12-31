package main

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	GoveeAPIKey string
	Bulbs       []string // names from the Govee Home app, IP addresses or device IDs
	BulbCache   string

	BlinkInterval, BlinkIntervalCloud time.Duration
	BlinkMax                          time.Duration
	AfterAck                          string // restore | off | none

	NtfyServer, NotifyTopic, AckTopic, AlertTopic string
	RemindEvery                                   time.Duration
	RemindMax                                     int

	GraphEnabled               bool
	GraphClientID, GraphTenant string
	GraphPoll                  time.Duration
	GraphTokenFile             string

	TaskID       *regexp.Regexp
	SubjectRegex *regexp.Regexp
	SubjectAll   []string
	FromAny      []string
	Lookback     time.Duration

	HTTPAddr, HTTPToken string
	StateFile           string
}

// readEnvFile parses KEY=value lines. Real environment variables win over it.
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, sc.Err()
}

func LoadConfig(path string) (*Config, error) {
	file, err := readEnvFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var problems []string
	get := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		if v := file[k]; v != "" {
			return v
		}
		return def
	}
	num := func(k, def string) float64 {
		n, err := strconv.ParseFloat(get(k, def), 64)
		if err != nil || !(n >= 0 && n < 1e6) {
			problems = append(problems, fmt.Sprintf("%s=%q is not a usable number", k, get(k, def)))
			return 0
		}
		return n
	}
	dur := func(k, def string, unit time.Duration) time.Duration {
		return time.Duration(num(k, def) * float64(unit))
	}
	re := func(k, def string) *regexp.Regexp {
		s := get(k, def)
		if s == "" {
			return nil
		}
		r, err := regexp.Compile("(?i)" + s)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", k, err))
		}
		return r
	}
	csv := func(k string) (out []string) {
		for _, p := range strings.Split(get(k, ""), ",") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				out = append(out, p)
			}
		}
		return
	}

	c := &Config{
		GoveeAPIKey: get("GOVEE_API_KEY", ""),
		// The last two are the older, one-bulb settings.
		Bulbs:       splitList(cmp.Or(get("GOVEE_BULBS", ""), get("GOVEE_LAN_IP", ""), get("GOVEE_DEVICE", ""))),
		BulbCache:   filepath.Join(filepath.Dir(path), "bulbs.json"),
		BlinkMax:    dur("BLINK_MAX_MINUTES", "30", time.Minute),
		AfterAck:    strings.ToLower(get("AFTER_ACK", "restore")),
		NtfyServer:  strings.TrimRight(get("NTFY_SERVER", "https://ntfy.sh"), "/"),
		NotifyTopic: get("NTFY_NOTIFY_TOPIC", ""), AckTopic: get("NTFY_ACK_TOPIC", ""),
		AlertTopic:    get("NTFY_ALERT_TOPIC", ""),
		RemindEvery:   dur("REMIND_MINUTES", "10", time.Minute),
		RemindMax:     int(num("REMIND_MAX", "3")),
		GraphClientID: get("GRAPH_CLIENT_ID", ""), GraphTenant: get("GRAPH_TENANT_ID", "organizations"),
		GraphPoll:      dur("GRAPH_POLL_SECONDS", "60", time.Second),
		GraphTokenFile: get("GRAPH_TOKEN_FILE", filepath.Join(filepath.Dir(path), "graph-token.json")),
		TaskID:         re("TASK_ID_REGEX", `\bWOT\d+`),
		SubjectRegex:   re("MAIL_SUBJECT_REGEX", `\bWOT\d+ assigned to you\b`),
		SubjectAll:     csv("MAIL_SUBJECT_CONTAINS"),
		FromAny:        csv("MAIL_FROM_CONTAINS"),
		Lookback:       dur("MAIL_LOOKBACK_MINUTES", "15", time.Minute),
		HTTPAddr:       get("HTTP_ADDR", ""), HTTPToken: get("HTTP_TOKEN", ""),
		StateFile: get("STATE_FILE", filepath.Join(filepath.Dir(path), "state.json")),
	}
	switch strings.ToLower(get("GRAPH_ENABLED", "false")) {
	case "1", "true", "yes":
		c.GraphEnabled = true
	}
	c.BlinkInterval = dur("BLINK_INTERVAL_SECONDS", "1", time.Second)
	c.BlinkIntervalCloud = dur("BLINK_INTERVAL_SECONDS_CLOUD", "3", time.Second)
	if c.BlinkInterval < 200*time.Millisecond || c.BlinkIntervalCloud < 200*time.Millisecond {
		problems = append(problems, "the blink interval must be at least 0.2 seconds")
	}
	if c.AfterAck != "restore" && c.AfterAck != "off" && c.AfterAck != "none" {
		problems = append(problems, "AFTER_ACK must be restore, off or none")
	}
	if c.HTTPAddr != "" && len(c.HTTPToken) < 16 {
		problems = append(problems, "HTTP_TOKEN must be at least 16 characters when HTTP_ADDR is set")
	}
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	return c, nil
}

func splitList(s string) (out []string) {
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return
}

// CheckRun reports what is missing before the service can do anything useful.
func (c *Config) CheckRun() error {
	var p []string
	if len(c.Bulbs) == 0 && c.NotifyTopic == "" {
		p = append(p, "no way to alert you: set GOVEE_BULBS and/or NTFY_NOTIFY_TOPIC")
	}
	if c.AlertTopic == "" && !c.GraphEnabled && c.HTTPAddr == "" {
		p = append(p, "no source of tasks: set NTFY_ALERT_TOPIC, GRAPH_ENABLED=true or HTTP_ADDR")
	}
	if c.GraphEnabled && c.GraphClientID == "" {
		p = append(p, "GRAPH_ENABLED=true needs GRAPH_CLIENT_ID (or set GRAPH_ENABLED=false)")
	}
	if c.GraphEnabled && c.GraphPoll < 10*time.Second {
		p = append(p, "GRAPH_POLL_SECONDS must be at least 10")
	}
	if c.NotifyTopic != "" && c.AckTopic == "" {
		p = append(p, "NTFY_ACK_TOPIC is needed for the Acknowledge button")
	}
	seen := map[string]bool{}
	for _, t := range []string{c.NotifyTopic, c.AckTopic, c.AlertTopic} {
		if t != "" && seen[t] {
			p = append(p, "the three NTFY topics must all be different")
		}
		seen[t] = true
	}
	if len(p) > 0 {
		return errors.New(strings.Join(p, "\n"))
	}
	return nil
}
