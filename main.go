package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"log"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ---- 调参 ----
const (
	writeWait   = 10 * time.Second // 单次写超时
	pongWait    = 45 * time.Second // 多久没收到 pong 判定掉线(断网的人最多占着对方这么久)
	pingPeriod  = 20 * time.Second // 心跳间隔(必须 < pongWait)
	maxMsgBytes = 4096

	ctrlBuf = 8  // 控制信箱缓冲:控制消息低频,8 足够,正常永不溢出
	inBuf   = 32 // 入站信箱缓冲(socket 字节 + 对方聊天)
	outBuf  = 32 // 出站信箱缓冲(写回本连接)

	// 限流:纯标准库令牌桶。skip 和消息按连接算 —— 同一宿舍/公司共用一个出口 IP,按 IP 会误伤;
	// 单个 IP 能开多少连接由下面三项管住。
	matchRatePerSec  = 0.5 // 发起配对/skip:每秒补 0.5 个令牌(≈10 秒 5 次)
	matchBurst       = 5   //   突发上限 5
	msgRatePerSec    = 3.0 // 发消息:每秒补 3 个
	msgBurst         = 10  //   突发上限 10
	typingRatePerSec = 1.0 // 「正在打字」:前端每 2 秒最多发一次
	typingBurst      = 10
	connRatePerSec   = 1.0             // 新建连接(按 IP):每秒补 1 个
	connBurst        = 20              //   突发上限 20
	maxConnsPerIP    = 30              // 单个 IP 同时在线的连接数
	defaultMaxConns  = 4000            // 全站同时在线上限,按 256MB 内存估的;可用 MAX_CONNS 调整
	ipBucketTTL      = 5 * time.Minute // 不活跃 IP 桶清理阈值
)

// 控制指令:只在「整条消息恰好等于」该命令时识别,带额外文字的仍按聊天转发。
const (
	cmdSkip = "/skip"
	cmdNext = "/next" // 历史别名,等价于 /skip

	cmdLeave = "/leave" // 离开当前对方,但不重新排队(连接保留,之后可 /skip 再找人)
	cmdBlock = "/block" // 不想再遇到最近聊过的这个人

	cmdAway = "/away" // 手机切到后台了:先留座,不配对
	cmdBye  = "/bye"  // 真的走了(关页面、点了结束):立刻收场,不留座

	cmdTyping = "/typing" // 正在打字;只告诉对方这件事,不含内容
)

const (
	blockTTL = 24 * time.Hour // 「不想再遇到」只记在内存里,到期或重启即忘
	maxIDLen = 64
)

// 手机切到后台时系统会掐断连接。先留座 graceTime,他回来凭会话码接着聊;
// 期间对方说的话暂存在内存里(有上限),回来时补上,对话一结束就清掉。
var graceTime = time.Minute

const (
	missedMax   = 100
	missedBytes = 16 << 10
)

// 小动物:每次配对由服务器分配,双方看到的一致。名字须与 static/pets.js 一致。
const defaultPet = "calico"

var pets = []string{defaultPet, "orange", "cream", "white", "golden", "labrador", "samoyed"}

// ───────────────────────── 消息类型 ─────────────────────────

// 控制消息(matchmaker → client),走 ctrl 信道。
type ctrlKind int

const (
	ctrlMatched     ctrlKind = iota // 配上了,partner 指向对方
	ctrlPartnerLeft                 // 对方离开了
)

type ctrlMsg struct {
	kind    ctrlKind
	partner *Client // 仅 ctrlMatched 用
	mood    string  // 仅 ctrlMatched 用:对方今晚想做什么
	me, ta  string  // 仅 ctrlMatched 用:本人与对方的小动物
}

// 入站消息(→ client.loop),走 in 信道。
// from == nil 表示来自本人 socket(可能是 /skip 命令或要转发的聊天);
// from != nil 表示来自对方的聊天,需校验 from == 当前 partner 才接收(防串话)。
type inMsg struct {
	from   *Client
	data   []byte
	signal string // 对方的状态(typing / partner_away / partner_back),此时 data 为空
	link   *link  // 仅本人 socket 的消息用:从哪条连接来的
}

// matchmaker 信箱消息。
type mmKind int

const (
	mmRegister     mmKind = iota // 首次加入,找人配
	mmSkip                       // 换一个:解除当前配对并重新找人
	mmGone                       // 连接焚毁:出队 + 通知对方
	mmLeave                      // 解除当前配对,不重新找人
	mmBlock                      // 本人不想再遇到 blockID
	mmAway                       // 暂时不在:留在队里,但先不配对
	mmBack                       // 回来了:可以配对了
	mmStillWaiting               // 等了一会儿了:若还没配上就通知站长
)

type mmMsg struct {
	kind    mmKind
	c       *Client
	partner *Client // 仅 mmSkip / mmLeave 用:发指令时 c 认为的对方(nil == 以为自己没配上)
	blockID string  // 仅 mmBlock 用
}

var matchbox = make(chan mmMsg, 256) // matchmaker 唯一入口;FIFO 保证 Gone 先于后续 Register 被处理

// ───────────────────────── Client ─────────────────────────

// Client 是一个连接着的人的 actor。没有任何身份信息,不存历史消息。
// partner 是私有状态,只有本人的 loop() 读写 —— 不需要任何锁。
type Client struct {
	gender  string        // "male" | "female" | ""
	seeking string        // "opposite" | "same" | "" (空==随便)
	id      string        // 浏览器标签页自带的随机串,只用于「不想再遇到」;不写日志、不告诉对方
	pet     string        // 自选的小动物;空 == 由服务器分配
	mood    string        // 今晚想:"talk" 说 | "listen" 听 | "" 随便
	release func()        // 归还连接名额,shutdown 时调用一次
	ctrl    chan ctrlMsg  // 控制信箱(matchmaker 投)
	in      chan inMsg    // 入站信箱(自己的 readPump + 对方的聊天)
	attach  chan *link    // 重连上来的新连接
	lost    chan *link    // 断掉的连接
	session string        // 会话码:浏览器生成的随机串,重连凭证;空 == 断线即走
	done    chan struct{} // 关闭即焚信号,close 一次
	once    sync.Once

	partner *Client // 仅 loop() 访问

	// 仅 loop() 访问:当前连接,以及是否暂时不在、不在期间错过的消息
	link   *link
	away   bool
	missed [][]byte

	matchBucket, msgBucket, typingBucket bucket // 仅 loop() 访问:限流

	lastID string // 仅 loop() 访问:最近聊过的人的 id,供 /block 用(只存 id,避免旧连接互相引用而无法回收)

	connectTime time.Time // 统计：记录连接建立的时间
}

// link 是一条具体的 WebSocket 连接。Client 是一次会话,手机切走再回来时会换 link。
type link struct {
	conn *websocket.Conn
	out  chan []byte   // writePump 抽干写回连接
	dead chan struct{} // 连接已断
	once sync.Once
}

func newLink(conn *websocket.Conn) *link {
	return &link{conn: conn, out: make(chan []byte, outBuf), dead: make(chan struct{})}
}

func (l *link) close() {
	l.once.Do(func() {
		close(l.dead)
		go l.conn.Close() // 关连接可能阻塞在 I/O,放独立 goroutine
	})
}

// shutdown 结束整个会话:关 done(各 goroutine 退出,writePump 关掉连接)、通知 matchmaker。
// 幂等(sync.Once)。matchmaker 收到 Gone 后会解除配对并通知对方,因此这里不直接碰对方。
func (c *Client) shutdown() {
	c.once.Do(func() {
		close(c.done)
		sessions.remove(c)
		// 异步投 Gone:不在 Once 内阻塞;matchmaker 永不阻塞,会很快抽干。
		go func() {
			matchbox <- mmMsg{kind: mmGone, c: c}
			c.release()
		}()
	})
}

// lostLink 连接断了:告诉 loop,由它决定留座还是结束。
func (c *Client) lostLink(l *link) {
	l.close()
	select {
	case c.lost <- l:
	case <-c.done:
	}
}

// run 跑本连接的一个 goroutine。Go 里任何一个 goroutine panic 都会让整个进程退出,
// 所以在这里兜住:出错的只断开他自己,不影响其他人。
func (c *Client) run(name string, f func()) {
	defer func() {
		if e := recover(); e != nil {
			log.Printf("[异常] %s: %v\n%s", name, e, debug.Stack())
			c.shutdown()
		}
	}()
	f()
}

// sendCtrl 由 matchmaker 调用,非阻塞 —— 中枢永不阻塞,这是全局防死锁的关键。
// ctrl 缓冲足够大且控制消息低频,活跃连接正常不会触发 default;僵死连接丢弃无所谓。
func (c *Client) sendCtrl(m ctrlMsg) {
	select {
	case c.ctrl <- m:
	case <-c.done:
	default:
	}
}

// postIn 把对方的聊天投进本人入站信箱,非阻塞(聊天数据可丢:对方拥塞就丢这条)。
func (c *Client) postIn(m inMsg) {
	select {
	case c.in <- m:
	case <-c.done:
	default:
	}
}

// write 发一帧给浏览器;人不在时先存着,回来再给。
func (c *Client) write(b []byte) {
	if !c.away {
		c.push(b)
		return
	}
	c.missed = append(c.missed, b)
	size := 0
	for i := len(c.missed) - 1; i >= 0; i-- {
		if size += len(c.missed[i]); size > missedBytes || len(c.missed)-i > missedMax {
			c.missed = slices.Clone(c.missed[i+1:]) // 存不下就丢最早的
			break
		}
	}
}

// push 排进出站信箱,阻塞直到有空位。若连接写端卡死,writePump 的 writeWait 截止会关掉
// link.dead,这里随之解除阻塞。
func (c *Client) push(b []byte) {
	select {
	case c.link.out <- b:
	case <-c.link.dead:
	case <-c.done:
	}
}

// leaveSeat 人暂时不在了(切到后台或断线):留座,并告诉 matchmaker 和对方。
func (c *Client) leaveSeat() {
	c.away = true
	matchbox <- mmMsg{kind: mmAway, c: c}
	c.tellPartner("partner_away")
}

// comeBack 人回来了:换上新连接,补上错过的消息。
func (c *Client) comeBack(l *link) {
	c.link.close()
	c.link = l
	c.push([]byte("S:resumed"))
	for _, b := range c.missed {
		c.push(b)
	}
	c.missed = nil
	if c.away {
		c.away = false
		matchbox <- mmMsg{kind: mmBack, c: c}
		c.tellPartner("partner_back")
	}
}

func (c *Client) tellPartner(signal string) {
	if c.partner != nil {
		c.partner.postIn(inMsg{from: c, signal: signal})
	}
}

// endChat 对话结束:不再认得对方,暂存的聊天内容也一并清掉。
func (c *Client) endChat() {
	c.partner = nil
	c.missed = nil
}

func (c *Client) sysMsg(kind string) { c.write([]byte("S:" + kind)) }

// ───────────────────────── loop:单 goroutine 串行处理本人全部状态 ─────────────────────────

// loop 优先抽干 ctrl(配对/解除配对的状态必须及时反映),再处理一条入站。
func (c *Client) loop() {
	var grace <-chan time.Time // 留座到期;人在时为 nil
	for {
		// 先尽量清空控制信箱
		select {
		case <-c.done:
			return
		case m := <-c.ctrl:
			c.handleCtrl(m)
			continue
		default:
		}
		select {
		case <-c.done:
			return
		case m := <-c.ctrl:
			c.handleCtrl(m)
		case m := <-c.in:
			c.handleIn(m)
		case l := <-c.attach:
			c.comeBack(l)
		case l := <-c.lost:
			if l != c.link {
				continue // 早就换上新连接了
			}
			c.drain() // 断开前送到的消息先处理完:最后一条可能正是 /bye
			if c.session == "" {
				c.shutdown()
			} else if !c.away {
				c.leaveSeat()
			}
		case <-grace:
			c.shutdown()
		}
		if !c.away {
			grace = nil
		} else if grace == nil {
			grace = time.After(graceTime)
		}
	}
}

func (c *Client) drain() {
	for {
		select {
		case m := <-c.in:
			c.handleIn(m)
		default:
			return
		}
	}
}

func (c *Client) handleCtrl(m ctrlMsg) {
	switch m.kind {
	case ctrlMatched:
		c.partner = m.partner
		c.lastID = m.partner.id
		c.sysMsg("matched " + m.me + " " + m.ta + " " + cmp.Or(m.mood, "any"))
		if c.away { // 刚配上,人却切走了
			c.tellPartner("partner_away")
		}
	case ctrlPartnerLeft:
		if c.partner == nil {
			return // 本人已先 /skip,正在找下一个人,不必再提示
		}
		c.endChat()
		c.sysMsg("partner_left")
	}
}

func (c *Client) handleIn(m inMsg) {
	if m.from != nil {
		// 对方的聊天:只有 from 仍是当前 partner 才接收。
		// 这一句就是「串话 bug」的全部修复 —— 在接收方自己的 goroutine 里原子比对,无锁。
		if m.from == c.partner {
			if m.signal == "typing" {
				if !c.away { // 过时就没意义了,不用补
					c.sysMsg(m.signal)
				}
				return
			}
			if m.signal != "" {
				c.sysMsg(m.signal)
				return
			}
			c.write(append([]byte("M:"), m.data...))
		}
		return
	}

	// 来自本人 socket。旧连接上迟到的消息不算数。
	if m.link != c.link {
		return
	}
	switch string(m.data) {
	case cmdSkip, cmdNext:
		if !c.matchBucket.take(matchRatePerSec, matchBurst) {
			c.sysMsg("rate_limited")
			return
		}
		p := c.partner
		c.endChat() // 本地立刻断开,停止再往旧对方投递;matchmaker 负责通知旧对方
		// 确认已受理,前端据此才切到「寻找中」。必须先于投递 matchbox,保证排在 matched 之前。
		c.sysMsg("waiting")
		matchbox <- mmMsg{kind: mmSkip, c: c, partner: p}
		return

	// 下面两条不需要限流:执行一次后状态即清空,再发是空操作;要再来一次得先经过限流的 /skip。
	case cmdLeave:
		if p := c.partner; p != nil {
			c.endChat()
			matchbox <- mmMsg{kind: mmLeave, c: c, partner: p}
		}
		return
	case cmdAway:
		if c.session != "" && !c.away {
			c.leaveSeat()
		}
		return
	case cmdBye:
		c.shutdown()
		return
	case cmdTyping:
		// 发得太勤就悄悄忽略,不必提示:这不是用户主动发的
		if c.partner != nil && c.typingBucket.take(typingRatePerSec, typingBurst) {
			c.tellPartner("typing")
		}
		return
	case cmdBlock:
		if id := c.lastID; id != "" {
			c.lastID = ""
			matchbox <- mmMsg{kind: mmBlock, c: c, blockID: id}
			c.sysMsg("blocked")
		}
		return
	}

	// 普通聊天:过发消息限流后转发给对方。
	if !c.msgBucket.take(msgRatePerSec, msgBurst) {
		c.sysMsg("rate_limited")
		return
	}
	p := c.partner
	if p == nil {
		return // 还没配上,忽略
	}
	// 复制一份再带上 from 投给对方;非阻塞。data 是 ReadMessage 返回的独立切片,这里复制以免
	// 与后续读复用缓冲产生别名(gorilla 当前实现每次新分配,复制是保险起见)。
	cp := make([]byte, len(m.data))
	copy(cp, m.data)
	p.postIn(inMsg{from: c, data: cp})
}

// ───────────────────────── 读写泵 ─────────────────────────

func (c *Client) readPump(l *link) {
	defer c.lostLink(l)

	l.conn.SetReadLimit(maxMsgBytes)
	l.conn.SetReadDeadline(time.Now().Add(pongWait))
	l.conn.SetPongHandler(func(string) error {
		l.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, raw, err := l.conn.ReadMessage()
		if err != nil {
			return
		}
		// 投给自己的 loop 决定是命令还是转发;loop 卡住的唯一情形是写端卡死,那时 done 会被关。
		select {
		case c.in <- inMsg{data: raw, link: l}:
		case <-c.done:
			return
		}
	}
}

func (c *Client) writePump(l *link) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.lostLink(l)
	}()

	for {
		select {
		case <-c.done:
			l.conn.SetWriteDeadline(time.Now().Add(writeWait))
			l.conn.WriteMessage(websocket.CloseMessage, []byte{})
			return
		case <-l.dead:
			return
		case b := <-l.out:
			l.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := l.conn.WriteMessage(websocket.TextMessage, b); err != nil {
				return
			}
		case <-ticker.C:
			l.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := l.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// ───────────────────────── matchmaker(全局唯一 actor)─────────────────────────

func matchmaker() {
	box := matchbox
	var waiting []*Client                   // 等待者,每人至多出现一次
	partners := make(map[*Client]*Client)   // 当前配对图,仅本 goroutine 访问
	last := make(map[*Client]*Client)       // 上一个聊天对象,用于尽量不马上又配到同一个人
	away := make(map[*Client]bool)          // 暂时不在的人:不拿去配对
	blocks := make(map[[2]string]time.Time) // {谁, 不想遇到谁} → 到期时间

	blocked := func(a, b *Client) bool {
		now := time.Now()
		return now.Before(blocks[[2]string{a.id, b.id}]) || now.Before(blocks[[2]string{b.id, a.id}])
	}

	// 统计核心变量 (由于收拢在单 goroutine 处理，天然无锁竞态)
	totalUsers := 0
	pairStart := make(map[*Client]time.Time) // 维护单次配对的开始时间

	// 内部辅助监控看板
	logStatus := func() {
		log.Printf("[看板] 实时在线总人数: %d | 正在聊天的配对数: %d | 等待队列有无人: %t",
			totalUsers, len(partners)/2, len(waiting) > 0)
	}

	unpair := func(c *Client) {
		p := partners[c]
		if p == nil {
			return
		}

		// 计算配对双方的连线时长并输出日志
		if start, ok := pairStart[c]; ok {
			duration := time.Since(start).Round(time.Second)
			log.Printf("[配对断开] 本次联机时长: %v", duration)
			delete(pairStart, c)
			delete(pairStart, p)
		}

		delete(partners, c)
		delete(partners, p)
		last[c], last[p] = p, c
		p.sendCtrl(ctrlMsg{kind: ctrlPartnerLeft}) // 非阻塞
	}

	// pair 把刚来的 c 配给正在等的 o。
	pair := func(c *Client, o *Client) {
		partners[c] = o
		partners[o] = c

		// 配对成功，记录当下的联机时间点
		now := time.Now()
		pairStart[c] = now
		pairStart[o] = now
		log.Println("[配对成功]")

		oPet, cPet := assignPets(o.pet, c.pet)
		c.sendCtrl(ctrlMsg{kind: ctrlMatched, partner: o, me: cPet, ta: oPet, mood: o.mood})
		o.sendCtrl(ctrlMsg{kind: ctrlMatched, partner: c, me: oPet, ta: cPet, mood: c.mood})
	}

	dequeue := func(c *Client) {
		for i, w := range waiting {
			if w == c {
				waiting = append(waiting[:i], waiting[i+1:]...)
				return
			}
		}
	}

	// find 从等待的人里给 c 挑一个,没有合适的返回 nil。
	find := func(c *Client) *Client {
		if away[c] {
			return nil
		}
		// 在合得来的人里挑:先避开刚分开的,再让想说的遇到想听的,都一样就取等得最久的。
		// 这些只是优先,不是条件 —— 只要有人可配就立刻配,绝不为此让人干等。
		var pick *Client
		best := -1
		for _, w := range waiting {
			if w == c || away[w] || !matches(c, w) || blocked(c, w) {
				continue
			}
			score := moodFit(c, w)
			if last[c] != w && last[w] != c {
				score += 3 // 换个新人比心情对得上更重要
			}
			if score > best {
				pick, best = w, score
			}
			if best == 5 {
				break // 不会有更合适的了
			}
		}
		return pick
	}

	// enqueue 的调用方须保证 c 当前不在 waiting 里。
	enqueue := func(c *Client) {
		// done 总是先于投递 Gone 关闭,所以 Gone 之后才到的 Register/Skip 会在这里被拦下;
		// 若检查之后才断开,随后的 Gone 会负责清理。
		select {
		case <-c.done:
			return
		default:
		}
		if o := find(c); o != nil {
			dequeue(o)
			pair(c, o)
			return
		}
		waiting = append(waiting, c)
		log.Printf("队列当前等待人数 %d", len(waiting))
		if hostNotifier != nil {
			time.AfterFunc(hostNotifier.after, func() { box <- mmMsg{kind: mmStillWaiting, c: c} })
		}
	}

	handle := func(m mmMsg) {
		// 中枢只有一个,它停了全站就停了:一条消息出错只丢这一条。
		defer func() {
			if e := recover(); e != nil {
				log.Printf("[异常] matchmaker: %v\n%s", e, debug.Stack())
			}
		}()
		switch m.kind {
		case mmRegister:
			totalUsers++
			enqueue(m.c)
			logStatus()

		case mmSkip:
			log.Println("[用户指令] 触发了 /skip 换人机制")
			if p := partners[m.c]; p != nil && p != m.partner {
				return // 指令发出时新配对的通知还在路上:他要换掉的不是这个人,保留新配对
			}
			unpair(m.c)
			dequeue(m.c) // 等待中重复 /skip:先出队,避免重复入队或配到自己
			enqueue(m.c)
			logStatus()

		case mmLeave:
			if partners[m.c] == m.partner {
				unpair(m.c)
				logStatus()
			}

		case mmBlock:
			now := time.Now()
			for k, exp := range blocks {
				if now.After(exp) {
					delete(blocks, k)
				}
			}
			blocks[[2]string{m.c.id, m.blockID}] = now.Add(blockTTL)

		case mmAway:
			away[m.c] = true

		case mmStillWaiting:
			if slices.Contains(waiting, m.c) && !away[m.c] {
				hostNotifier.waiting(m.c)
			}

		case mmBack:
			delete(away, m.c)
			// 还在排队就马上找一次;没找到则留在原来的位置
			if slices.Contains(waiting, m.c) {
				if o := find(m.c); o != nil {
					dequeue(m.c)
					dequeue(o)
					pair(m.c, o)
					logStatus()
				}
			}

		case mmGone:
			totalUsers--
			delete(away, m.c)
			// 计算用户从连入服务到最终彻底断开的长短
			stayDuration := time.Since(m.c.connectTime).Round(time.Second)
			log.Printf("[用户离开] 在树洞内总停留时长: %v", stayDuration)

			dequeue(m.c)
			unpair(m.c) // 若已配对则通知对方
			delete(last, m.c)
			logStatus()
		}
	}
	for m := range box {
		handle(m)
	}
}

// assignPets 决定这一对各是哪只小动物。自选的优先;没选的话,等的人是默认的三花
// (他在等待画面里看到的就是三花),后来的人随机。除非两人自选了同一只,否则不会撞脸。
func assignPets(waiter, newcomer string) (string, string) {
	if waiter == "" {
		waiter = defaultPet
		if newcomer == defaultPet {
			waiter = randomPetExcept(newcomer)
		}
	}
	if newcomer == "" {
		newcomer = randomPetExcept(waiter)
	}
	return waiter, newcomer
}

func randomPetExcept(p string) string {
	for {
		if q := pets[mrand.IntN(len(pets))]; q != p {
			return q
		}
	}
}

// moodFit 给两人今晚的心情打分:一个想说一个想听最好(2),有一方随便次之(1),撞在一起最后(0)。
func moodFit(a, b *Client) int {
	switch {
	case a.mood == "" || b.mood == "":
		return 1
	case a.mood != b.mood:
		return 2
	}
	return 0
}

// matches 要求双方的偏好都被满足;「随便」只代表自己不挑,不能越过对方的偏好。
func matches(a, b *Client) bool {
	return accepts(a, b) && accepts(b, a)
}

// accepts 判断 a 的偏好是否接受 b。
func accepts(a, b *Client) bool {
	if a.seeking == "" {
		return true
	}
	if a.gender == "" || b.gender == "" {
		return false // 有偏好但性别未知,无法判断
	}
	switch a.seeking {
	case "opposite":
		return a.gender != b.gender
	case "same":
		return a.gender == b.gender
	}
	return false
}

// ───────────────────────── 限流(标准库令牌桶,按 IP)─────────────────────────

type bucket struct {
	tokens float64
	last   time.Time
}

// take 取一个令牌。零值即满桶。
func (b *bucket) take(rate, burst float64) bool {
	now := time.Now()
	if b.last.IsZero() {
		b.tokens = burst
	} else {
		b.tokens = min(burst, b.tokens+now.Sub(b.last).Seconds()*rate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	rate    float64 // 每秒补充
	burst   float64 // 桶容量
}

func newLimiter(rate, burst float64) *limiter {
	return &limiter{buckets: make(map[string]*bucket), rate: rate, burst: burst}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		b = &bucket{}
		l.buckets[key] = b
	}
	return b.take(l.rate, l.burst)
}

func (l *limiter) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := time.Now().Add(-ipBucketTTL)
	for k, b := range l.buckets {
		if b.last.Before(cut) {
			delete(l.buckets, k)
		}
	}
}

var (
	connLimiter = newLimiter(connRatePerSec, connBurst)
	gate        = newConnGate(maxConns())
)

func maxConns() int {
	if n, err := strconv.Atoi(os.Getenv("MAX_CONNS")); err == nil && n > 0 {
		return n
	}
	return defaultMaxConns
}

// connGate 管同时在线的连接数。满了就拒绝新来的,保住已经在聊的人,而不是内存耗尽大家一起断。
type connGate struct {
	mu    sync.Mutex
	total int
	max   int
	perIP map[string]int
}

func newConnGate(max int) *connGate { return &connGate{max: max, perIP: make(map[string]int)} }

// enter 占一个名额;ip 为空表示不知道真实 IP,只算总数。返回的 leave 必须恰好调用一次。
func (g *connGate) enter(ip string) (leave func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total >= g.max || (ip != "" && g.perIP[ip] >= maxConnsPerIP) {
		return nil, false
	}
	g.total++
	if ip != "" {
		g.perIP[ip]++
	}
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.total--
		if ip == "" {
			return
		}
		if g.perIP[ip]--; g.perIP[ip] == 0 {
			delete(g.perIP, ip)
		}
	}, true
}

// sessionTable 会话码 → 会话,供切走的人回来找自己的座位。
type sessionTable struct {
	mu sync.Mutex
	m  map[string]*Client
}

var sessions = &sessionTable{m: make(map[string]*Client)}

func (t *sessionTable) add(c *Client) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m[c.session] != nil {
		return false
	}
	t.m[c.session] = c
	return true
}

func (t *sessionTable) get(code string) *Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[code]
}

func (t *sessionTable) remove(c *Client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m[c.session] == c {
		delete(t.m, c.session)
	}
}

func cleanupBuckets() {
	t := time.NewTicker(ipBucketTTL)
	defer t.Stop()
	for range t.C {
		connLimiter.cleanup()
	}
}

// ───────────────────────── 跨域 / IP ─────────────────────────

var upgrader = websocket.Upgrader{
	ReadBufferSize:   1024,
	WriteBufferSize:  1024,
	CheckOrigin:      checkOrigin,
	HandshakeTimeout: 10 * time.Second,
}

var allowedOrigins = parseAllowedOrigins(os.Getenv("ALLOWED_ORIGIN"))

func parseAllowedOrigins(raw string) []string {
	var out []string
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // 非浏览器或同源
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(u.Host, r.Host) || strings.EqualFold(host, hostnameOnly(r.Host)) {
		return true
	}
	if host == "fly.dev" || strings.HasSuffix(host, ".fly.dev") {
		return true
	}
	if host == "localhost" || host == "127.0.0.1" {
		return true
	}
	for _, a := range allowedOrigins {
		if strings.EqualFold(origin, a) {
			return true
		}
	}
	return false
}

func hostnameOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// clientIPHeader 是反向代理写入真实 IP 的请求头,由部署环境指定(Fly.io 用 Fly-Client-IP,
// nginx 一般用 X-Real-IP)。必须是代理会覆盖的头:X-Forwarded-For 的首段客户端可以随便伪造。
var clientIPHeader = os.Getenv("CLIENT_IP_HEADER")

// clientIP 取限流用的 IP。IPv6 按 /64 算,因为一个用户就能用整段。
// 如果请求来自内网而又拿不到真实 IP(反代没配好),返回空、不按 IP 限制 ——
// 否则所有人会被当成同一个 IP 一起挡在门外。
func clientIP(r *http.Request) string {
	if clientIPHeader != "" {
		if a, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get(clientIPHeader))); err == nil {
			return ipKey(a)
		}
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	if a := ap.Addr().Unmap(); !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() {
		return ipKey(a)
	}
	return ""
}

// 日志里的 IP:被拒绝的连接记完整 IP,方便查谁在捣乱;正常用户只记打码的;
// 配对和聊天的日志一律不记 —— 页面承诺了不留记录。

func logIP(r *http.Request, ip string) string {
	if ip == "" {
		return r.RemoteAddr + "(未取到真实 IP)"
	}
	return ip
}

// maskIP 只留网段:123.45.*.*,或 IPv6 的前两组。
func maskIP(ip string) string {
	sep, wild := ".", ".*.*"
	if strings.Contains(ip, ":") {
		sep, wild = ":", ":*"
	}
	parts := strings.SplitN(ip, sep, 3)
	if len(parts) < 3 {
		return "未知 IP"
	}
	return parts[0] + sep + parts[1] + wild
}

func ipKey(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// ───────────────────────── HTTP ─────────────────────────

// oneOf 返回 allowed 中与 v 相同的那个,都不是则返回空。
func oneOf(v string, allowed ...string) string {
	if i := slices.Index(allowed, v); i >= 0 {
		return allowed[i]
	}
	return ""
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func serveWs(w http.ResponseWriter, r *http.Request) {
	// ──────────────────────── 核心公网防线 ────────────────────────
	// 从 URL 的 Query 参数中提取我们约定的暗号 "secret"
	q := r.URL.Query()
	secret := q.Get("secret")
	ip := clientIP(r)
	wssecret := os.Getenv("WS_SECRET")
	if wssecret == "" {
		wssecret = "Mingda2026"
	}
	// 如果暗号不匹配，在门口直接熔断，返回 403 并不给升级 WebSocket 的机会
	if secret != wssecret {
		log.Printf("[拒绝] 暗号错误,IP: %s", logIP(r, ip))
		http.Error(w, "Unauthorized Access", http.StatusForbidden)
		return
	}
	// ─────────────────────────────────────────────────────────────

	if ip != "" && !connLimiter.allow(ip) {
		log.Printf("[拒绝] 连接太频繁,IP: %s", logIP(r, ip))
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}
	session := strings.Clone(q.Get("session"))
	if len(session) < 16 || len(session) > maxIDLen {
		session = "" // 太短的会话码可能被猜中,不接受
	}
	if q.Has("resume") {
		resume(w, r, session)
		return
	}
	leave, ok := gate.enter(ip)
	if !ok {
		log.Printf("[拒绝] 连接数已满(单个 IP 或全站),IP: %s", logIP(r, ip))
		http.Error(w, "Server Full", http.StatusServiceUnavailable)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		leave()
		log.Println("upgrade:", err)
		return
	}
	id := strings.Clone(q.Get("id")) // 复制,别让整条 URL 跟着连接一直占内存
	if id == "" || len(id) > maxIDLen {
		id = newID() // 没带 id 的客户端:只在本次连接内有效
	}
	c := &Client{
		link:        newLink(conn),
		attach:      make(chan *link),
		lost:        make(chan *link),
		session:     session,
		id:          id,
		pet:         oneOf(q.Get("pet"), pets...),
		gender:      oneOf(q.Get("gender"), "male", "female"),
		seeking:     oneOf(q.Get("seeking"), "opposite", "same"),
		mood:        oneOf(q.Get("mood"), "talk", "listen"),
		release:     leave,
		ctrl:        make(chan ctrlMsg, ctrlBuf),
		in:          make(chan inMsg, inBuf),
		done:        make(chan struct{}),
		connectTime: time.Now(), // 初始化用户接入时间
	}
	if c.session != "" && !sessions.add(c) {
		c.session = "" // 会话码撞了(几乎不可能):照常聊,只是不能重连
	}
	log.Printf("[用户进入] 来自 %s", maskIP(ip))
	matchbox <- mmMsg{kind: mmRegister, c: c} // 首次入队;先于各 goroutine 启动,保证排在 Gone 之前
	l := c.link                               // loop 启动后 c.link 归它所有
	go c.run("loop", c.loop)
	c.serve(l)
}

// serve 启动一条连接的读写泵。
func (c *Client) serve(l *link) {
	go c.run("writePump", func() { c.writePump(l) })
	go c.run("readPump", func() { c.readPump(l) })
}

// resume 切走的人凭会话码回来。座位已经没了就回 S:expired。
func resume(w http.ResponseWriter, r *http.Request, session string) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("upgrade:", err)
		return
	}
	l := newLink(conn)
	if c := sessions.get(session); c != nil {
		select {
		case c.attach <- l:
			c.serve(l)
			return
		case <-c.done:
		}
	}
	conn.SetWriteDeadline(time.Now().Add(writeWait))
	conn.WriteMessage(websocket.TextMessage, []byte("S:expired"))
	l.close()
}

func main() {
	if hostNotifier != nil {
		log.Println("[通知] 已开启:有人等候时推送到手机")
	}
	go matchmaker()
	go cleanupBuckets()
	http.HandleFunc("/ws", serveWs)
	// 有 ./static 就用它;否则提供一个内置最小测试页,开箱即可双标签测试。
	if _, err := os.Stat("./static/index.html"); err == nil {
		files := http.FileServer(http.Dir("./static"))
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			// 每次都向服务器确认有没有更新(没变则 304),避免部署后旧页面配新协议。
			w.Header().Set("Cache-Control", "no-cache")
			files.ServeHTTP(w, r)
		})
	} else {
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		})
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8888"
	}
	addr := ":" + port
	log.Println("夜话服务启动于 http://localhost" + addr)
	srv := &http.Server{
		Addr: addr,
		// 不给慢吞吞或超大的请求占着连接的机会。升级成 WebSocket 后这些超时不再生效,由心跳接管。
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	log.Fatal(srv.ListenAndServe())
}
