package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeLight struct {
	mu       sync.Mutex
	s        LightState
	captures []LightState
	powers   int
}

func (f *fakeLight) do(fn func()) error { f.mu.Lock(); defer f.mu.Unlock(); fn(); return nil }
func (f *fakeLight) Power(on bool) error {
	return f.do(func() {
		f.powers++
		f.s.OnOff = 0
		if on {
			f.s.OnOff = 1
		}
	})
}
func (f *fakeLight) Color(c RGB, k int) error { return f.do(func() { f.s.Color, f.s.Kelvin = c, k }) }
func (f *fakeLight) Brightness(p int) error   { return f.do(func() { f.s.Brightness = p }) }
func (f *fakeLight) State() (*LightState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captures = append(f.captures, f.s)
	s := f.s
	return &s, nil
}
func (f *fakeLight) now() LightState { f.mu.Lock(); defer f.mu.Unlock(); return f.s }

var warm = LightState{OnOff: 1, Brightness: 40, Kelvin: 2700}
var red = RGB{R: 255}

func testCfg(t *testing.T) *Config {
	t.Helper()
	for _, k := range []string{"GOVEE_BULBS", "GOVEE_LAN_IP", "HTTP_ADDR", "HTTP_TOKEN"} {
		t.Setenv(k, "")
	}
	c, err := LoadConfig(filepath.Join(t.TempDir(), ".env"))
	if err != nil {
		t.Fatal(err)
	}
	c.BlinkInterval = 10 * time.Millisecond
	c.NotifyTopic, c.AckTopic, c.AlertTopic = "notify", "ack", "alert"
	c.FromAny = []string{"service@honorbuilt.com"}
	return c
}

func testApp(t *testing.T, c *Config, l Light) *App {
	var ls []NamedLight
	if l != nil {
		ls = []NamedLight{{"bulb", l}}
	}
	t.Helper()
	st, err := OpenStore(c.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	return NewApp(c, st, ls)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func startLight(a *App) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.lightLoop(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func TestAckingOneTaskKeepsBlinkingForTheOther(t *testing.T) {
	l := &fakeLight{s: warm}
	a := testApp(t, testCfg(t), l)
	defer startLight(a)()
	a.Alert("WOT1", "t", "")
	a.Alert("WOT2", "t", "")
	eventually(t, "red", func() bool { return l.now().Color == red })
	a.Ack("WOT1", "t")
	time.Sleep(100 * time.Millisecond)
	if l.now().Color != red {
		t.Fatal("stopped while WOT2 was still open")
	}
	a.Ack("wot2", "t")
	eventually(t, "restore", func() bool { return a.store.Light() == nil && l.now() == warm })
}

func TestRapidAckAndNewTaskNeverSavesRed(t *testing.T) {
	l := &fakeLight{s: warm}
	a := testApp(t, testCfg(t), l)
	stop := startLight(a)
	for i := 0; i < 8; i++ {
		id := fmt.Sprint("WOT", i)
		a.Alert(id, "t", "")
		time.Sleep(time.Duration(i*7) * time.Millisecond)
		a.Ack(id, "t")
	}
	stop()
	for _, c := range l.captures {
		if c != warm {
			t.Fatalf("captured %+v as the normal state", c)
		}
	}
	if l.now() != warm {
		t.Fatalf("ended as %+v", l.now())
	}
}

func TestCrashMidBlinkStillRestoresOriginal(t *testing.T) {
	c := testCfg(t)
	a := testApp(t, c, &fakeLight{s: warm})
	a.Alert("WOT1", "t", "")
	a.captureLights() // then the power goes out while the bulb is red
	l := &fakeLight{s: LightState{OnOff: 1, Brightness: 100, Color: red}}
	b := testApp(t, c, l)
	if len(b.store.Open()) != 1 {
		t.Fatal("open task was forgotten")
	}
	defer startLight(b)()
	eventually(t, "blinking resumes", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.powers > 2 })
	b.Ack("WOT1", "t")
	eventually(t, "restore", func() bool { return b.store.Light() == nil && l.now() == warm })
}

func TestBlinkTimeoutAndRealert(t *testing.T) {
	c := testCfg(t)
	c.BlinkMax = 150 * time.Millisecond
	l := &fakeLight{s: warm}
	a := testApp(t, c, l)
	defer startLight(a)()
	a.Alert("WOT1", "t", "")
	eventually(t, "red", func() bool { return l.now().Color == red })
	eventually(t, "timeout", func() bool { return l.now() == warm })
	if len(a.store.Open()) != 1 {
		t.Fatal("a timeout must not count as an acknowledgment")
	}
	if !a.store.Add("WOT1", "t", "", c.BlinkMax) {
		t.Fatal("a stale task assigned again should alert again")
	}
}

// fakeNtfy behaves like the real server: publish by JSON or topic, stream, since=.
type fakeNtfy struct {
	mu   sync.Mutex
	log  []ntfyEvent
	push []map[string]any
	fail int
	t    int64
}

func (f *fakeNtfy) add(topic, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t++
	f.log = append(f.log, ntfyEvent{ID: fmt.Sprint("e", len(f.log)), Time: f.t, Event: "message", Topic: topic, Message: msg})
}

func (f *fakeNtfy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/" {
			f.add(r.URL.Path[1:], string(b))
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail > 0 {
			f.fail--
			http.Error(w, "busy", 500)
			return
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		f.push = append(f.push, m)
		return
	}
	topics := "," + strings.TrimSuffix(r.URL.Path[1:], "/json") + ","
	f.mu.Lock()
	next := len(f.log)
	if s := r.URL.Query().Get("since"); s != "" {
		next = 0 // unknown cursor: replay everything
		for i, e := range f.log {
			if e.ID == s {
				next = i + 1
			}
		}
	}
	f.mu.Unlock()
	fmt.Fprintln(w, `{"id":"x","event":"open"}`)
	for r.Context().Err() == nil {
		f.mu.Lock()
		for ; next < len(f.log); next++ {
			if strings.Contains(topics, ","+f.log[next].Topic+",") {
				_ = json.NewEncoder(w).Encode(f.log[next])
			}
		}
		f.mu.Unlock()
		w.(http.Flusher).Flush()
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fakeNtfy) pushes() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.push...)
}

func TestPhoneRoundTripThroughNtfy(t *testing.T) {
	f := &fakeNtfy{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := testCfg(t)
	c.NtfyServer = srv.URL
	l := &fakeLight{s: warm}
	a := testApp(t, c, l)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ready := make(chan struct{})
	go func() { a.ntfyLoop(ctx, ready); close(done) }()
	go a.notifyLoop(ctx)
	stop := startLight(a)
	<-ready

	f.add("alert", "WOT0026519 assigned to you\nCustomer: secret address")
	eventually(t, "push", func() bool { return len(f.pushes()) == 1 })
	p := f.pushes()[0]
	if raw, _ := json.Marshal(p); strings.Contains(string(raw), "secret") {
		t.Fatal("email text leaked into the push")
	}
	act := p["actions"].([]any)[0].(map[string]any)
	if p["message"] != "WOT0026519" || act["body"] != "WOT0026519" {
		t.Fatalf("bad push: %v", p)
	}
	eventually(t, "red", func() bool { return l.now().Color == red })
	resp, err := http.Post(act["url"].(string), "", strings.NewReader(act["body"].(string))) // tap
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	eventually(t, "restore", func() bool { return len(a.store.Open()) == 0 && l.now() == warm })
	stop()
	cancel()
	<-done

	// While the Pi is off: one task comes and goes, another stays open.
	f.add("alert", "WOT7 assigned to you")
	f.add("ack", "WOT7")
	f.add("alert", "WOT8 assigned to you")
	b := testApp(t, c, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go b.ntfyLoop(ctx2, nil)
	eventually(t, "catch up", func() bool { return b.store.Cursor().Time == 5 })
	if o := b.store.Open(); len(o) != 1 || o[0].ID != "WOT8" {
		t.Fatalf("open after catching up: %+v", o)
	}
}

func TestReplayedHistoryIsIgnored(t *testing.T) {
	a := testApp(t, testCfg(t), nil)
	a.store.SetCursor(Cursor{ID: "gone", Time: 100})
	a.handleNtfy(ntfyEvent{ID: "old", Time: 50, Topic: "alert", Message: "WOT1"})
	if len(a.store.Open()) != 0 {
		t.Fatal("old alert came back")
	}
}

func TestFailedPushIsRetriedAndRemindersStop(t *testing.T) {
	f := &fakeNtfy{fail: 1}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := testCfg(t)
	c.NtfyServer, c.RemindEvery, c.RemindMax = srv.URL, time.Millisecond, 2
	a := testApp(t, c, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.notifyLoop(ctx)
	a.Alert("WOT1", "t", "")
	eventually(t, "failure", func() bool { o := a.store.Open(); return time.Until(o[0].NextNotify) > 20*time.Second })
	if a.store.Open()[0].Pushes != 0 {
		t.Fatal("a failed push was counted")
	}
	a.store.Notified("WOT1", false, time.Now())
	for i := 0; i < 20; i++ {
		poke(a.wakeNotify)
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(f.pushes()); n != 3 {
		t.Fatalf("want 1 push + 2 reminders, got %d", n)
	}
}

func TestGraphNewReadAndDeletedMail(t *testing.T) {
	var mu sync.Mutex
	read := map[string]bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"AT","refresh_token":"RT2","expires_in":3600}`)
	})
	mux.HandleFunc("GET /me/messages", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Query().Get("$filter"), "receivedDateTime ge ") || r.Header.Get("Authorization") != "Bearer AT" {
			http.Error(w, "bad", 400)
			return
		}
		m := func(id, s, from string) string {
			return fmt.Sprintf(`{"id":%q,"subject":%q,"from":{"emailAddress":{"address":%q}}}`, id, s, from)
		}
		fmt.Fprintf(w, `{"value":[%s,%s,%s,%s]}`,
			m("m1", "WOT1 assigned to you", "Service@HonorBuilt.com"), m("m2", "WOT2 assigned to you", "service@honorbuilt.com"),
			m("m3", "WOT3 assigned to you", "phish@evil.com"), m("m4", "Lunch?", "service@honorbuilt.com"))
	})
	mux.HandleFunc("GET /me/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "m2" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"isRead":%v}`, read[r.PathValue("id")])
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := testCfg(t)
	a := testApp(t, c, nil)
	g := &Graph{cfg: c, app: a, login: srv.URL, api: srv.URL}
	ctx := context.Background()
	if err := g.pollNew(ctx); err == nil {
		t.Fatal("should ask for a sign-in")
	}
	if err := os.WriteFile(c.GraphTokenFile, []byte(`{"refresh_token":"RT"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := g.pollNew(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(a.store.Open()); n != 2 {
		t.Fatalf("want 2 tasks, got %d", n)
	}
	if err := g.pollRead(ctx); err != nil {
		t.Fatal(err)
	}
	if o := a.store.Open(); len(o) != 1 || o[0].ID != "WOT1" {
		t.Fatalf("after deleting m2: %+v", o)
	}
	a.Ack("WOT1", "phone")
	if err := g.pollNew(ctx); err != nil || len(a.store.Open()) != 0 {
		t.Fatal("an acknowledged but unread email alerted again", err)
	}
}

func TestLANProtocol(t *testing.T) {
	bulb, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer bulb.Close()
	free, _ := net.ListenUDP("udp4", &net.UDPAddr{})
	port := free.LocalAddr().(*net.UDPAddr).Port
	free.Close()
	got := make(chan string, 10)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := bulb.ReadFromUDP(buf)
			if err != nil {
				return
			}
			got <- string(buf[:n])
			if strings.Contains(string(buf[:n]), "devStatus") {
				_, _ = bulb.WriteToUDP([]byte(`{"msg":{"cmd":"devStatus","data":{"onOff":1,"brightness":40,"color":{"r":0,"g":0,"b":0},"colorTemInKelvin":2700}}}`),
					&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
			}
		}
	}()
	old := hub
	hub = &replyHub{port: port, waiting: map[string]chan LightState{}}
	defer func() { hub = old }()
	l := &lanLight{ip: "127.0.0.1", port: bulb.LocalAddr().(*net.UDPAddr).Port}
	s, err := l.State()
	if err != nil || *s != warm {
		t.Fatalf("%+v %v", s, err)
	}
	<-got
	_ = l.Power(true)
	if m := <-got; m != `{"msg":{"cmd":"turn","data":{"value":1}}}` {
		t.Fatal(m)
	}
}

func TestHTTPNeedsToken(t *testing.T) {
	c := testCfg(t)
	c.HTTPToken = "0123456789abcdef"
	a := testApp(t, c, nil)
	for token, want := range map[string]int{"": 401, "wrong": 401, c.HTTPToken: 200} {
		r := httptest.NewRequest("POST", "/alert", strings.NewReader("WOT5"))
		r.Header.Set("X-Auth-Token", token)
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("token %q: got %d", token, w.Code)
		}
	}
	if len(a.store.Open()) != 1 {
		t.Fatal("alert not recorded")
	}
}

func TestAugustEnvFileStillLoads(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	body := "GOVEE_LAN_IP=10.0.0.5\r\nAFTER_ACK=off\r\nBLINK_INTERVAL_SECONDS=1.0\r\n# note\r\nMAIL_SUBJECT_REGEX=\\bWOT\\d+ assigned to you\\b\r\nGRAPH_TOKEN_CACHE=~/.x\r\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Bulbs) != 1 || c.Bulbs[0] != "10.0.0.5" || c.AfterAck != "off" || !c.MailMatches("WOT0026519 assigned to you", "a@b") || c.MailMatches("Lunch", "a@b") {
		t.Fatalf("%+v", c)
	}
}

func TestSweepTargets(t *testing.T) {
	for cidr, want := range map[string]int{"192.168.1.20/24": 254, "10.1.2.3/16": 254, "192.168.1.70/26": 64} {
		ip, n, _ := net.ParseCIDR(cidr)
		got := sweepTargets(ip, n.Mask)
		if len(got) != want {
			t.Errorf("%s: got %d addresses, want %d", cidr, len(got), want)
		}
	}
}

// fakeGovee stands in for Govee's cloud and the home network.
func fakeGovee(t *testing.T, found map[string]lanFound) *bool {
	t.Helper()
	down := new(bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *down || r.Header.Get("Govee-API-Key") != "key" {
			http.Error(w, "no", 401)
			return
		}
		fmt.Fprint(w, `{"code":200,"data":[
			{"sku":"H6008","device":"AA:01","deviceName":"Living Room 1","type":"devices.types.light"},
			{"sku":"H6008","device":"AA:02","deviceName":"Living Room 2","type":"devices.types.light"},
			{"sku":"H6008","device":"AA:03","deviceName":"Bedroom","type":"devices.types.light"},
			{"sku":"H5080","device":"AA:04","deviceName":"Plug","type":"devices.types.socket"}]}`)
	}))
	oldURL, oldScan := goveeCloud, scan
	goveeCloud = srv.URL
	scan = func(time.Duration, func(string, ...any)) (map[string]lanFound, error) { return found, nil }
	t.Cleanup(func() { srv.Close(); goveeCloud, scan = oldURL, oldScan })
	return down
}

func twoFound() map[string]lanFound {
	return map[string]lanFound{"10.0.0.1": {"10.0.0.1", "aa:01", "H6008"}, "10.0.0.2": {"10.0.0.2", "AA:02", "H6008"}}
}

func TestBulbsAreFoundByName(t *testing.T) {
	found := twoFound()
	down := fakeGovee(t, found)
	c := testCfg(t)
	c.GoveeAPIKey, c.Bulbs = "key", []string{"living room 1", "Living Room 2"}
	ls, ok := ResolveBulbs(c)
	if !ok || len(ls) != 2 || ls[0].Light.(*lanLight).ip != "10.0.0.1" || ls[1].Light.(*lanLight).ip != "10.0.0.2" {
		t.Fatalf("%v %+v", ok, ls)
	}
	// Router hands out a new address.
	delete(found, "10.0.0.1")
	found["10.0.0.9"] = lanFound{"10.0.0.9", "AA:01", "H6008"}
	relocate(ls)
	if ip := ls[0].Light.(*lanLight).addr(); ip != "10.0.0.9" {
		t.Fatal("did not follow the bulb to its new address:", ip)
	}
	// Govee's cloud goes down and the bulbs don't answer: remembered ones are used.
	*down = true
	for k := range found {
		delete(found, k)
	}
	if ls, ok = ResolveBulbs(c); !ok || len(ls) != 2 {
		t.Fatal("forgot the bulbs when the cloud was down")
	}
	c.Bulbs = []string{"Living Room 1", "Kitchen"}
	if ls, ok = ResolveBulbs(c); ok || len(ls) != 1 {
		t.Fatal("one wrong name should be reported and not break the other bulb")
	}
}

func TestSeveralBulbsAreEachRestored(t *testing.T) {
	c := testCfg(t)
	st, err := OpenStore(c.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	blue := LightState{OnOff: 1, Brightness: 80, Color: RGB{B: 255}}
	off := LightState{Brightness: 10, Kelvin: 4000}
	l1, l2 := &fakeLight{s: blue}, &fakeLight{s: off}
	a := NewApp(c, st, []NamedLight{{"one", l1}, {"two", l2}})
	defer startLight(a)()
	a.Alert("WOT1", "t", "")
	eventually(t, "both red", func() bool { return l1.now().Color == red && l2.now().Color == red })
	a.Ack("WOT1", "t")
	eventually(t, "both restored", func() bool { return l1.now() == blue && l2.now() == off })
}

func TestSetupWritesNamesAndKeepsOtherSettings(t *testing.T) {
	fakeGovee(t, twoFound())
	p := filepath.Join(t.TempDir(), ".env")
	old := "# mine\r\nGOVEE_API_KEY=key\r\nAFTER_ACK=off\r\nNTFY_NOTIFY_TOPIC=keepme\r\nGRAPH_ENABLED=true\r\nCUSTOM=1\r\n"
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	// keep key, a bad pick, a good pick, restore, keep sender, task prefix
	if err := Setup(p, strings.NewReader("\n9\n2,3\ny\n\nTKT-\n"), &out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	for _, want := range []string{"# mine\n", "CUSTOM=1\n", "NTFY_NOTIFY_TOPIC=keepme\n", "GOVEE_BULBS=Living Room 1, Living Room 2\n",
		"AFTER_ACK=restore\n", "GRAPH_ENABLED=false\n", "NTFY_ALERT_TOPIC=conch-"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in:\n%s\n%s", want, b, out.String())
		}
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckRun(); err != nil {
		t.Fatal(err)
	}
	if len(c.Bulbs) != 2 || c.TaskID.FindString("New: tkt-55 for you") != "tkt-55" {
		t.Fatalf("%+v", c)
	}
	// Brand new user without an API key, who cancels halfway: nothing is written.
	p2 := filepath.Join(t.TempDir(), ".env")
	if err := Setup(p2, strings.NewReader("\n"), io.Discard); err == nil {
		t.Fatal("expected cancel")
	}
	if _, err := os.Stat(p2); err == nil {
		t.Fatal("cancelled setup wrote a file")
	}
	if err := Setup(p2, strings.NewReader("\nall\n\n\n\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if c, err = LoadConfig(p2); err != nil || c.CheckRun() != nil || strings.Join(c.Bulbs, "+") != "10.0.0.1+10.0.0.2" {
		t.Fatalf("%v %+v", err, c.Bulbs)
	}
}

// fakeCloudBulb acts like one bulb behind Govee's cloud. While stale is set,
// it keeps reporting that state, whatever the bulb was told to do.
type fakeCloudBulb struct {
	fakeLight
	stale *LightState
	fail  int
	calls int
}

func (f *fakeCloudBulb) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Payload struct {
			SKU, Device string
			Capability  struct {
				Instance string
				Value    int
			}
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&q)
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Govee-API-Key") != "k" || q.Payload.SKU != "H6008" || q.Payload.Device != "D" {
		http.Error(w, "bad request", 400)
		return
	}
	if r.URL.Path == "/device/state" {
		s := f.s
		if f.stale != nil {
			s = *f.stale
		}
		c := func(name string, v any) map[string]any {
			return map[string]any{"instance": name, "state": map[string]any{"value": v}}
		}
		rgb := int(s.Color.R)<<16 | int(s.Color.G)<<8 | int(s.Color.B)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "payload": map[string]any{"capabilities": []any{
			c("online", true), c("powerSwitch", s.OnOff), c("brightness", s.Brightness),
			c("colorRgb", rgb), c("colorTemperatureK", s.Kelvin), c("lightScene", "")}}})
		return
	}
	f.calls++
	if f.fail > 0 {
		f.fail--
		fmt.Fprint(w, `{"code":429,"message":"too many requests"}`)
		return
	}
	v := q.Payload.Capability.Value
	switch q.Payload.Capability.Instance {
	case "powerSwitch":
		f.s.OnOff = v
	case "brightness":
		f.s.Brightness = v
	case "colorRgb":
		f.s.Color, f.s.Kelvin = RGB{uint8(v >> 16), uint8(v >> 8), uint8(v)}, 0
	case "colorTemperatureK":
		f.s.Color, f.s.Kelvin = RGB{}, v
	}
	fmt.Fprint(w, `{"code":200,"message":"success"}`)
}

func cloudApp(t *testing.T, f *fakeCloudBulb) *App {
	t.Helper()
	srv := httptest.NewServer(f)
	old := goveeCloud
	goveeCloud = srv.URL
	t.Cleanup(func() { srv.Close(); goveeCloud = old })
	c := testCfg(t)
	c.BlinkIntervalCloud = 10 * time.Millisecond
	return testApp(t, c, &cloudLight{key: "k", device: "D", sku: "H6008"})
}

func TestCloudBulbIsRestored(t *testing.T) {
	for name, start := range map[string]LightState{
		"white": warm,
		"color": {OnOff: 1, Brightness: 70, Color: RGB{10, 20, 200}},
		"off":   {OnOff: 0, Brightness: 55, Color: RGB{1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeCloudBulb{fakeLight: fakeLight{s: start}}
			a := cloudApp(t, f)
			defer startLight(a)()
			a.Alert("WOT1", "t", "")
			eventually(t, "red", func() bool { return f.now().Color == red })
			a.Ack("WOT1", "t")
			eventually(t, "restore", func() bool { return a.store.Light() == nil && f.now() == start })
		})
	}
}

func TestCloudSceneGoesBackToWarmWhite(t *testing.T) {
	f := &fakeCloudBulb{fakeLight: fakeLight{s: LightState{OnOff: 1, Brightness: 30}}}
	st, err := cloudApp(t, f).lights[0].State()
	if err != nil || *st != (LightState{OnOff: 1, Brightness: 30, Kelvin: 2700}) {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestCloudLagNeverSavesRed(t *testing.T) {
	f := &fakeCloudBulb{fakeLight: fakeLight{s: warm}}
	a := cloudApp(t, f)
	defer startLight(a)()
	a.Alert("WOT1", "t", "")
	eventually(t, "red", func() bool { return f.now().Color == red })
	a.Ack("WOT1", "t")
	eventually(t, "restore", func() bool { return a.store.Light() == nil && f.now() == warm })
	f.mu.Lock()
	f.stale = &LightState{OnOff: 1, Brightness: 100, Color: red}
	f.mu.Unlock()
	a.Alert("WOT2", "t", "")
	eventually(t, "red again", func() bool { return f.now().Color == red })
	a.Ack("WOT2", "t")
	eventually(t, "second restore", func() bool { return a.store.Light() == nil && f.now() == warm })
}

func TestCloudRestoreIsRetried(t *testing.T) {
	f := &fakeCloudBulb{fakeLight: fakeLight{s: LightState{OnOff: 1, Brightness: 100, Color: red}}, fail: 1}
	a := cloudApp(t, f)
	a.store.SetLight(&SavedLight{States: map[string]*LightState{"bulb": &warm}})
	a.settleLights()
	if f.now() != warm {
		t.Fatalf("ended as %+v", f.now())
	}
	f.calls = 0
	a.settleLights() // nothing saved, so it is only switched off, once
	if f.calls != 1 || f.now().OnOff != 0 {
		t.Fatalf("%d calls, %+v", f.calls, f.now())
	}
}
