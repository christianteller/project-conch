package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type RGB struct {
	R uint8 `json:"r"`
	G uint8 `json:"g"`
	B uint8 `json:"b"`
}

// LightState matches the bulb's devStatus reply.
type LightState struct {
	OnOff      int `json:"onOff"`
	Brightness int `json:"brightness"`
	Color      RGB `json:"color"`
	Kelvin     int `json:"colorTemInKelvin"`
}

type Light interface {
	Power(on bool) error
	Color(c RGB, kelvin int) error
	Brightness(pct int) error
	State() (*LightState, error)
}

// ---- LAN: JSON over UDP. Needs "LAN Control" on in the Govee Home app. ----

type lanLight struct {
	mu     sync.Mutex
	ip     string
	device string // Govee's ID, used to find the bulb again if its IP changes
	port   int
}

func (l *lanLight) addr() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ip
}

func (l *lanLight) setAddr(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ip = ip
}

func lanMessage(cmd string, data any) []byte {
	b, _ := json.Marshal(map[string]any{"msg": map[string]any{"cmd": cmd, "data": data}})
	return b
}

func (l *lanLight) send(cmd string, data any) error {
	conn, err := net.Dial("udp4", net.JoinHostPort(l.addr(), strconv.Itoa(l.port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write(lanMessage(cmd, data))
	return err
}

func (l *lanLight) Power(on bool) error {
	v := 0
	if on {
		v = 1
	}
	return l.send("turn", map[string]int{"value": v})
}

func (l *lanLight) Color(c RGB, kelvin int) error {
	return l.send("colorwc", map[string]any{"color": c, "colorTemInKelvin": kelvin})
}

func (l *lanLight) Brightness(pct int) error {
	return l.send("brightness", map[string]int{"value": min(max(pct, 1), 100)})
}

// State asks up to three times, because UDP packets can get lost.
func (l *lanLight) State() (*LightState, error) {
	ip := l.addr()
	replies, err := hub.join(ip)
	if err != nil {
		return nil, err
	}
	defer hub.leave(ip)
	for try := 0; try < 3; try++ {
		if err := l.send("devStatus", struct{}{}); err != nil {
			return nil, err
		}
		select {
		case st := <-replies:
			return &st, nil
		case <-time.After(700 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("no answer from %s", ip)
}

// lanPort guards UDP port 4002, where every bulb sends its replies.
var lanPort sync.Mutex

// replyHub shares that one port between bulbs that are asked at the same time.
type replyHub struct {
	port    int
	mu      sync.Mutex
	conn    *net.UDPConn
	waiting map[string]chan LightState
}

var hub = &replyHub{port: 4002, waiting: map[string]chan LightState{}}

func (h *replyHub) join(ip string) (chan LightState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == nil {
		lanPort.Lock()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: h.port})
		if err != nil {
			lanPort.Unlock()
			return nil, fmt.Errorf("port %d is busy (is another Govee program running?): %w", h.port, err)
		}
		h.conn = conn
		go h.read(conn)
	}
	c := make(chan LightState, 1)
	h.waiting[ip] = c
	return c, nil
}

func (h *replyHub) leave(ip string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.waiting, ip)
	if len(h.waiting) == 0 && h.conn != nil {
		h.conn.Close()
		h.conn = nil
		lanPort.Unlock()
	}
}

func (h *replyHub) read(conn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(10 * time.Millisecond) // Windows reports unreachable bulbs here
			continue
		}
		var r struct {
			Msg struct {
				Cmd  string     `json:"cmd"`
				Data LightState `json:"data"`
			} `json:"msg"`
		}
		if json.Unmarshal(buf[:n], &r) != nil || r.Msg.Cmd != "devStatus" {
			continue
		}
		h.mu.Lock()
		if c := h.waiting[from.IP.String()]; c != nil {
			select {
			case c <- r.Msg.Data:
			default:
			}
		}
		h.mu.Unlock()
	}
}

// sweepTargets lists the addresses on a network, limited to the 254 around ip
// when the network is larger than that.
func sweepTargets(ip net.IP, mask net.IPMask) []net.IP {
	ip = ip.To4()
	if ones, _ := mask.Size(); ones < 24 {
		mask = net.CIDRMask(24, 32)
	}
	var out []net.IP
	n := &net.IPNet{IP: ip.Mask(mask), Mask: mask}
	for i := 1; i < 255; i++ {
		t := net.IPv4(ip[0], ip[1], ip[2], byte(i))
		if n.Contains(t) {
			out = append(out, t)
		}
	}
	return out
}

// lanFound is a light that answered on the network.
type lanFound struct{ IP, Device, SKU string }

// scanLAN looks for Govee lights with LAN Control on. It searches through every
// network adapter, because Windows may otherwise pick a virtual one, and also
// asks each address directly, because some routers drop multicast.
func scanLAN(wait time.Duration, say func(string, ...any)) (map[string]lanFound, error) {
	lanPort.Lock()
	defer lanPort.Unlock()
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	found := map[string]lanFound{}
	var wg sync.WaitGroup
	searched := 0
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || n.IP.IsLinkLocalUnicast() {
				continue
			}
			if ones, _ := n.Mask.Size(); ones > 30 {
				continue // a tunnel such as Tailscale
			}
			say("Scanning %s (%s)\n", ifc.Name, n.IP)
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: n.IP, Port: 4002})
			if err != nil {
				say("  skipped: %v\n", err)
				continue
			}
			searched++
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				scanFrom(conn, sweepTargets(n.IP, n.Mask), wait, func(f lanFound) {
					mu.Lock()
					defer mu.Unlock()
					// A status reply has no ID or model, so keep the fuller answer.
					if old, ok := found[f.IP]; !ok || old.Device == "" {
						found[f.IP] = f
					}
				})
			}()
		}
	}
	wg.Wait()
	if searched == 0 {
		return nil, errors.New("no usable network connection")
	}
	return found, nil
}

func scanFrom(conn *net.UDPConn, targets []net.IP, wait time.Duration, report func(lanFound)) {
	scan := lanMessage("scan", map[string]string{"account_topic": "reserve"})
	status := lanMessage("devStatus", struct{}{})
	end := time.Now().Add(wait)
	go func() {
		for time.Now().Before(end.Add(-time.Second)) {
			_, _ = conn.WriteToUDP(scan, &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 4001})
			for _, ip := range targets {
				_, _ = conn.WriteToUDP(scan, &net.UDPAddr{IP: ip, Port: 4001})
				_, _ = conn.WriteToUDP(status, &net.UDPAddr{IP: ip, Port: 4003})
				time.Sleep(2 * time.Millisecond)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
	buf := make([]byte, 4096)
	_ = conn.SetReadDeadline(end)
	for time.Now().Before(end) {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			continue // Windows reports unreachable addresses here
		}
		var r struct {
			Msg struct {
				Cmd  string `json:"cmd"`
				Data struct {
					SKU    string `json:"sku"`
					Device string `json:"device"`
				} `json:"data"`
			} `json:"msg"`
		}
		if json.Unmarshal(buf[:n], &r) == nil && (r.Msg.Cmd == "scan" || r.Msg.Cmd == "devStatus") {
			report(lanFound{IP: from.IP.String(), Device: r.Msg.Data.Device, SKU: r.Msg.Data.SKU})
		}
	}
}

// ---- Cloud: slower and rate limited. Only used for bulbs without LAN Control. ----

var goveeCloud = "https://openapi.api.govee.com/router/api/v1"

type cloudLight struct{ key, device, sku string }

// post sends one request about this bulb and decodes the answer into out.
func (c *cloudLight) post(path string, payload map[string]any, out any) error {
	payload["sku"], payload["device"] = c.sku, c.device
	body, _ := json.Marshal(map[string]any{"requestId": fmt.Sprint(time.Now().UnixNano()), "payload": payload})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", goveeCloud+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Govee-API-Key", c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("Govee cloud said %s: %.300s", resp.Status, b)
	}
	// Some failures arrive as a normal reply with an error code inside.
	var r struct {
		Code int `json:"code"`
	}
	if json.Unmarshal(b, &r) == nil && r.Code != 0 && r.Code != 200 {
		return fmt.Errorf("Govee cloud said: %.300s", b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *cloudLight) control(kind, instance string, value any) error {
	return c.post("/device/control", map[string]any{
		"capability": map[string]any{"type": "devices.capabilities." + kind, "instance": instance, "value": value},
	}, nil)
}

func (c *cloudLight) Power(on bool) error {
	v := 0
	if on {
		v = 1
	}
	return c.control("on_off", "powerSwitch", v)
}

// Color sets a shade of white when kelvin is given, otherwise a color.
func (c *cloudLight) Color(x RGB, kelvin int) error {
	if kelvin > 0 {
		return c.control("color_setting", "colorTemperatureK", kelvin)
	}
	return c.control("color_setting", "colorRgb", int(x.R)<<16|int(x.G)<<8|int(x.B))
}
func (c *cloudLight) Brightness(p int) error { return c.control("range", "brightness", p) }
func (c *cloudLight) State() (*LightState, error) {
	var r struct {
		Payload struct {
			Capabilities []struct {
				Instance string `json:"instance"`
				State    struct {
					Value any `json:"value"`
				} `json:"state"`
			} `json:"capabilities"`
		} `json:"payload"`
	}
	if err := c.post("/device/state", map[string]any{}, &r); err != nil {
		return nil, err
	}
	v := map[string]int{}
	for _, x := range r.Payload.Capabilities {
		if n, ok := x.State.Value.(float64); ok { // unknown values arrive as ""
			v[x.Instance] = int(n)
		}
	}
	power, ok := v["powerSwitch"]
	if !ok {
		return nil, errors.New("Govee cloud did not report the bulb's state")
	}
	rgb := v["colorRgb"]
	st := &LightState{OnOff: power, Brightness: v["brightness"], Kelvin: v["colorTemperatureK"],
		Color: RGB{R: uint8(rgb >> 16), G: uint8(rgb >> 8), B: uint8(rgb)}}
	if st.Brightness < 1 {
		st.Brightness = 100
	}
	if st.Kelvin == 0 && rgb == 0 {
		st.Kelvin = 2700 // a scene reports no color, so go back to warm white
	}
	return st, nil
}

func logErr(what string, err error) {
	if err != nil {
		log.Printf("%s: %v", what, err)
	}
}
