package main

import (
	"bytes"
	"log"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 这些测试直接驱动 matchmaker,不开网络、不起 loop goroutine:由测试自己决定
// 每个 client 何时处理控制信箱,因此能稳定重现「指令与配对通知交错」的时序。

// startMatchmaker 用全新的无缓冲 matchbox 起一个 matchmaker,测试之间互不影响。
// 返回的 stop 会等它完全退出(可重复调用)。
func startMatchmaker(t *testing.T) (stop func()) {
	t.Helper()
	old, box := matchbox, make(chan mmMsg)
	matchbox = box
	exited := make(chan struct{})
	go func() { matchmaker(); close(exited) }()
	flush() // 确认 matchmaker 已经读取了新的 matchbox
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		close(box)
		<-exited
		matchbox = old
	}
	t.Cleanup(stop)
	return stop
}

// flush 等 matchmaker 处理完之前的消息:信箱无缓冲,这条空消息被收下即说明前面的都已处理完。
func flush() { matchbox <- mmMsg{kind: -1} }

func newTestClient(t *testing.T, gender, seeking string) *Client {
	return &Client{
		id:      newID(),
		gender:  gender,
		seeking: seeking,
		ctrl:    make(chan ctrlMsg, ctrlBuf),
		in:      make(chan inMsg, inBuf),
		link:    &link{out: make(chan []byte, outBuf), dead: make(chan struct{})},
		done:    make(chan struct{}),
	}
}

func join(t *testing.T, gender, seeking string) *Client {
	c := newTestClient(t, gender, seeking)
	matchbox <- mmMsg{kind: mmRegister, c: c}
	flush()
	return c
}

func skip(c *Client) {
	c.handleIn(inMsg{data: []byte(cmdSkip), link: c.link})
	flush()
}

func leave(c *Client) {
	close(c.done)
	matchbox <- mmMsg{kind: mmGone, c: c}
	flush()
}

// received 处理完 c 的控制信箱,并取走所有将发给浏览器的帧。
func received(c *Client) []string {
	for len(c.ctrl) > 0 {
		c.handleCtrl(<-c.ctrl)
	}
	var got []string
	for len(c.link.out) > 0 {
		f := string(<-c.link.out)
		if strings.HasPrefix(f, "S:matched ") {
			f = "S:matched" // 小动物是随机的,由 TestPets_* 单独检查
		}
		got = append(got, f)
	}
	return got
}

func wantFrames(t *testing.T, name string, c *Client, want ...string) {
	t.Helper()
	if got := received(c); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got frames %q, want %q", name, got, want)
	}
}

func wantPaired(t *testing.T, a, b *Client) {
	t.Helper()
	if a.partner != b || b.partner != a {
		t.Fatal("two clients should be partners of each other")
	}
}

func TestMatch_PairsTwoClients(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	wantFrames(t, "a", a, "S:matched")
	wantFrames(t, "b", b, "S:matched")
	wantPaired(t, a, b)
}

func TestSkip_NotifiesPartnerAndRequeues(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)

	skip(a)
	wantFrames(t, "a", a, "S:waiting")
	wantFrames(t, "b", b, "S:partner_left")

	c := join(t, "", "")
	wantFrames(t, "a", a, "S:matched")
	wantFrames(t, "c", c, "S:matched")
	wantPaired(t, a, c)
}

// 等待中重复 /skip 曾导致重复入队,然后和自己配对。
func TestSkip_WhileWaitingNeverMatchesSelf(t *testing.T) {
	startMatchmaker(t)
	a := join(t, "male", "")
	for i := 0; i < 2; i++ { // 逐次检查:第二次 skip 会拆掉第一次造成的自配对,掩盖问题
		skip(a)
		received(a)
		if a.partner != nil {
			t.Fatalf("lone client got a partner after skip %d (self=%t)", i+1, a.partner == a)
		}
	}
}

// 重复入队后断线只清掉一条,残留的那条曾被配给下一个人。
func TestSkip_WhileWaitingThenGoneLeavesNoGhost(t *testing.T) {
	startMatchmaker(t)
	a := join(t, "male", "opposite")
	skip(a)
	leave(a)

	b := join(t, "female", "opposite")
	wantFrames(t, "b", b)
}

// loop 正在处理 /skip 时连接断开,Gone 可能先于 Skip 到达。
func TestSkip_AfterGoneLeavesNoGhost(t *testing.T) {
	startMatchmaker(t)
	a := join(t, "", "")
	leave(a)
	skip(a)

	b := join(t, "", "")
	wantFrames(t, "b", b)
}

// a 在等待中发 /skip,但此刻已被配上、通知还在路上:应保留这次配对,两边状态一致。
func TestSkip_CrossingMatchKeepsBothSidesConsistent(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	skip(a) // a 还没处理 ctrlMatched
	received(a)
	wantFrames(t, "b", b, "S:matched")
	wantPaired(t, a, b)
}

// a 换人的同时对方也离开:a 已经在找下一个人,不应再看到「对方离开了」。
func TestSkip_CrossingPartnerLeftIsSilent(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	leave(b)
	skip(a) // a 还没处理 ctrlPartnerLeft
	wantFrames(t, "a", a, "S:waiting")
}

func TestSkip_RateLimitedKeepsPartner(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)
	for a.matchBucket.take(matchRatePerSec, matchBurst) {
	}
	skip(a)
	wantFrames(t, "a", a, "S:rate_limited")
	wantFrames(t, "b", b)
	wantPaired(t, a, b)
}

func TestMatches(t *testing.T) {
	tests := []struct {
		aGender, aSeeking, bGender, bSeeking string
		want                                 bool
	}{
		{"", "", "", "", true},
		{"male", "", "male", "", true},
		{"male", "", "female", "", true},

		// 「随便」只代表自己不挑,不能越过对方的偏好
		{"male", "opposite", "male", "", false},
		{"male", "opposite", "female", "", true},
		{"male", "same", "male", "", true},
		{"male", "same", "female", "", false},

		{"male", "opposite", "female", "opposite", true},
		{"male", "same", "male", "same", true},
		{"male", "opposite", "male", "opposite", false},
		{"male", "same", "female", "same", false},
		{"male", "opposite", "female", "same", false},
		{"male", "same", "male", "opposite", false},

		// 有偏好但任一方性别未知,无法判断
		{"male", "opposite", "", "", false},
		{"", "same", "male", "", false},
	}
	for _, tt := range tests {
		a := &Client{gender: tt.aGender, seeking: tt.aSeeking}
		b := &Client{gender: tt.bGender, seeking: tt.bSeeking}
		if got := matches(a, b); got != tt.want {
			t.Errorf("matches(%s/%q, %s/%q) = %t, want %t", tt.aGender, tt.aSeeking, tt.bGender, tt.bSeeking, got, tt.want)
		}
		if got := matches(b, a); got != tt.want {
			t.Errorf("matches is not symmetric for %+v", tt)
		}
	}
}

// 页面承诺「没有记录」:日志不得出现能认出人的标识(Client 本身已不保存 IP)。
func TestMatchmaker_LogsNoID(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	stop := startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)
	skip(a)
	leave(a)
	leave(b)
	stop()

	if buf.Len() == 0 {
		t.Fatal("expected some log output")
	}
	if strings.Contains(buf.String(), a.id) {
		t.Fatalf("log leaks client id:\n%s", buf.String())
	}
}

// 有别人可配时,优先避开刚分开的人,即使他排得更靠前。
func TestMatch_PrefersSomeoneNewOverLastPartner(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "male", ""), join(t, "female", "")
	received(a)
	received(b)
	skip(a)                        // a 排在队头
	c := join(t, "female", "same") // 与 a 不合,与 b 合得来
	wantFrames(t, "a", a, "S:waiting")
	received(b)

	skip(b)
	received(b)
	received(c)
	wantPaired(t, b, c)
	wantFrames(t, "a", a)
}

// 人少时不能干等:只剩刚分开的人,就立刻配回去。
func TestMatch_FallsBackToLastPartnerImmediately(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)
	skip(a)
	received(a)
	received(b)
	skip(b)
	wantFrames(t, "a", a, "S:matched")
	wantFrames(t, "b", b, "S:waiting", "S:matched")
	wantPaired(t, a, b)
}

func say(c *Client, cmd string) {
	c.handleIn(inMsg{data: []byte(cmd), link: c.link})
	flush()
}

func TestLeave_UnpairsWithoutRequeue(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)
	say(a, cmdLeave)
	wantFrames(t, "a", a)
	wantFrames(t, "b", b, "S:partner_left")

	c := join(t, "", "")
	wantFrames(t, "c", c) // a 没有在排队
	skip(a)
	wantFrames(t, "a", a, "S:waiting", "S:matched")
	received(c)
	wantPaired(t, a, c)
}

func TestBlock_NeverMatchesAgain(t *testing.T) {
	for _, tt := range []struct {
		name  string
		leave func(a, b *Client)
	}{
		{"while chatting", func(a, b *Client) { say(a, cmdBlock); say(a, cmdLeave) }},
		{"after leaving", func(a, b *Client) { say(a, cmdLeave); say(a, cmdBlock) }},
		{"after partner left", func(a, b *Client) { say(b, cmdLeave); received(a); say(a, cmdBlock) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			startMatchmaker(t)
			a, b := join(t, "", ""), join(t, "", "")
			received(a)
			received(b)
			tt.leave(a, b)
			received(a)
			received(b)
			skip(a)
			skip(b)
			wantFrames(t, "a", a, "S:waiting")
			wantFrames(t, "b", b, "S:waiting")

			// 对方换了连接(刷新页面)但标签页 id 没变,仍然避开
			leave(b)
			b2 := newTestClient(t, "", "")
			b2.id = b.id
			matchbox <- mmMsg{kind: mmRegister, c: b2}
			flush()
			wantFrames(t, "b2", b2)

			// 其他人不受影响
			c := join(t, "", "")
			wantFrames(t, "c", c, "S:matched")
		})
	}
}

func TestPets_BothSidesAgree(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	var ma, mb ctrlMsg = <-a.ctrl, <-b.ctrl
	if ma.me != mb.ta || ma.ta != mb.me {
		t.Fatalf("sides disagree: a sees %s/%s, b sees %s/%s", ma.me, ma.ta, mb.me, mb.ta)
	}
	if ma.me != defaultPet {
		t.Fatalf("waiting client should be %s, got %s", defaultPet, ma.me)
	}
	a.handleCtrl(ma)
	if got, want := string(<-a.link.out), "S:matched "+ma.me+" "+ma.ta+" any"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPets_Assign(t *testing.T) {
	for range 200 {
		if w, n := assignPets("", ""); w != defaultPet || n == w {
			t.Fatalf("defaults: got %s/%s", w, n)
		}
		if w, n := assignPets("", defaultPet); n != defaultPet || w == n {
			t.Fatalf("newcomer chose default: got %s/%s", w, n)
		}
		if w, n := assignPets("golden", ""); w != "golden" || n == w {
			t.Fatalf("waiter chose: got %s/%s", w, n)
		}
	}
	if w, n := assignPets("golden", "golden"); w != "golden" || n != "golden" {
		t.Fatalf("explicit choices must be kept, got %s/%s", w, n)
	}
}

func joinMood(t *testing.T, mood string) *Client {
	c := newTestClient(t, "", "")
	c.mood = mood
	matchbox <- mmMsg{kind: mmRegister, c: c}
	flush()
	return c
}

// queued 造出一个「都在等、但彼此配不上」的队列:用屏蔽关系隔开,再逐个加入。
func queued(t *testing.T, moods ...string) []*Client {
	var cs []*Client
	for _, m := range moods {
		c := newTestClient(t, "", "")
		c.mood = m
		for _, o := range cs {
			matchbox <- mmMsg{kind: mmBlock, c: c, blockID: o.id}
		}
		matchbox <- mmMsg{kind: mmRegister, c: c}
		flush()
		cs = append(cs, c)
	}
	return cs
}

func TestMood_TalkMeetsListen(t *testing.T) {
	startMatchmaker(t)
	q := queued(t, "talk", "", "listen")
	a := joinMood(t, "talk")
	m := <-a.ctrl
	if m.partner != q[2] {
		t.Fatalf("talker should get the listener even though others waited longer, got mood %q", m.partner.mood)
	}
	if m.mood != "listen" {
		t.Fatalf("partner mood = %q, want listen", m.mood)
	}
}

func TestMood_NeverMakesAnyoneWait(t *testing.T) {
	for _, mood := range []string{"talk", "listen", ""} {
		startMatchmaker(t)
		a, b := joinMood(t, mood), joinMood(t, mood)
		wantFrames(t, "a", a, "S:matched")
		wantFrames(t, "b", b, "S:matched")
	}
}

func TestMood_TiesGoToLongestWaiting(t *testing.T) {
	startMatchmaker(t)
	q := queued(t, "listen", "listen")
	a := joinMood(t, "talk")
	if m := <-a.ctrl; m.partner != q[0] {
		t.Fatal("should pick whoever waited longest")
	}
}

// 中枢处理某条消息时出错,只丢这一条,其他人照常配对。
func TestMatchmaker_SurvivesPanic(t *testing.T) {
	startMatchmaker(t)
	matchbox <- mmMsg{kind: mmRegister} // c 为 nil,必然 panic
	flush()
	a, b := join(t, "", ""), join(t, "", "")
	wantFrames(t, "a", a, "S:matched")
	wantFrames(t, "b", b, "S:matched")
}

// 一个人彻底卡死(什么都不处理),中枢也不能被他堵住。
func TestMatchmaker_NeverBlocksOnStuckClient(t *testing.T) {
	startMatchmaker(t)
	stuck := join(t, "", "")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range ctrlBuf * 5 {
			c := join(t, "", "")
			leave(c)
			matchbox <- mmMsg{kind: mmSkip, c: stuck}
			flush()
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("matchmaker blocked by a stuck client")
	}
}

func TestTyping(t *testing.T) {
	startMatchmaker(t)
	a, b := join(t, "", ""), join(t, "", "")
	received(a)
	received(b)
	relay := func() { // 代替 b 的 loop 处理入站
		for len(b.in) > 0 {
			b.handleIn(<-b.in)
		}
	}

	say(a, cmdTyping)
	relay()
	wantFrames(t, "a", a)
	wantFrames(t, "b", b, "S:typing")

	for range 20 {
		say(a, cmdTyping)
	}
	relay()
	if n := len(received(b)); n >= typingBurst {
		t.Fatalf("typing should be throttled, partner got %d", n)
	}
	wantFrames(t, "a", a) // 超限时不打扰打字的人

	// 已经在路上的信号,对方离开后不再生效
	a.typingBucket = bucket{}
	say(a, cmdTyping)
	say(b, cmdLeave)
	relay()
	wantFrames(t, "b", b)
}

func TestAway_WaiterIsSkippedUntilBack(t *testing.T) {
	startMatchmaker(t)
	a := join(t, "", "")
	matchbox <- mmMsg{kind: mmAway, c: a}
	b := join(t, "", "")
	wantFrames(t, "b", b) // 不会配到一个切走的人

	matchbox <- mmMsg{kind: mmBack, c: a}
	flush()
	wantFrames(t, "a", a, "S:matched")
	wantFrames(t, "b", b, "S:matched")
	wantPaired(t, a, b)
}

func TestAway_KeepsPlaceInQueue(t *testing.T) {
	startMatchmaker(t)
	q := queued(t, "", "")
	matchbox <- mmMsg{kind: mmAway, c: q[0]}
	matchbox <- mmMsg{kind: mmBack, c: q[0]}
	flush()
	c := join(t, "", "")
	if m := <-c.ctrl; m.partner != q[0] {
		t.Fatal("coming back should not lose the place in line")
	}
}
