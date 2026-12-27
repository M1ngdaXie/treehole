package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// 走真实网络的测试:一个人出问题时,其他人不受影响。

func startServer(t *testing.T) *httptest.Server {
	t.Helper()
	startMatchmaker(t)
	oldGate, oldLimiter, oldHeader := gate, connLimiter, clientIPHeader
	gate, connLimiter, clientIPHeader = newConnGate(100), newLimiter(connRatePerSec, connBurst), "Test-IP"
	s := httptest.NewServer(http.HandlerFunc(serveWs))
	t.Cleanup(func() {
		s.Close()
		// 等所有连接退出再还原全局变量
		waitFor(t, "connections to close", func() bool { return online() == 0 })
		gate, connLimiter, clientIPHeader = oldGate, oldLimiter, oldHeader
	})
	return s
}

func online() int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.total
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func dial(s *httptest.Server, ip string) (*websocket.Conn, int) {
	h := http.Header{"Test-IP": {ip}, "X-Forwarded-For": {"9.9.9.9"}}
	c, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http")+"/ws?secret=Mingda2026", h)
	if err != nil {
		if resp == nil {
			return nil, 0
		}
		return nil, resp.StatusCode
	}
	return c, 101
}

func mustDial(t *testing.T, s *httptest.Server, ip string) *websocket.Conn {
	t.Helper()
	c, code := dial(s, ip)
	if c == nil {
		t.Fatalf("dial failed: %d", code)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func expect(t *testing.T, c *websocket.Conn, prefix string) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, b, err := c.ReadMessage()
	if err != nil || !strings.HasPrefix(string(b), prefix) {
		t.Fatalf("got %q (%v), want %q", b, err, prefix)
	}
}

func pairUp(t *testing.T, s *httptest.Server, n int) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	a := mustDial(t, s, fmt.Sprintf("1.1.%d.1", n))
	b := mustDial(t, s, fmt.Sprintf("1.1.%d.2", n))
	expect(t, a, "S:matched")
	expect(t, b, "S:matched")
	return a, b
}

func chatWorks(t *testing.T, a, b *websocket.Conn) {
	t.Helper()
	a.WriteMessage(websocket.TextMessage, []byte("hi"))
	expect(t, b, "M:hi")
}

func TestIsolation_AbruptDisconnect(t *testing.T) {
	s := startServer(t)
	a, b := pairUp(t, s, 1)
	c, d := pairUp(t, s, 2)
	a.NetConn().Close() // 不打招呼直接断
	expect(t, b, "S:partner_left")
	chatWorks(t, c, d)
	b.WriteMessage(websocket.TextMessage, []byte("/skip"))
	expect(t, b, "S:waiting")
}

func TestIsolation_PanicOnlyDropsThatConnection(t *testing.T) {
	s := startServer(t)
	a, b := pairUp(t, s, 1)

	conn := make(chan *websocket.Conn, 1)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := upgrader.Upgrade(w, r, nil)
		conn <- c
	}))
	defer bad.Close()
	x, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(bad.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	released := make(chan bool, 1)
	c := &Client{conn: <-conn, done: make(chan struct{}), release: func() { released <- true }}
	c.run("test", func() { panic("boom") })
	<-c.done
	<-released

	chatWorks(t, a, b)
}

// 对方完全不读数据(手机卡死):发送方和其他人都不能被拖住。
func TestIsolation_StalledReader(t *testing.T) {
	s := startServer(t)
	a, _ := pairUp(t, s, 1) // b 从此不再读
	c, d := pairUp(t, s, 2)
	big := []byte(strings.Repeat("x", 4000))
	for range 200 {
		if err := a.WriteMessage(websocket.TextMessage, big); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	chatWorks(t, c, d)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("others were slowed down: %v", took)
	}
	a.WriteMessage(websocket.TextMessage, []byte("/leave"))
}

func TestLimits_ConnectionsPerIP(t *testing.T) {
	s := startServer(t)
	connLimiter = newLimiter(1000, 1000) // 只测并发数
	var cs []*websocket.Conn
	for range maxConnsPerIP {
		cs = append(cs, mustDial(t, s, "2.2.2.2"))
	}
	if _, code := dial(s, "2.2.2.2"); code != http.StatusServiceUnavailable {
		t.Fatalf("over the per-IP limit: got %d", code)
	}
	mustDial(t, s, "3.3.3.3") // 别人不受影响

	cs[0].Close()
	waitFor(t, "slot to free up", func() bool { return online() == maxConnsPerIP })
	mustDial(t, s, "2.2.2.2")
}

func TestLimits_ConnectionRate(t *testing.T) {
	s := startServer(t)
	for range connBurst {
		mustDial(t, s, "2.2.2.2")
	}
	if _, code := dial(s, "2.2.2.2"); code != http.StatusTooManyRequests {
		t.Fatalf("over the rate limit: got %d", code)
	}
}

func TestLimits_ServerFull(t *testing.T) {
	s := startServer(t)
	gate = newConnGate(2)
	a, b := pairUp(t, s, 1)
	if _, code := dial(s, "5.5.5.5"); code != http.StatusServiceUnavailable {
		t.Fatalf("server full: got %d", code)
	}
	chatWorks(t, a, b)
}

func TestClientIP(t *testing.T) {
	old := clientIPHeader
	defer func() { clientIPHeader = old }()
	tests := []struct {
		name, header, value, remote, want string
	}{
		{"trusted header", "Fly-Client-IP", "1.2.3.4", "172.16.0.1:5", "1.2.3.4"},
		{"ipv6 grouped by /64", "Fly-Client-IP", "2001:db8:1:2:3:4:5:6", "172.16.0.1:5", "2001:db8:1:2::/64"},
		{"no header configured, direct", "", "", "8.8.8.8:5", "8.8.8.8"},
		{"behind unconfigured proxy: unknown", "", "", "172.16.0.1:5", ""},
		{"header missing behind proxy: unknown", "Fly-Client-IP", "", "172.16.0.1:5", ""},
		{"garbage header", "Fly-Client-IP", "nope", "8.8.8.8:5", "8.8.8.8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientIPHeader = tt.header
			r := httptest.NewRequest("GET", "/ws", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", "6.6.6.6") // 客户端可伪造,必须无效
			if tt.value != "" {
				r.Header.Set(tt.header, tt.value)
			}
			if got := clientIP(r); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
