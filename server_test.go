package main

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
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
	c := &Client{link: newLink(<-conn), done: make(chan struct{}), release: func() { released <- true }}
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

// ───────── 留座:手机切到后台再回来 ─────────

func dialSession(t *testing.T, s *httptest.Server, ip, code string, resume bool) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(s.URL, "http") + "/ws?secret=Mingda2026&session=" + code
	if resume {
		u += "&resume=1"
	}
	c, _, err := websocket.DefaultDialer.Dial(u, http.Header{"Test-IP": {ip}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

const codeA, codeB = "aaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbb"

func seated(t *testing.T, s *httptest.Server) (a, b *websocket.Conn) {
	t.Helper()
	a = dialSession(t, s, "1.1.1.1", codeA, false)
	b = dialSession(t, s, "1.1.1.2", codeB, false)
	expect(t, a, "S:matched")
	expect(t, b, "S:matched")
	t.Cleanup(func() { // 立刻收场,别让测试等留座到期
		for _, code := range []string{codeA, codeB} {
			if c := sessions.get(code); c != nil {
				c.shutdown()
			}
		}
	})
	return a, b
}

func setGrace(t *testing.T, d time.Duration) {
	old := graceTime
	graceTime = d
	t.Cleanup(func() { graceTime = old })
}

func send(c *websocket.Conn, m string) { c.WriteMessage(websocket.TextMessage, []byte(m)) }

func TestSeat_ResumeAfterDrop(t *testing.T) {
	s := startServer(t)
	a, b := seated(t, s)
	a.NetConn().Close()
	expect(t, b, "S:partner_away")
	send(b, "还在吗")
	send(b, "我等你")
	send(b, "/typing") // 过时的不补
	time.Sleep(50 * time.Millisecond)

	a = dialSession(t, s, "7.7.7.7", codeA, true) // 换了网络也能回来
	expect(t, a, "S:resumed")
	expect(t, a, "M:还在吗")
	expect(t, a, "M:我等你")
	expect(t, b, "S:partner_back")
	chatWorks(t, a, b)
	chatWorks(t, b, a)
}

// 切到后台时先发 /away,连接随后可能还活着一阵:这期间的消息也不能丢。
func TestSeat_AwaySignalThenResume(t *testing.T) {
	s := startServer(t)
	a, b := seated(t, s)
	send(a, "/away")
	expect(t, b, "S:partner_away")
	send(b, "慢慢来")
	time.Sleep(50 * time.Millisecond)
	a2 := dialSession(t, s, "1.1.1.1", codeA, true)
	expect(t, a2, "S:resumed")
	expect(t, a2, "M:慢慢来")
	expect(t, b, "S:partner_back")
	chatWorks(t, b, a2)
}

func TestSeat_Expires(t *testing.T) {
	setGrace(t, 100*time.Millisecond)
	s := startServer(t)
	a, b := seated(t, s)
	a.NetConn().Close()
	expect(t, b, "S:partner_away")
	expect(t, b, "S:partner_left")
	a = dialSession(t, s, "1.1.1.1", codeA, true)
	expect(t, a, "S:expired")
}

func TestSeat_ReturningStopsTheClock(t *testing.T) {
	setGrace(t, 150*time.Millisecond)
	s := startServer(t)
	a, b := seated(t, s)
	a.NetConn().Close()
	expect(t, b, "S:partner_away")
	a = dialSession(t, s, "1.1.1.1", codeA, true)
	expect(t, a, "S:resumed")
	expect(t, b, "S:partner_back")
	time.Sleep(300 * time.Millisecond)
	chatWorks(t, a, b)
}

func TestSeat_ByeEndsImmediately(t *testing.T) {
	s := startServer(t)
	a, b := seated(t, s)
	send(a, "/bye")
	a.Close()
	expect(t, b, "S:partner_left")
	a = dialSession(t, s, "1.1.1.1", codeA, true)
	expect(t, a, "S:expired")
}

func TestSeat_PartnerLeavesWhileAway(t *testing.T) {
	s := startServer(t)
	a, b := seated(t, s)
	a.NetConn().Close()
	expect(t, b, "S:partner_away")
	send(b, "先走啦")
	send(b, "/leave")
	time.Sleep(50 * time.Millisecond)
	a = dialSession(t, s, "1.1.1.1", codeA, true)
	expect(t, a, "S:resumed")
	expect(t, a, "S:partner_left") // 对话已结束,暂存的内容也清掉了
}

func TestSeat_WrongCodeIsRejected(t *testing.T) {
	s := startServer(t)
	seated(t, s)
	x := dialSession(t, s, "6.6.6.6", "cccccccccccccccccccc", true)
	expect(t, x, "S:expired")
	y := dialSession(t, s, "6.6.6.6", "", true)
	expect(t, y, "S:expired")
}

func TestMissed_IsBounded(t *testing.T) {
	c := newTestClient(t, "", "")
	c.away = true
	for range 1000 {
		c.write(make([]byte, 1000))
	}
	if n := len(c.missed); n == 0 || n > missedBytes/1000 {
		t.Fatalf("kept %d messages", n)
	}
	for range 1000 {
		c.write([]byte("x"))
	}
	if n := len(c.missed); n > missedMax {
		t.Fatalf("kept %d short messages", n)
	}
}

func TestMaskIP(t *testing.T) {
	for in, want := range map[string]string{
		"123.45.67.89":       "123.45.*.*",
		"2408:8000:1:2::/64": "2408:8000:*",
		"":                   "未知 IP",
	} {
		if got := maskIP(in); got != want {
			t.Errorf("maskIP(%q) = %q, want %q", in, got, want)
		}
	}
}

// 捣乱的记完整 IP;正常聊天的人,日志里不能出现完整 IP。
func TestLogs_FullIPOnlyWhenRejected(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf) // log 自带锁,并发写安全
	defer log.SetOutput(os.Stderr)
	s := startServer(t)

	a, b := pairUp(t, s, 7) // 1.1.7.1 和 1.1.7.2
	chatWorks(t, a, b)
	r := httptest.NewRequest(http.MethodGet, "/ws?secret=wrong", nil)
	r.Header.Set("Test-IP", "6.6.6.6")
	serveWs(httptest.NewRecorder(), r)
	send(a, "/leave")
	expect(t, b, "S:partner_left")

	log.SetOutput(os.Stderr) // 停止写入后再读
	out := buf.String()
	if strings.Contains(out, "1.1.7.") {
		t.Fatalf("log leaks a user's IP:\n%s", out)
	}
	if strings.Count(out, "1.1.*.*") != 2 || !strings.Contains(out, "暗号错误,IP: 6.6.6.6") {
		t.Fatalf("missing expected lines:\n%s", out)
	}
}
