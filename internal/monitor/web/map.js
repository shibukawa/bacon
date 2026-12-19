import { h, setText, clock, count, span, go } from "./util.js";
import { get } from "./api.js";
import { Loader, Waterfall, help } from "./traces.js";
import { layout } from "./layout.js";
import { warp, glimpse } from "./warp.js";
import { Scene, rgb } from "./scene.js";
import { HealthBox, healthQuery } from "./health.js";
import { KeepBox } from "./files.js";

// The colours have no meaning. They only let the eye follow a request.
// Requests without a trace, which bacon saw, are grey: one hop each.
const UNTRACED = "#a4adb8";
const COLORS = ["#ff5d5d", "#ff9f1c", "#ffd60a", "#8ac926", "#1fc98b", "#19c3e6", "#4d8dff", "#9b6bff", "#f45bd0", "#c98b5b"];
const SHOWN = 10; // requests that move at the same time
const PATIENCE = 6000; // ms to wait for missing spans; SDKs send every 5 s
const STAY = 600; // ms at the end
const LOST = 12000; // ms after which the spans of a request that was seen are not expected any more

const stored = (k, v) => { try { return v === undefined ? JSON.parse(localStorage.getItem(k)) : localStorage.setItem(k, JSON.stringify(v)); } catch { return null; } };

export class ServiceMap {
  constructor(id) {
    this.plays = []; // on the map
    this.known = new Map(); // what is done with a trace, by ID
    this.waiting = new Map(); // for spans that are missing, by trace ID
    this.left = new Set(); // IDs of health checks that are not shown
    this.missed = 0;
    this.no = 0;
    this.version = -1;
    this.paused = matchMedia("(prefers-reduced-motion: reduce)").matches;
    this.moved = stored("bacon-map-places") || {};

    this.canvas = h("canvas", { role: "img", ariaLabel: "Map of the services with requests moving between them. The list of connections and the traces have the same content as text." });
    this.scene = new Scene(this.canvas);
    this.pause = h("button", { onclick: () => this.setPaused(!this.paused) });
    this.speed = h("input", { type: "range", min: 0, max: 3, step: .1, value: stored("bacon-map-speed") ?? 2, ariaLabel: "Speed", oninput: () => this.setSpeed() });
    this.speedText = h("output");
    this.solo = h("input", { type: "checkbox", onchange: () => this.kick() });
    this.reset = h("button", { hidden: !Object.keys(this.moved).length, onclick: () => this.moveBack() }, "Reset places");
    this.health = new HealthBox("map", () => { this.left.clear(); this.loader.load(); this.traces.load(); });
    this.note = h("span", { className: "muted" });
    this.list = h("div", { className: "map-list" });
    this.none = h("div", { hidden: true });
    this.roads = h("ul");
    this.title = h("h2");
    this.at = h("output", { className: "muted" });
    this.seek = h("input", { type: "range", min: 0, max: 1, step: "any", ariaLabel: "Moment of the request", oninput: () => this.jump(+this.seek.value) });
    this.full = h("a", {}, "Open the trace");
    this.falls = new Waterfall({ onseek: t => this.jump(t) });
    this.detail = h("section", { className: "card", hidden: true },
      h("div", { className: "title" }, this.title, h("button", { onclick: () => this.replay() }, "Play again"), this.seek, this.at, this.full, h("button", { onclick: () => this.select(null) }, "Close")),
      this.falls.el);
    this.stage = h("div", { className: "map-stage" }, this.canvas, h("div", { className: "map-zoom" },
      h("button", { ariaLabel: "Zoom in", onclick: () => { this.scene.zoom(1.25); this.kick(); } }, "+"),
      h("button", { ariaLabel: "Zoom out", onclick: () => { this.scene.zoom(.8); this.kick(); } }, "−"),
      h("button", { onclick: () => { this.scene.fit(); this.kick(); } }, "Fit")));
    this.el = h("div", {}, h("div", { className: "bar" }, this.pause, h("label", {}, "Speed ", this.speed, " ", this.speedText),
      h("label", {}, this.solo, " Only the selected one"), this.health.el, new KeepBox().el, this.reset, this.note),
      h("div", { className: "map" }, this.stage, this.list), this.none, this.detail, this.falls.detail,
      h("details", {}, h("summary", {}, "Connections as a list"), this.roads));
    document.title = "Map – bacon monitor";

    this.setPaused(this.paused);
    this.setSpeed();
    this.pointer();
    this.size = new ResizeObserver(() => { this.scene.resize(this.canvas.clientWidth, this.canvas.clientHeight, devicePixelRatio); this.frame(); });
    this.size.observe(this.canvas);
    this.scheme = matchMedia("(prefers-color-scheme: dark)");
    this.redraw = () => this.kick();
    this.scheme.addEventListener("change", this.redraw);
    this.loader = new Loader(() => `map?since=${this.version}&health=${healthQuery()}`, (v, err) => this.show(v, err));
    this.traces = new Loader(() => "traces?limit=60&health=" + healthQuery(), (v, err) => { if (!err) { this.latest = v.Traces; this.only = v.Left.Count > 0; this.health.show(v.Left); this.showList(); } });
    if (id) this.select(id, true);
  }

  update(v) {
    this.loader.update(v.Traces + v.Containers.map(c => c.ID + c.State + c.Ports.length).join());
    this.traces.update(v.Traces);
    this.falls.update(v.Traces + ":" + v.Files); // what was kept of requests may come later
  }

  close() {
    this.closed = true;
    cancelAnimationFrame(this.next);
    clearTimeout(this.timer);
    this.size.disconnect();
    this.scheme.removeEventListener("change", this.redraw);
    this.loader.close();
    this.traces.close();
    this.falls.close();
  }

  show(v, err) {
    if (err) return this.say("Cannot load the map: " + err.message);
    this.failed = false;
    this.version = v.Version;
    const key = JSON.stringify([v.Nodes, v.Roads]);
    if (key !== this.key) {
      this.key = key;
      this.data = v;
      this.arrange();
      const names = new Map(v.Nodes.map(n => [n.Key, n.Name]));
      this.roads.replaceChildren(...v.Roads.map(r => h("li", {}, `${names.get(r.From)} → ${names.get(r.To)}`, !r.Seen && h("span", { className: "muted" }, " (declared, not seen yet)"))));
    }
    this.stage.parentElement.hidden = !v.Nodes.length;
    this.none.hidden = !!v.Nodes.length;
    if (!v.Nodes.length) this.none.replaceChildren(h("p", { className: "empty" }, "No containers are running."));
    this.missed += v.More;
    this.leave(v.Left || []);
    for (const m of v.Moves) this.arrive(m);
    this.say();
    this.kick();
  }

  arrange(still) {
    const plan = layout(this.data.Nodes, this.data.Roads, this.plan?.at, this.moved);
    this.plan = plan;
    this.scene.set(this.data.Nodes, plan, still || this.paused && !this.plays.length);
  }

  moveBack() {
    this.moved = {};
    stored("bacon-map-places", this.moved);
    this.reset.hidden = true;
    this.arrange();
    this.kick();
  }

  // leave takes away requests that were seen and turned out to be health checks.
  leave(ids) {
    if (this.left.size > 5000) this.left.clear();
    for (const id of ids) { this.left.add(id); this.waiting.delete(id); }
    this.plays = this.plays.filter(p => !p.early || p.id === this.selected || !this.left.has(p.id));
  }

  // arrive takes the moves of a trace that is new or got more spans.
  arrive(m) {
    const p = this.plays.find(p => p.id === m.ID);
    if (p?.early && m.Missing && !m.Late) return this.wait(m);
    if (p) return this.grow(p, m);
    const k = this.known.get(m.ID);
    if (!k && !m.New && !this.waiting.has(m.ID)) return; // it is counted already, or older than this page
    if (k && k.hops >= m.Hops.length) return;
    if (this.known.size > 5000) this.known.clear();
    if (m.Missing && !k && !m.Late) return this.wait(m);
    this.waiting.delete(m.ID);
    this.known.set(m.ID, { hops: m.Hops.length });
    if (this.paused || this.plays.length >= SHOWN) { if (!k) this.missed++; return; }
    this.start(m);
  }

  // wait keeps the moves of a trace until its other spans are there.
  wait(m) {
    const w = this.waiting.get(m.ID);
    if (w) { w.m = m; return; }
    this.waiting.set(m.ID, { m, until: performance.now() + PATIENCE });
    clearTimeout(this.timer);
    this.timer = setTimeout(() => this.giveUp(), PATIENCE);
  }

  // seen takes requests that have just arrived somewhere. They are on the map
  // at once, and wait where they are for their spans.
  seen(list) {
    if (this.paused) return;
    for (const s of list) {
      let p = this.plays.find(p => p.id === s.Trace);
      if (p && !p.early || !p && (this.known.has(s.Trace) || this.left.has(s.Trace) || this.plays.length >= SHOWN)) continue;
      const all = [...(p?.early || []), s].sort((a, b) => a.At - b.At), m = glimpse(s.Trace, all);
      if (p) Object.assign(p, { m, w: warp(m, this.slow) }); else p = this.start(m);
      p.early = all;
      p.until = performance.now() + LOST;
    }
  }

  giveUp() {
    const now = performance.now();
    for (const [id, w] of this.waiting) if (w.until <= now + 50) { this.waiting.delete(id); this.arrive({ ...w.m, Late: true, New: true }); }
    if (this.waiting.size && !this.closed) this.timer = setTimeout(() => this.giveUp(), 500);
    this.kick();
  }

  // grow goes on with more spans at the same moment of the request.
  grow(p, m) {
    const t = p.w.time(p.s) + p.m.Start - m.Start;
    this.waiting.delete(m.ID);
    if (p.early) {
      p.early = null;
      if (p.id === this.selected) setText(this.title, m.Name || "(no name)");
    }
    this.known.set(m.ID, { hops: m.Hops.length });
    if (m.Spans === p.m.Spans) return;
    p.m = m;
    p.w = warp(m, this.slow);
    p.s = p.w.screen(Math.max(0, t));
  }

  start(m, forced) {
    const used = new Set(this.plays.map(p => p.color)), free = COLORS.filter(c => !used.has(c)), from = free.length ? free : COLORS;
    const old = this.colors?.get(m.ID), color = m.Untraced ? UNTRACED : old && !used.has(old) ? old : from[Math.floor(Math.random() * from.length)];
    if (forced && this.plays.length >= SHOWN) this.plays.splice(this.plays.findIndex(p => p.id !== this.selected), 1);
    const p = { id: m.ID, no: this.no++, m, color, rgb: rgb(color), w: warp(m, this.slow), s: 0 };
    this.plays.push(p);
    (this.colors ||= new Map()).set(m.ID, color);
    this.showList();
    this.kick();
    return p;
  }

  setPaused(v) {
    this.paused = v;
    setText(this.pause, v ? "Go on" : "Pause");
    this.kick();
  }

  setSpeed() {
    this.slow = 10 ** +this.speed.value;
    stored("bacon-map-speed", +this.speed.value);
    const n = this.slow;
    setText(this.speedText, n < 1.05 ? "real time" : "1/" + (n < 10 ? n.toFixed(1) : Math.round(n)));
    for (const p of this.plays) {
      const t = p.w.time(p.s);
      p.w = warp(p.m, n);
      p.s = p.early ? p.w.arrived : p.w.screen(t);
    }
    this.kick();
  }

  // select shows the spans of a trace, and plays it unless it is on the map.
  async select(id, play) {
    this.selected = id;
    this.detail.hidden = !id;
    this.stage.parentElement.classList.toggle("low", !!id); // leaves room for the spans
    const early = this.plays.some(p => p.id === id && p.early);
    this.falls.open(id, early);
    this.showList();
    this.kick();
    if (!id) return;
    this.full.href = "#/traces/" + id;
    const t = this.latest?.find(t => t.ID === id);
    setText(this.title, t ? t.Name || "(no name)" : early ? "A request under way" : "");
    if (play && !this.plays.some(p => p.id === id)) await this.replay();
  }

  async replay() {
    const id = this.selected;
    if (this.plays.some(p => p.id === id && p.early)) return;
    let m;
    try { m = await get(`traces/${id}/moves`); } catch (e) { return this.say("This trace is no longer kept by bacon serve."); }
    if (this.selected !== id || this.closed) return;
    this.plays = this.plays.filter(p => p.id !== id);
    setText(this.title, m.Name || "(no name)");
    this.known.set(id, { hops: m.Hops.length });
    return this.start(m, true);
  }

  // jump shows the selected request at a moment, in ms of the trace.
  async jump(t) {
    this.setPaused(true);
    const p = this.plays.find(p => p.id === this.selected) || await this.replay();
    if (!p || p.early) return;
    p.s = Math.min(p.w.total, p.w.screen(Math.max(0, Math.min(p.m.Ms, t))));
    this.kick();
  }

  say(problem) {
    if (problem) this.failed = true;
    else if (this.failed) return;
    setText(this.note, problem || (this.missed ? `${count(this.missed, "request")} not shown` : ""));
  }

  showList() {
    if (!this.latest) return;
    const focus = document.activeElement?.dataset?.trace;
    const rows = this.latest.map(t => {
      const dot = h("span", { className: "map-dot" }), play = this.plays.find(p => p.id === t.ID);
      const b = h("button", { ariaPressed: String(t.ID === this.selected), onclick: () => this.select(t.ID, true) }, dot,
        h("span", { className: "map-name" }, (t.Errors > 0 || t.Failed) && h("span", { className: "state bad", title: "With errors" }, "✕"), t.Name || "(no name)", h("small", {}, clock(t.Start), " · ", t.Services.join(", "), t.Untraced && " · without a trace")),
        h("span", { className: "num" }, span(t.Ms)));
      b.dataset.trace = t.ID;
      if (play) dot.style.background = play.color;
      return b;
    });
    this.list.replaceChildren(h("h2", {}, "Latest traces"), ...(rows.length ? rows : [this.only ? h("p", { className: "empty" }, "Only health checks. They are left out.") : help()]));
    if (focus) this.list.querySelector(`[data-trace="${CSS.escape(focus)}"]`)?.focus();
  }

  pointer() {
    const c = this.canvas, spot = e => { const b = c.getBoundingClientRect(); return [e.clientX - b.left, e.clientY - b.top]; };
    let drag = null;
    c.onpointerdown = e => {
      const p = spot(e), hit = this.scene.hit(...p);
      drag = { p, hit, far: 0 };
      c.setPointerCapture(e.pointerId);
    };
    c.onpointermove = e => {
      const p = spot(e);
      if (!drag) { const hit = this.scene.hit(...p); c.style.cursor = hit.play ? "pointer" : "grab"; return; }
      const dx = p[0] - drag.p[0], dy = p[1] - drag.p[1];
      drag.p = p;
      drag.far += Math.abs(dx) + Math.abs(dy);
      if (drag.far < 5) return;
      const k = drag.hit.node;
      if (k) { // a building moves
        const g = this.scene.ground(...p), i = this.plan.at.get(k).island, half = v => Math.round(v * 2) / 2;
        this.moved[k] = [half(g.x - i.x), half(g.y - i.y)];
        drag.node = true;
        // The island stays where it is until the building is put down.
        this.plan.at.set(k, { x: this.moved[k][0] + i.x, y: this.moved[k][1] + i.y, island: i });
        this.scene.set(this.data.Nodes, this.plan, true);
      } else this.scene.pan(dx, dy);
      this.kick();
    };
    c.onpointerup = c.onpointercancel = e => {
      if (drag?.node) { stored("bacon-map-places", this.moved); this.reset.hidden = false; this.arrange(); this.kick(); }
      else if (drag && drag.far < 5 && e.type === "pointerup") {
        if (drag.hit.play) this.select(drag.hit.play.id);
        else { const n = this.scene.nodes.get(drag.hit.node); if (n?.IDs) go(`#/c/${n.IDs[0].slice(0, 12)}/logs`); }
      }
      drag = null;
    };
    c.addEventListener("wheel", e => { e.preventDefault(); this.scene.zoom(Math.exp(-e.deltaY / 600), ...spot(e)); this.kick(); }, { passive: false });
  }

  // kick draws again; it goes on by itself as long as something moves.
  kick() {
    if (this.next || this.closed) return;
    this.last = performance.now();
    this.next = requestAnimationFrame(now => this.tick(now));
  }

  tick(now) {
    this.next = 0;
    const dt = Math.max(0, Math.min(100, now - this.last));
    const n = this.plays.length;
    if (!this.paused) {
      for (const p of this.plays) p.s = p.early ? Math.min(p.s + dt, p.w.arrived) : p.s + dt;
      this.plays = this.plays.filter(p => p.early ? now < p.until : p.s < p.w.total + STAY);
    }
    const gliding = this.scene.move(dt);
    this.frame(now);
    if (n !== this.plays.length) this.showList();
    if (gliding || this.plays.length && !this.paused) { this.kick(); this.last = now; }
  }

  frame(now = 0) {
    const packets = [], stays = [];
    for (const p of this.plays) {
      if (this.solo.checked && this.selected && p.id !== this.selected) continue;
      for (const w of p.w.ways) if (w.from <= p.s && p.s < w.to && !w.h.Orphan) {
        packets.push({ play: p, road: [w.h.From, w.h.To], back: w.back, f: (p.s - w.from) / (w.to - w.from), error: w.back && p.m.Visits[w.i].Error });
      }
      for (const t of p.w.train) if (t.from <= p.s && p.s < t.to && !t.w.h.Orphan) {
        packets.push({ play: p, road: [t.w.h.From, t.w.h.To], back: t.w.back, f: (p.s - t.from) / (t.to - t.from), data: true });
      }
      for (const s of p.w.spots) if (s.from <= p.s && p.s < s.to) {
        stays.push({ play: p, node: s.v.Node, waits: s.waits.some(([a, b]) => a <= p.s && p.s < b), error: s.v.Error, name: s.v.Name });
      }
    }
    if (this.scene.lines) this.scene.draw(packets, stays, { selected: this.selected, jump: this.paused ? null : now });
    const p = this.plays.find(p => p.id === this.selected && !p.early);
    this.seek.disabled = !p;
    this.falls.head(p ? p.w.time(Math.min(p.s, p.w.total)) : null);
    if (p) {
      const t = p.w.time(Math.min(p.s, p.w.total));
      this.seek.max = p.m.Ms;
      this.seek.value = t;
      setText(this.at, "at " + span(t));
    } else setText(this.at, "");
  }
}
