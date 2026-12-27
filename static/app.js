(() => {
  const $ = (id) => document.getElementById(id);
  const app = $("app");
  const MOBILE = matchMedia("(pointer: coarse)").matches; // 手机和平板
  const TALK_MS = 15 * 60 * 1000;
  const SECRET = "Mingda2026"; // 须与服务端 WS_SECRET 一致。公开可见,只挡盲扫,不是密码
  const COMMANDS = ["/skip", "/next", "/leave", "/block", "/typing"];
  // 提到这些时,给出求助电话。消息照常发送 —— 不能让人以为说出口了却没人回应
  const CRISIS = ["自杀", "想死", "不想活", "活不下去", "轻生", "割腕", "自残", "结束生命"];

  // ───────── 设置 ─────────
  function load(store, key) {
    try {
      return store.getItem(key);
    } catch {
      return null;
    }
  }
  function save(store, key, value) {
    try {
      store.setItem(key, value);
    } catch {}
  }
  const prefs = { gender: "", seeking: "", pet: "", sound: true };
  try {
    const old = JSON.parse(load(localStorage, "yehua") || "{}");
    if (["male", "female"].includes(old.gender)) prefs.gender = old.gender;
    if (["opposite", "same"].includes(old.seeking) && prefs.gender) prefs.seeking = old.seeking;
    if (Object.hasOwn(PETS, old.pet || "")) prefs.pet = old.pet;
    prefs.sound = old.sound !== false;
  } catch {}

  const savePrefs = () => save(localStorage, "yehua", JSON.stringify(prefs));

  const randomCode = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");

  // 只在这个标签页里有效的随机串,用于「不想再遇到 TA」;关掉标签页就没了
  let tabId = load(sessionStorage, "yehua-id");
  if (!tabId) {
    tabId = randomCode();
    save(sessionStorage, "yehua-id", tabId);
  }

  // 今晚想做什么。每晚心情不同,所以不保存
  const mood = () => document.querySelector("input[name=mood]:checked")?.value ?? "";
  const OPENERS = {
    talk: ["能听我说件事吗", "今天有点难过", "我睡不着，你呢"],
    listen: ["今天过得怎么样", "想说什么都行，我在听", "慢慢说，不着急"],
    "": ["你也睡不着吗", "今天有遇到什么好事吗", "随便说点什么吧"],
  };
  function introduce(theirs) {
    if (theirs === "talk") return mood() === "talk" ? "\nTA 也有话想说，你们可以轮着来" : "\nTA 今晚想说说心事";
    if (theirs === "listen") return "\nTA 今晚想听人说说";
    return "";
  }

  const myPet = () => prefs.pet || "calico";
  const hostPet = () => (myPet() === "golden" ? "calico" : "golden"); // 首页上陪着的那只

  // ───────── 声音:只用代码合成,不加载音频文件 ─────────
  let audio = null;
  let lastPing = 0;
  // 浏览器只允许在用户点击之后出声,所以每次点击时都唤醒一下(iOS 切回来后也需要)
  function wakeAudio() {
    if (!prefs.sound) return;
    try {
      audio ??= new AudioContext();
      if (audio.state !== "running") audio.resume().catch(() => {});
    } catch {}
  }
  function tone(freq, volume, at, length) {
    const osc = audio.createOscillator();
    const gain = audio.createGain();
    const start = audio.currentTime + at;
    osc.frequency.value = freq;
    gain.gain.setValueAtTime(0, start);
    gain.gain.linearRampToValueAtTime(volume, start + 0.005);
    gain.gain.exponentialRampToValueAtTime(0.0001, start + length);
    osc.connect(gain).connect(audio.destination);
    osc.start(start);
    osc.stop(start + length);
  }
  // 有人坐下:像杯子轻轻碰了一下。安卓同时震一下(iPhone 的浏览器不支持震动)
  function clink() {
    if (!prefs.sound) return;
    navigator.vibrate?.(80);
    if (audio?.state !== "running") return;
    tone(1568, 0.12, 0, 0.5);
    tone(2349, 0.06, 0, 0.35);
    tone(2093, 0.07, 0.11, 0.6);
  }
  // 切到别处时收到消息:更轻,几秒内最多一次
  function ping() {
    if (!prefs.sound || !document.hidden || Date.now() - lastPing < 5000) return;
    lastPing = Date.now();
    if (audio?.state === "running") tone(1047, 0.06, 0, 0.4);
  }
  document.addEventListener("click", wakeAudio);

  // ───────── 别让手机自动熄屏:一熄屏网页就停了,等的人也就错过了 ─────────
  let lock = null;
  let lockTimer = 0;
  let wantLock = false;
  async function keepAwake(ms) {
    clearTimeout(lockTimer);
    wantLock = ms > 0;
    if (!wantLock) {
      lock?.release().catch(() => {});
      lock = null;
      return;
    }
    lockTimer = setTimeout(() => keepAwake(0), ms);
    await holdLock();
  }
  async function holdLock() {
    if (!wantLock || document.hidden || (lock && !lock.released)) return;
    try {
      const got = await navigator.wakeLock.request("screen");
      if (wantLock) lock = got;
      else got.release();
    } catch {} // 不支持或省电模式:照常用,只是会熄屏
  }

  // ───────── 画面 ─────────
  let stage = "home";
  let pair = { me: myPet(), ta: null };
  let waitTimer = 0;

  function show(next) {
    stage = next;
    app.dataset.stage = next;
    for (const el of document.querySelectorAll(".stage")) el.hidden = el.id !== next;
    clearInterval(waitTimer);
    showAway(false);
    showTyping(false);
    return $(next).querySelector(".view");
  }

  function showHome() {
    const seek = { "": "和谁聊都行", opposite: "只和异性聊", same: "只和同性聊" }[prefs.seeking];
    $("prefs").textContent = "现在：" + seek;
    keepAwake(0);
    Scene.show(show("home"), { me: myPet(), ta: hostPet() });
  }

  function showSound() {
    $("sound").innerHTML = prefs.sound ? "有人来会响一声 <u>关掉</u>" : "声音已关 <u>打开</u>";
  }

  function showWait() {
    keepAwake(10 * 60 * 1000); // 最多 10 分钟,免得忘了关把电耗光
    showSound();
    const since = Date.now();
    const HINT = MOBILE ? "尽量别切出去，切走会暂停配对" : "先喝口热的，想想从哪说起";
    $("waitText").textContent = HINT;
    $("waitTime").textContent = "已经等了 0 秒";
    Scene.show(show("wait"), { me: myPet(), ta: null, seat: true });
    waitTimer = setInterval(() => {
      const s = Math.floor((Date.now() - since) / 1000);
      $("waitTime").textContent = "已经等了 " + (s < 60 ? "" : Math.floor(s / 60) + " 分 ") + (s % 60) + " 秒";
      if (s < 30 || $("waitText").textContent !== HINT) return;
      $("waitText").textContent = prefs.seeking
        ? "这会儿合适的人不多，设置里改成谁都行会快一点"
        : MOBILE
          ? "这会儿人不多，开着放在旁边就好，屏幕不会熄"
          : "这会儿人不多，可以先开着，有人来会提醒你";
    }, 1000);
  }

  function showChat(me, ta, theirs) {
    pair = { me, ta };
    $("log").textContent = "";
    $("input").value = "";
    fitInput();
    $("openers").hidden = false;
    document.querySelectorAll(".say").forEach((b, i) => (b.textContent = OPENERS[mood()][i]));
    resetLeave();
    const view = show("chat");
    Scene.show(view, { layout: "chat", me, ta: null });
    Scene.arrive(ta);
    note(`有人坐下来了\n这次你是${PETS[me].name}，TA 是${PETS[ta].name}${introduce(theirs)}`);
    if (MOBILE) note("切出去别超过 1 分钟，TA 会等你");
    startTimer();
    keepAwake(TALK_MS);
    clink();
    if (document.hidden) document.title = "有人来了 · 夜话";
    // 手机上不自动弹键盘,免得盖住开场白
    if (matchMedia("(hover: hover) and (pointer: fine)").matches) $("input").focus();
  }

  const AFTER = {
    me: ["你离开了", "说过的话没有留下"],
    ta: ["TA 先走了", "说过的话没有留下\n能说出来，就很好"],
    time: ["15 分钟到了", "说过的话没有留下\n能说出来，就很好"],
    lost: ["连接断了", "可能是网络不太好"],
    late: ["离开得有点久", "座位只能留 1 分钟，这段对话已经结束了"],
    refused: ["没连上", "可能是人太多，或者网络不太好\n过一会儿再试试"],
  };
  function showAfter(why) {
    stopTimer();
    keepAwake(0);
    $("log").textContent = ""; // 上一段对话立即消失
    $("input").value = "";
    $("afterTitle").textContent = AFTER[why][0];
    $("afterText").textContent = AFTER[why][1];
    $("again").disabled = false;
    $("block").hidden = ["lost", "late", "refused"].includes(why);
    $("block").disabled = false;
    $("block").innerHTML = "<u>不想再遇到 TA</u>";
    const view = show("after");
    Scene.show(view, { me: pair.me, ta: why === "me" ? null : pair.ta });
    if (why !== "me") Scene.depart();
  }

  // ───────── 倒计时:一直显示但不抢眼,最后 1 分钟才变亮并提醒 ─────────
  let deadline = 0;
  let ticker = 0;
  let warned = false;
  function startTimer() {
    stopTimer();
    deadline = Date.now() + TALK_MS;
    warned = false;
    $("timer").classList.remove("soon");
    tick();
    ticker = setInterval(tick, 500);
  }
  function stopTimer() {
    clearInterval(ticker);
  }
  function tick() {
    const left = Math.ceil((deadline - Date.now()) / 1000);
    if (left <= 0) {
      transmit("/leave");
      showAfter("time");
      return;
    }
    $("left").textContent = Math.floor(left / 60) + ":" + String(left % 60).padStart(2, "0");
    if (left > 60) return;
    if (!warned) {
      warned = true;
      $("timer").classList.add("soon");
      note("还有最后 1 分钟，想说的可以说了");
    }
  }

  // ───────── 输入框上方的状态:重连中 / 对方暂离 / 正在打字 ─────────
  let typingTimer = 0;
  let awayTimer = 0;
  let lastTyping = 0;
  let taTyping = false;
  let taAway = false;
  function refreshStatus() {
    const text = !session ? "" : !online ? "正在重新连接" : taAway ? "TA 暂时离开了，座位留 1 分钟" : taTyping ? "TA 正在打字" : "";
    const log = $("log");
    const atEnd = log.scrollHeight - log.scrollTop - log.clientHeight < 80;
    $("status").hidden = !text;
    if (atEnd) log.scrollTop = log.scrollHeight; // 状态行出现时别盖住最后一条
    $("statusText").textContent = text;
    $("status").classList.toggle("moving", !taAway || !online);
    Scene.typing(taTyping && !taAway);
    Scene.asleep(taAway);
  }
  function showTyping(on) {
    clearTimeout(typingTimer);
    taTyping = on;
    if (on) typingTimer = setTimeout(() => showTyping(false), 4000); // 没有新信号就当停下了
    refreshStatus();
  }
  function showAway(on) {
    clearTimeout(awayTimer);
    if (!on) taAway = false;
    // 只是切出去一两秒就不提了
    else awayTimer = setTimeout(() => ((taAway = true), refreshStatus()), 2000);
    refreshStatus();
  }
  // 只告诉对方「在打字」,不传内容;最多每 2 秒一次
  function tellTyping() {
    if (stage !== "chat" || !input.value.trim() || Date.now() - lastTyping < 2000) return;
    lastTyping = Date.now();
    transmit("/typing");
  }

  // ───────── 聊天内容 ─────────
  function append(el) {
    const log = $("log");
    const nearEnd = log.scrollHeight - log.scrollTop - log.clientHeight < 80;
    log.append(el);
    if (nearEnd || el.classList.contains("mine")) log.scrollTop = log.scrollHeight;
  }
  function bubble(text, who) {
    const d = document.createElement("div");
    d.className = "b " + who;
    d.textContent = text;
    append(d);
    Scene.hop(who === "mine" ? "me" : "ta");
  }
  function note(text) {
    const d = document.createElement("div");
    d.className = "note";
    d.textContent = text;
    append(d);
  }
  function help(before, after) {
    const d = document.createElement("div");
    d.className = "note help";
    const a = document.createElement("a");
    a.href = "tel:12356";
    a.textContent = "12356";
    d.append(before, a, after + "有危险时请打 110 或 120。");
    append(d);
  }
  const isCrisis = (text) => CRISIS.some((w) => text.includes(w));
  let helped = {};

  function say(raw) {
    const text = raw.trim();
    if (!text || stage !== "chat") return false;
    // 恰好打出指令的字样时加个空格,让服务端当成普通聊天
    if (!transmit(COMMANDS.includes(text) ? text + " " : text)) return false;
    lastTyping = 0;
    $("openers").hidden = true;
    bubble(text, "mine");
    if (isCrisis(text) && !helped.me) {
      helped.me = true;
      help("你说的这些很重要。如果现在很难熬，可以打 ", " 心理援助热线。");
    }
    return true;
  }

  // ───────── 连接 ─────────
  // 一次会话可以换好几条连接:手机切到后台时系统会掐断它,服务器留座 1 分钟,
  // 回来凭会话码接上。
  const SEAT_MS = 60 * 1000;
  let ws = null;
  let session = null; // 会话码;null 表示没有进行中的会话
  let online = false; // 可以收发
  let lostAt = 0; // 从什么时候起断着
  let retryTimer = 0;

  function transmit(text) {
    if (!online || ws.readyState !== WebSocket.OPEN) return false;
    ws.send(text);
    return true;
  }
  // 真的走了:让服务器立刻收场,不用留座
  function hangUp() {
    clearTimeout(retryTimer);
    transmit("/bye");
    const old = ws;
    ws = null; // 先解除引用,旧连接的事件就不再影响画面
    session = null;
    online = false;
    old?.close();
  }

  function connect() {
    hangUp();
    showWait();
    session = randomCode();
    const extra = {};
    for (const k of ["gender", "seeking", "pet"]) if (prefs[k]) extra[k] = prefs[k];
    if (mood()) extra.mood = mood();
    open(extra);
  }

  function open(extra) {
    const fresh = !("resume" in extra);
    const q = new URLSearchParams({ secret: SECRET, id: tabId, session, ...extra });
    const old = ws;
    const sock = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/ws?" + q);
    ws = sock;
    online = false;
    old?.close();
    const giveUp = setTimeout(() => sock.close(), 8000); // 网络半死不活时别一直干等
    sock.onopen = () => {
      clearTimeout(giveUp);
      if (ws === sock && fresh) online = true; // 重连的要等服务器回 resumed
    };
    sock.onmessage = (e) => {
      if (ws === sock) receive(String(e.data));
    };
    sock.onclose = () => {
      clearTimeout(giveUp);
      if (ws !== sock) return;
      if (fresh && !online) {
        ws = session = null;
        showAfter("refused");
        return;
      }
      if (online) lostAt = Date.now();
      online = false;
      if (!document.hidden && stage !== "after") retry();
    };
  }

  function retry() {
    clearTimeout(retryTimer);
    if (Date.now() - lostAt > SEAT_MS + 10000) {
      hangUp();
      showAfter("lost");
      return;
    }
    refreshStatus();
    retryTimer = setTimeout(() => open({ resume: "1" }), Date.now() - lostAt < 1000 ? 0 : 1500);
  }

  // 切走和回来。电脑上切标签页不会断线,不用管;手机上一律当作离开,回来就换条新连接
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) document.title = "夜话";
    if (document.hidden) {
      if (MOBILE) transmit("/away");
      return;
    }
    holdLock(); // 防熄屏的锁切走时会被系统收回,回来再要一次
    if (!session || (online && !MOBILE)) return;
    clearTimeout(retryTimer);
    lostAt = Date.now(); // 座位还在不在由服务器说了算
    open({ resume: "1" });
    refreshStatus();
  });
  // 关掉或离开页面(切到别的 App 不会触发)
  addEventListener("pagehide", hangUp);
  addEventListener("pageshow", (e) => e.persisted && location.reload());

  function receive(raw) {
    if (raw.startsWith("M:")) {
      if (stage !== "chat") return;
      const text = raw.slice(2);
      showAway(false);
      showTyping(false);
      $("openers").hidden = true;
      bubble(text, "other");
      ping();
      if (isCrisis(text) && !helped.ta) {
        helped.ta = true;
        help("TA 现在可能很难受。不用想着怎么劝，听着就好。也可以告诉 TA，", " 是全国心理援助热线。");
      }
      return;
    }
    const [kind, me, ta, theirs] = raw.slice(2).split(" ");
    if (kind === "matched") {
      helped = {};
      const known = (p, or) => (Object.hasOwn(PETS, p || "") ? p : or);
      showChat(known(me, myPet()), known(ta, hostPet()), theirs);
    } else if (kind === "resumed") {
      online = true;
      refreshStatus();
    } else if (kind === "expired") {
      const was = stage;
      ws = session = null;
      if (was === "wait") connect();
      else if (was === "chat") showAfter("late");
    } else if (kind === "partner_away" || kind === "partner_back") {
      if (stage === "chat") showAway(kind === "partner_away");
    } else if (kind === "typing") {
      if (stage === "chat") showTyping(true);
    } else if (kind === "waiting") {
      showWait();
    } else if (kind === "partner_left") {
      // 双方各自计时,对方可能早到零点几秒:那也算时间到了
      if (stage === "chat") showAfter(deadline - Date.now() < 3000 ? "time" : "ta");
    } else if (kind === "blocked") {
      $("block").disabled = true;
      $("block").textContent = "好，不会再遇到 TA 了";
    } else if (kind === "rate_limited") {
      if (stage === "chat") note("说得有点快，刚才那句没发出去");
      else if (stage === "after") {
        $("afterText").textContent = "找得有点快，歇几秒再试";
        $("again").disabled = false;
      }
    }
  }

  // ───────── 按钮 ─────────
  $("start").onclick = connect;
  $("sound").onclick = () => {
    prefs.sound = !prefs.sound;
    savePrefs();
    showSound();
    if (prefs.sound) {
      wakeAudio();
      audio?.resume().then(clink, () => {}); // 让人听听是什么声音
    }
  };
  $("cancel").onclick = () => {
    hangUp();
    showHome();
  };
  $("again").onclick = () => {
    $("again").disabled = true; // 等服务端回 waiting 或 rate_limited
    if (!transmit("/skip")) connect();
  };
  $("done").onclick = () => {
    hangUp();
    showHome();
  };
  $("block").onclick = () => {
    if (transmit("/block")) $("block").disabled = true;
    else $("block").textContent = "离开太久，这次没能记下";
  };

  // 离开要点两下,免得手滑
  let leaveTimer = 0;
  function resetLeave() {
    clearTimeout(leaveTimer);
    leaveTimer = 0;
    $("leave").textContent = "离开";
  }
  $("leave").onclick = () => {
    if (!leaveTimer) {
      $("leave").textContent = "真的要走吗？";
      leaveTimer = setTimeout(resetLeave, 3000);
      return;
    }
    resetLeave();
    transmit("/leave");
    showAfter("me");
  };

  const input = $("input");
  function fitInput() {
    input.style.height = "";
    if (input.scrollHeight > 46) input.style.height = Math.min(input.scrollHeight, 122) + "px";
  }
  input.oninput = () => {
    fitInput();
    tellTyping();
  };
  input.onkeydown = (e) => {
    // 输入法组字时的回车是选词,不是发送
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault();
      $("form").requestSubmit();
    }
  };
  $("form").onsubmit = (e) => {
    e.preventDefault();
    if (say(input.value)) {
      input.value = "";
      fitInput();
    }
    input.focus();
  };
  $("send").onpointerdown = (e) => e.preventDefault(); // 点发送时别收起手机键盘
  for (const b of document.querySelectorAll(".say")) b.onclick = () => say(b.textContent);

  // ───────── 设置面板 ─────────
  const dialog = $("settings");
  const radios = (name) => [...dialog.querySelectorAll(`input[name=${name}]`)];
  const picked = (name) => radios(name).find((r) => r.checked)?.value ?? "";
  for (const [key, pet] of Object.entries(PETS)) {
    const label = document.createElement("label");
    const radio = Object.assign(document.createElement("input"), { type: "radio", name: "pet", value: key });
    const face = document.createElement("span");
    const c = Object.assign(document.createElement("canvas"), { width: 32, height: 30 });
    c.getContext("2d").drawImage(Scene.portrait(key), 0, 0);
    face.append(c, pet.name);
    label.append(radio, face);
    $("petPicker").append(label);
  }
  let petTouched = false;
  function checkSettings() {
    const missing = picked("seeking") && !picked("gender");
    $("genderHint").textContent = missing ? "要按性别找人，得先选自己是男生还是女生" : "";
    $("saveSettings").disabled = !!missing;
  }
  dialog.onchange = (e) => {
    if (e.target.name === "pet") petTouched = true;
    checkSettings();
  };
  $("openSettings").onclick = () => {
    petTouched = false;
    for (const name of ["gender", "seeking"]) for (const r of radios(name)) r.checked = r.value === prefs[name];
    for (const r of radios("sound")) r.checked = r.value === (prefs.sound ? "on" : "off");
    for (const r of radios("pet")) r.checked = r.value === myPet();
    checkSettings();
    dialog.showModal();
  };
  $("saveSettings").onclick = () => {
    prefs.gender = picked("gender");
    prefs.seeking = picked("seeking");
    if (petTouched) prefs.pet = picked("pet");
    prefs.sound = picked("sound") === "on";
    savePrefs();
    showHome();
  };

  // ───────── 可视区域 ─────────
  const vv = window.visualViewport;
  function fitScreen() {
    if (vv && vv.scale === 1) {
      app.style.setProperty("--top", vv.offsetTop + "px");
      app.style.setProperty("--height", vv.height + "px");
    }
    Scene.measure();
    $("log").scrollTop = $("log").scrollHeight;
  }
  if (vv) {
    vv.addEventListener("resize", fitScreen);
    vv.addEventListener("scroll", fitScreen);
  }

  fitScreen();
  showHome();
})();
