package main

import (
	"bufio"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

//go:embed .env.example
var envTemplate string

// updateEnv changes only the given settings and keeps everything else,
// including comments. A new file starts from .env.example.
func updateEnv(path string, set map[string]string, order []string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		b, err = []byte(envTemplate), nil
	}
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
	done := map[string]bool{}
	for i, l := range lines {
		k, _, ok := strings.Cut(l, "=")
		k = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(k, "\ufeff"), "export "))
		if v, want := set[k]; ok && want {
			lines[i], done[k] = k+"="+v, true
		}
	}
	for _, k := range order {
		if v, want := set[k]; want && !done[k] {
			lines = append(lines, k+"="+v)
		}
	}
	return writeFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"))
}

// pickBulbs understands "all" or numbers such as "1, 3".
func pickBulbs(answer string, bulbs []Bulb) ([]Bulb, error) {
	if strings.EqualFold(strings.TrimSpace(answer), "all") {
		return bulbs, nil
	}
	var out []Bulb
	seen := map[int]bool{}
	for _, f := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > len(bulbs) {
			return nil, fmt.Errorf("%q isn't on the list", f)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, bulbs[n-1])
		}
	}
	return out, nil
}

// bulbSetting is how a bulb is written in .env: by name when that is clear.
func bulbSetting(b Bulb, all []Bulb) string {
	same := 0
	for _, o := range all {
		if strings.EqualFold(o.Name, b.Name) {
			same++
		}
	}
	if b.Name != "" && same == 1 && !strings.ContainsAny(b.Name, `,"'#`) {
		return b.Name
	}
	if b.Name != "" {
		return b.Device
	}
	return b.IP
}

func Setup(path string, in io.Reader, w io.Writer) error {
	cur, err := readEnvFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	set := map[string]string{}
	order := []string{"GOVEE_API_KEY", "GOVEE_BULBS", "AFTER_ACK", "NTFY_NOTIFY_TOPIC", "NTFY_ACK_TOPIC",
		"NTFY_ALERT_TOPIC", "MAIL_FROM_CONTAINS", "TASK_ID_REGEX", "MAIL_SUBJECT_REGEX", "GRAPH_ENABLED"}
	sc := bufio.NewScanner(in)
	ask := func(q string) (string, error) {
		fmt.Fprint(w, q+"\n> ")
		if !sc.Scan() {
			return "", errors.New("setup was cancelled, nothing was changed")
		}
		return strings.TrimSpace(sc.Text()), nil
	}

	fmt.Fprintln(w, "Project Conch setup. Press Enter to keep the current setting.")

	// Bulbs
	key := cur["GOVEE_API_KEY"]
	q := "\nGovee API key, so your bulbs can be listed by name.\nIn the Govee Home app: profile > settings > Apply for API Key. It comes by email.\nPress Enter to go without names."
	if key != "" {
		q = "\nYou already have a Govee API key saved. Press Enter to keep it, or paste a new one."
	}
	a, err := ask(q)
	if err != nil {
		return err
	}
	if a != "" {
		key = a
		set["GOVEE_API_KEY"] = a
	}
	fmt.Fprintln(w, "\nLooking for bulbs...")
	bulbs := findBulbs(key, w)
	if len(bulbs) == 0 {
		fmt.Fprintln(w, "\nNo bulbs found. The rest of setup still works. Turn on LAN Control in the Govee\nHome app, then run setup again to pick your bulbs.")
	} else {
		showBulbs(bulbs, w)
		q := "\nWhich bulbs should blink when a task comes in? Type numbers such as 1,2 or all."
		if cur["GOVEE_BULBS"] != "" {
			q += "\nNow: " + cur["GOVEE_BULBS"]
		}
		for {
			a, err := ask(q)
			if err != nil {
				return err
			}
			picked, perr := pickBulbs(a, bulbs)
			if perr != nil {
				fmt.Fprintln(w, perr)
				continue
			}
			if len(picked) > 0 {
				var names []string
				for _, b := range picked {
					names = append(names, bulbSetting(b, bulbs))
				}
				set["GOVEE_BULBS"] = strings.Join(names, ", ")
			}
			break
		}
	}
	a, err = ask("\nAfterwards, put the bulbs back to how they were (Y), or turn them off (n)?")
	if err != nil {
		return err
	}
	if l := strings.ToLower(a); strings.HasPrefix(l, "n") {
		set["AFTER_ACK"] = "off"
	} else if strings.HasPrefix(l, "y") || cur["AFTER_ACK"] == "" {
		set["AFTER_ACK"] = "restore"
	}

	// Emails
	from := cur["MAIL_FROM_CONTAINS"]
	if from == "" {
		from = "service@honorbuilt.com"
	}
	a, err = ask("\nWhich address do your task emails come from?\nNow: " + from)
	if err != nil {
		return err
	}
	if a == "" {
		a = from
	}
	set["MAIL_FROM_CONTAINS"] = a
	a, err = ask("\nWhat do your task numbers start with? For example, WOT for WOT0026519.\nPress Enter to keep the current pattern.")
	if err != nil {
		return err
	}
	if a != "" {
		p := `\b` + regexp.QuoteMeta(a) + `\d+`
		set["TASK_ID_REGEX"], set["MAIL_SUBJECT_REGEX"] = p, p
	}

	// Phone
	topic := func(k string) string {
		if cur[k] != "" {
			return cur[k]
		}
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		set[k] = "conch-" + hex.EncodeToString(b)
		return set[k]
	}
	notify := topic("NTFY_NOTIFY_TOPIC")
	topic("NTFY_ACK_TOPIC")
	alert := topic("NTFY_ALERT_TOPIC")
	if cur["GRAPH_CLIENT_ID"] == "" {
		set["GRAPH_ENABLED"] = "false"
	}

	if err := updateEnv(path, set, order); err != nil {
		return err
	}
	fmt.Fprintf(w, `
Saved to %s. Keep that file private.

On your phone, install the ntfy app and subscribe to:
  %s
In Power Automate, send new tasks to:
  https://ntfy.sh/%s

Next, try:  conch test-blink   then   conch test-alert
`, path, notify, alert)
	return nil
}
