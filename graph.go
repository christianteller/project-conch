package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const graphScope = "offline_access https://graph.microsoft.com/Mail.Read"

var errGone = errors.New("message is gone")

// Graph watches your own inbox, read-only, using a sign-in you approve.
type Graph struct {
	cfg       *Config
	app       *App
	login     string
	api       string
	access    string
	expires   time.Time
	warnLogin bool
}

func NewGraph(cfg *Config, app *App) *Graph {
	return &Graph{cfg: cfg, app: app, api: "https://graph.microsoft.com/v1.0",
		login: "https://login.microsoftonline.com/" + url.PathEscape(cfg.GraphTenant) + "/oauth2/v2.0"}
}

type tokenReply struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int    `json:"expires_in"`
	Error   string `json:"error"`
	Detail  string `json:"error_description"`
}

func postForm(ctx context.Context, u string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (g *Graph) accept(t tokenReply) error {
	g.access = t.Access
	g.expires = time.Now().Add(time.Duration(t.Expires)*time.Second - 2*time.Minute)
	if t.Refresh == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]string{"refresh_token": t.Refresh})
	return writeFileAtomic(g.cfg.GraphTokenFile, b)
}

// Login runs the one-time "enter this code" sign-in.
func (g *Graph) Login(ctx context.Context) error {
	var d struct {
		Device   string `json:"device_code"`
		Message  string `json:"message"`
		Interval int    `json:"interval"`
		Expires  int    `json:"expires_in"`
		Detail   string `json:"error_description"`
	}
	err := postForm(ctx, g.login+"/devicecode", url.Values{"client_id": {g.cfg.GraphClientID}, "scope": {graphScope}}, &d)
	if err != nil {
		return err
	}
	if d.Device == "" {
		return errors.New(d.Detail)
	}
	fmt.Println(d.Message)
	every := time.Duration(max(d.Interval, 1)) * time.Second
	for end := time.Now().Add(time.Duration(d.Expires) * time.Second); time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
		var t tokenReply
		err := postForm(ctx, g.login+"/token", url.Values{"client_id": {g.cfg.GraphClientID},
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {d.Device}}, &t)
		switch {
		case err != nil:
			return err
		case t.Access != "":
			return g.accept(t)
		case t.Error == "slow_down":
			every += 5 * time.Second
		case t.Error != "authorization_pending":
			return errors.New(t.Detail)
		}
	}
	return errors.New("the sign-in code expired")
}

var errNeedLogin = errors.New(`not signed in to Microsoft: run the "login" command once`)

func (g *Graph) token(ctx context.Context) (string, error) {
	if g.access != "" && time.Now().Before(g.expires) {
		return g.access, nil
	}
	b, err := os.ReadFile(g.cfg.GraphTokenFile)
	if err != nil {
		return "", errNeedLogin
	}
	var f struct {
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(b, &f) != nil || f.Refresh == "" {
		return "", errNeedLogin
	}
	var t tokenReply
	if err := postForm(ctx, g.login+"/token", url.Values{"client_id": {g.cfg.GraphClientID},
		"grant_type": {"refresh_token"}, "refresh_token": {f.Refresh}, "scope": {graphScope}}, &t); err != nil {
		return "", err
	}
	if t.Access == "" {
		return "", fmt.Errorf("%w (%s)", errNeedLogin, t.Error)
	}
	return t.Access, g.accept(t)
}

func (g *Graph) get(ctx context.Context, u string, out any) error {
	tok, err := g.token(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	// Keeps a message's ID the same when it is moved to another folder.
	req.Header.Set("Prefer", `IdType="ImmutableId"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200:
		return json.NewDecoder(resp.Body).Decode(out)
	case 404:
		return errGone
	case 401:
		g.access = ""
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return fmt.Errorf("Microsoft Graph said %s: %s", resp.Status, msg)
}

func (c *Config) MailMatches(subject, from string) bool {
	if c.SubjectRegex != nil && !c.SubjectRegex.MatchString(subject) {
		return false
	}
	subject, from = strings.ToLower(subject), strings.ToLower(from)
	for _, s := range c.SubjectAll {
		if !strings.Contains(subject, s) {
			return false
		}
	}
	for _, s := range c.FromAny {
		if strings.Contains(from, s) {
			return true
		}
	}
	return len(c.FromAny) == 0
}

func (g *Graph) pollNew(ctx context.Context) error {
	now := time.Now()
	since := now.Add(-g.cfg.Lookback)
	// After downtime, reach back to the last good check, up to a day.
	if last := g.app.store.LastPoll(); !last.IsZero() && last.Add(-time.Minute).Before(since) {
		since = last.Add(-time.Minute)
		if oldest := now.Add(-24 * time.Hour); since.Before(oldest) {
			since = oldest
		}
	}
	q := url.Values{
		"$filter":  {"receivedDateTime ge " + since.UTC().Format(time.RFC3339) + " and isRead eq false"},
		"$orderby": {"receivedDateTime desc"},
		"$select":  {"id,subject,from"},
		"$top":     {"50"},
	}
	next := g.api + "/me/messages?" + strings.ReplaceAll(q.Encode(), "+", "%20")
	for next != "" {
		var page struct {
			Next  string `json:"@odata.nextLink"`
			Value []struct {
				ID      string `json:"id"`
				Subject string `json:"subject"`
				From    struct {
					Email struct {
						Address string `json:"address"`
					} `json:"emailAddress"`
				} `json:"from"`
			} `json:"value"`
		}
		if err := g.get(ctx, next, &page); err != nil {
			return err
		}
		for _, m := range page.Value {
			if g.cfg.MailMatches(m.Subject, m.From.Email.Address) && !g.app.store.MailSeen(m.ID) {
				g.app.Alert(g.app.taskID(m.Subject, m.ID), "email", m.ID)
				g.app.store.MarkMail(m.ID)
			}
		}
		next = page.Next
	}
	g.app.store.SetLastPoll(now)
	return nil
}

// pollRead acknowledges a task once its email has been read or deleted.
func (g *Graph) pollRead(ctx context.Context) error {
	for _, t := range g.app.store.Open() {
		for _, id := range t.MailIDs {
			var m struct {
				IsRead bool `json:"isRead"`
			}
			err := g.get(ctx, g.api+"/me/messages/"+url.PathEscape(id)+"?$select=isRead", &m)
			if err != nil && !errors.Is(err, errGone) {
				return err
			}
			if m.IsRead || errors.Is(err, errGone) {
				g.app.Ack(t.ID, "reading the email")
				break
			}
		}
	}
	return nil
}

func (g *Graph) Loop(ctx context.Context) {
	for {
		err := g.pollRead(ctx)
		if err == nil {
			err = g.pollNew(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNeedLogin) {
			if !g.warnLogin {
				log.Printf("email watching is paused: %v", err)
			}
			g.warnLogin = true
		} else if err != nil {
			log.Printf("email check failed, will retry: %v", err)
		} else {
			g.warnLogin = false
		}
		wait := g.cfg.GraphPoll
		if len(g.app.store.Open()) > 0 {
			wait = min(wait, 15*time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
