// 画面:一块低分辨率画布,放大若干整数倍显示。只负责画,不知道聊天的事。
const Scene = (() => {
  const canvas = document.getElementById("scene");
  const ctx = canvas.getContext("2d");
  const calm = matchMedia("(prefers-reduced-motion: reduce)");

  const C = { ground: "#17161a", cloth: "#26242a", dot: "#4b4850", top: "#918d95", moon: "#918d95", cup: "#dedad2" };
  const W = 32; // 小动物的宽高(格)
  const H = 30;
  const TICK = 120;

  const MUG = ["########..", "#cccccc###", "########.#", "########.#", "########.#", "#########.", ".######..."];
  const MOON = ["...####..", "..###....", ".###.....", ".###.....", ".###.....", ".####....", "..#####.#", "...#####."];
  const STEAM = [[[2, 1], [5, 0], [1, 3], [4, 2]], [[1, 0], [4, 1], [2, 2], [5, 3]], [[2, 0], [5, 2], [1, 1], [4, 3]]];

  // 预先画好每只的几帧:睁眼、闭眼、抖耳朵
  const cache = {};
  function frames(key) {
    if (cache[key]) return cache[key];
    const pet = PETS[key];
    const make = (edit) => {
      const g = pet.rows.map((r) => [...r].map((ch) => pet.colors[ch] || null));
      if (edit) edit(g);
      const c = document.createElement("canvas");
      c.width = W;
      c.height = H;
      const x = c.getContext("2d");
      g.forEach((row, j) => row.forEach((col, i) => {
        if (col) {
          x.fillStyle = col;
          x.fillRect(i, j, 1, 1);
        }
      }));
      return c;
    };
    const y = pet.eyeRow;
    return (cache[key] = {
      open: make(),
      blink: make((g) => {
        for (const x of [8, 20]) {
          for (let j = 0; j < 4; j++) {
            const skin = x === 8 ? g[y + j][7] : g[y + j][24];
            for (let i = 0; i < 4; i++) g[y + j][x + i] = j === 2 ? "#1d181b" : skin;
          }
        }
      }),
      look: make((g) => {
        // 眼睛往右挪一格:看向旁边的座位
        for (const x of [8, 20]) {
          for (let j = 0; j < 4; j++) {
            const eye = g[y + j].slice(x, x + 4);
            const skin = g[y + j][x === 8 ? 7 : 24];
            for (let i = 0; i < 4; i++) g[y + j][x + 1 + i] = eye[i] === "#1d181b" || eye[i] === "#fff" ? eye[i] : skin;
            g[y + j][x] = skin;
          }
        }
      }),
      ear: make((g) => {
        // 左耳尖往外歪一格
        for (let j = 0; j < 5; j++) {
          const left = g[j].slice(1, 14);
          for (let i = 0; i < 13; i++) g[j][i] = left[i];
        }
      }),
    });
  }

  // 一只小动物的状态:x 是相对座位的偏移(格),0 就是坐好了
  const actor = (pet) => ({ pet, x: 0, goal: 0, hop: 0, blinkAt: 20, earAt: 50, on: true });
  const me = actor("calico");
  const ta = actor("golden");

  let view = null; // 当前 .view 元素
  let layout = "home"; // home:我左他右;chat:他左我右
  let seat = false; // 是否画空座位的虚线(等人时)
  // ta.asleep:对方暂时离开时闭着眼
  let typing = false; // 对方头上的打字气泡
  let t = 0;
  let scale = 5;
  let box = null; // view 的位置,单位:格

  function measure() {
    const app = canvas.parentElement.getBoundingClientRect();
    const r = view.getBoundingClientRect();
    const small = view.querySelector(".bar") && app.width < 720; // 手机聊天页:只留桌沿
    const slim = small && r.height < 90; // 键盘弹出时:只有一条,紧贴着画
    const room = small && !slim ? 44 : 0;
    scale = Math.max(2, Math.min(9, Math.floor(r.width / 76), Math.floor((r.height - room) / (small ? 38 : 62))));
    canvas.width = Math.ceil(app.width / scale);
    canvas.height = Math.ceil(app.height / scale);
    canvas.style.width = canvas.width * scale + "px";
    canvas.style.height = canvas.height * scale + "px";
    const wide = app.width >= 720;
    box = {
      small,
      slim,
      wide,
      left: Math.round((r.left - app.left) / scale),
      width: Math.floor(r.width / scale),
      top: Math.ceil((r.top - app.top) / scale),
      bottom: Math.floor((r.bottom - app.top) / scale),
    };
    draw();
  }

  function sprite(rows, x, y, colors) {
    rows.forEach((row, j) => [...row].forEach((ch, i) => {
      if (colors[ch]) {
        ctx.fillStyle = colors[ch];
        ctx.fillRect(x + i, y + j, 1, 1);
      }
    }));
  }
  const rect = (x, y, w, h, c) => {
    ctx.fillStyle = c;
    ctx.fillRect(x, y, w, h);
  };

  function drawActor(a, x, table) {
    if (!a.on) return;
    const f = frames(a.pet);
    const img = a.asleep || a.blinkAt <= 0 ? f.blink : a.earAt <= 0 ? f.ear : seat && t % 45 > 28 ? f.look : f.open;
    const walking = a.x !== a.goal;
    const up = walking ? (t % 4 < 2 ? 2 : 0) : [0, 2, 3, 2, 0][a.hop] || 0;
    const px = x + Math.round(a.x);
    const py = table - H - up;
    if (!walking && !up && t % 16 < 7) {
      // 呼吸:上半身下沉一格,爪子不动
      ctx.drawImage(img, 0, 24, W, 6, px, py + 24, W, 6);
      ctx.drawImage(img, 0, 0, W, 24, px, py + 1, W, 24);
    } else {
      ctx.drawImage(img, px, py);
    }
  }

  function draw() {
    if (!box) return;
    const w = canvas.width;
    const h = canvas.height;
    ctx.clearRect(0, 0, w, h);
    const cx = box.left + Math.floor(box.width / 2);
    const table = box.wide ? Math.round(box.top + (box.bottom - box.top) * 0.66) : box.bottom - (box.slim ? 3 : box.small ? 7 : 25);

    if (box.small) rect(0, 0, w, h, C.ground);
    // 星星只落在小动物上方的空处,不压到字
    for (let i = 0; i < 9; i++) {
      const sx = box.left + ((i * 37 + 11) % Math.max(1, box.width));
      const sy = box.top + 1 + ((i * 23 + 5) % Math.max(1, table - H - box.top - 1));
      if (table - H - box.top < 6 && !box.small) break;
      // 手机聊天页:让开左上角的倒计时和右上角的「离开」
      if (box.small && sy * scale < 48 && (sx < w * 0.36 || sx > w * 0.78)) continue;
      rect(sx, sy, 1, 1, (t + i * 9) % 60 < 6 ? C.dot : C.top);
    }
    if (!box.small) {
      const mx = box.wide ? box.left + box.width - 18 : w - 14;
      if (!box.wide || table - H > 22) sprite(MOON, mx, box.wide ? 10 : 7, { "#": C.moon });
      rect(box.left, table + 3, box.width, h, C.ground);
    }

    // 座位
    const L = cx - 35;
    const R = cx + 3;
    const mine = layout === "chat" ? R : L;
    const theirs = layout === "chat" ? L : R;
    if (seat && !ta.on) {
      const lit = Math.floor(t / 3) % 16;
      const pts = [];
      for (let i = 0; i < 5; i++) pts.push([2, 26 - i * 5]);
      for (let i = 0; i < 6; i++) pts.push([5 + i * 4, 3]);
      for (let i = 0; i < 5; i++) pts.push([28, 6 + i * 5]);
      pts.forEach(([x, y], i) => rect(theirs + x, table - H + y, 1, 1, i === lit ? C.cup : C.dot));
      dots(theirs + 9, table - 15, 3, 3, C.cup);
    }
    if (!box.small) {
      drawActor(ta, theirs, table);
      drawActor(me, mine, table);
      rect(cx - 37, table, 74, 3, C.top);
      rect(cx - 37, table + 3, 74, 1, C.dot);
      rect(cx - 33, table + 4, 66, 13, C.cloth);
      for (let i = 0; i < 11; i++) rect(cx - 33 + i * 6, table + 17, 4, 1, C.cloth);
      for (let i = 0; i < 7; i++) rect(cx - 29 + i * 10, table + 8, 1, 1, C.dot);
      mug(cx - 36, table);
      mug(cx + 26, table);
    } else {
      rect(0, table - 1, w, 1, C.dot);
      rect(0, table, w, 8, C.cloth);
      drawActor(ta, theirs, table + 2);
      drawActor(me, mine, table + 2);
    }
    if (typing && !box.slim && ta.on && ta.x === 0) {
      // 冒在两只中间偏上,朝着对方;不够高时贴着画面顶
      bubble(theirs + (layout === "chat" ? 26 : -8), Math.max(box.top + 1, table + (box.small ? 2 : 0) - H - 6));
    }
  }
  // 三个依次跳动的点
  function dots(x, y, size, gap, color) {
    for (let i = 0; i < 3; i++) {
      const phase = (t + 12 - i * 2) % 12;
      const up = calm.matches ? 0 : [0, 1, 2, 2, 1][phase] || 0;
      rect(x + i * (size + gap), y - up, size, size, color);
    }
  }
  function bubble(x, y) {
    rect(x + 1, y, 13, 9, C.cup);
    rect(x, y + 1, 15, 7, C.cup);
    rect(x + 3, y + 9, 2, 1, C.cup);
    dots(x + 3, y + 5, 1, 3, C.ground);
  }
  function mug(x, table) {
    sprite(MUG, x, table - 7, { "#": C.cup, c: C.dot });
    for (const [i, j] of STEAM[Math.floor(t / 4) % 3]) rect(x + i, table - 12 + j, 1, 1, C.top);
  }

  function step(a) {
    if (a.x !== a.goal) {
      a.x += Math.sign(a.goal - a.x) * Math.min(4, Math.abs(a.goal - a.x));
      if (a.x === a.goal && a.goal !== 0) a.on = false; // 走出画面
    }
    if (a.hop) a.hop--;
    if (--a.blinkAt < -1) a.blinkAt = 18 + Math.random() * 30;
    if (--a.earAt < -1) a.earAt = 40 + Math.random() * 60;
  }
  setInterval(() => {
    if (document.hidden || !view) return;
    if (calm.matches) {
      for (const a of [me, ta]) {
        if (a.goal !== 0) a.on = false;
        if (a.x !== a.goal) a.x = a.goal;
      }
      return draw();
    }
    t++;
    step(me);
    step(ta);
    draw();
  }, TICK);

  new ResizeObserver(() => view && measure()).observe(canvas.parentElement);

  return {
    // 换画面。opts:{layout, seat, me, ta} —— ta 为 null 表示座位空着
    show(el, opts) {
      view = el;
      layout = opts.layout || "home";
      seat = !!opts.seat;
      typing = false;
      me.pet = opts.me;
      me.x = me.goal = 0;
      if (opts.ta) Object.assign(ta, { pet: opts.ta, on: true, x: 0, goal: 0 });
      else if (opts.ta === null) ta.on = false;
      measure();
    },
    measure() {
      if (view) measure();
    },
    // 对方从画面外走过来坐下
    arrive(pet) {
      const from = layout === "chat" ? -48 : 48;
      Object.assign(ta, { pet, on: true, x: calm.matches ? 0 : from, goal: 0 });
      draw();
    },
    depart() {
      if (ta.on) ta.goal = layout === "chat" ? -80 : 80;
    },
    hop(who) {
      (who === "me" ? me : ta).hop = 5;
    },
    asleep(on) {
      ta.asleep = on;
    },
    typing(on) {
      typing = on;
    },
    portrait: (key) => frames(key).open,
  };
})();
