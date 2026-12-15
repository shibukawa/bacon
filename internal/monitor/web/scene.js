// The drawing of the map: an isometric view on a canvas. It only draws what it
// is given; what moves and when is decided in map.js.
import { line, along } from "./layout.js";

const TW = 46, TH = 23; // of a unit on the screen
const dark = matchMedia("(prefers-color-scheme: dark)");
const theme = () => dark.matches
  ? { page: "#0b0b0b", land: "#1d2b25", side: "#12201a", grid: "#26372f", road: "#3f464e", text: "#efefef", text2: "#a8a8a8", pill: "rgba(25,25,25,.88)" }
  : { page: "#f9f9f9", land: "#dfeedd", side: "#bcd3ba", grid: "#d0e3ce", road: "#a9b1ba", text: "#191919", text2: "#555", pill: "rgba(255,255,255,.9)" };

const looks = {
  app: { color: "#5f7fa8", top: 44 }, gate: { color: "#8a7bb0", top: 43 }, db: { color: "#4f9a94", top: 46 }, cache: { color: "#c08552", top: 19 },
  queue: { color: "#9a8a55", top: 12 }, caller: { color: "#6d7681", top: 39 }, cloud: { color: "#9fb4c8", top: 40 },
};

const iso = (x, y, z = 0) => [(x - y) * TW, (x + y) * TH - z];
const rgb = hex => { const n = parseInt(hex.slice(1), 16); return [n >> 16, n >> 8 & 255, n & 255]; };
const shade = (color, f) => `rgb(${color.map(c => Math.round(f > 1 ? c + (255 - c) * (f - 1) : c * f)).join()})`;

export class Scene {
  constructor(canvas) {
    this.canvas = canvas;
    this.g = canvas.getContext("2d");
    this.view = { x: 0, y: 0, k: 1 };
    this.at = new Map(); // places now; this.goal has those to move to
    this.goal = new Map();
    this.nodes = new Map();
    this.roads = [];
    this.islands = [];
    this.hits = [];
    this.fitted = true; // until the user moves the map
  }

  resize(w, h, ratio) {
    this.w = w; this.h = h; this.ratio = ratio;
    this.canvas.width = Math.round(w * ratio);
    this.canvas.height = Math.round(h * ratio);
    if (this.fitted) this.fit();
  }

  // set shows another layout. Places that were there before glide.
  set(nodes, plan, still) {
    this.nodes = new Map(nodes.map(n => [n.Key, n]));
    this.roads = plan.roads;
    this.islands = plan.islands;
    this.goal = plan.at;
    this.from = new Map();
    for (const [k, p] of this.goal) this.from.set(k, still || !this.at.has(k) ? p : this.at.get(k));
    this.glide = still || !this.at.size ? 1 : 0;
    this.move(0);
    if (this.fitted) this.fit();
  }

  // move lets places glide for ms and reports whether they are under way.
  move(ms) {
    if (this.glide === undefined) return false;
    this.glide = Math.min(1, this.glide + ms / 500);
    const f = this.glide * this.glide * (3 - 2 * this.glide);
    this.at = new Map([...this.goal].map(([k, p]) => { const a = this.from.get(k); return [k, { x: a.x + (p.x - a.x) * f, y: a.y + (p.y - a.y) * f }]; }));
    this.lines = new Map(this.roads.map(r => [r.from + "\n" + r.to, line(r.path.map(n => this.at.get(n)))]));
    if (this.glide < 1) return true;
    this.glide = undefined;
    return true;
  }

  road(from, to) {
    const k = from + "\n" + to;
    if (!this.lines.has(k) && this.at.has(from) && this.at.has(to)) this.lines.set(k, line([this.at.get(from), this.at.get(to)]));
    return this.lines.get(k);
  }

  fit() {
    const ps = [...this.goal].filter(([k]) => this.nodes.has(k)).map(([, p]) => p);
    if (!ps.length || !this.w) return;
    const pts = ps.flatMap(p => [[-1.4, -1.4, 70], [1.4, 1.4, -40], [-1.7, 1.7, 0], [1.7, -1.7, 0]].map(([i, j, z]) => iso(p.x + i, p.y + j, z)));
    const xs = pts.map(p => p[0]), ys = pts.map(p => p[1]), x0 = Math.min(...xs), y0 = Math.min(...ys), w = Math.max(...xs) - x0, h = Math.max(...ys) - y0;
    const k = Math.min(this.w / (w + 50), this.h / (h + 50), 1.6);
    this.view = { k, x: this.w / 2 - (x0 + w / 2) * k, y: this.h / 2 - (y0 + h / 2) * k };
    this.fitted = true;
  }

  pan(dx, dy) { this.view.x += dx; this.view.y += dy; this.fitted = false; }
  zoom(f, x = this.w / 2, y = this.h / 2) {
    const v = this.view;
    f = Math.max(.1, Math.min(4, v.k * f)) / v.k;
    this.view = { k: v.k * f, x: x - (x - v.x) * f, y: y - (y - v.y) * f };
    this.fitted = false;
  }

  // ground is the place under a point of the canvas.
  ground(px, py) {
    const a = (px - this.view.x) / this.view.k / TW, b = (py - this.view.y) / this.view.k / TH;
    return { x: (a + b) / 2, y: (b - a) / 2 };
  }

  // hit returns the request or else the building at a point.
  hit(px, py) {
    const x = (px - this.view.x) / this.view.k, y = (py - this.view.y) / this.view.k;
    let best = null, near = 20;
    for (const h of this.hits) { const d = Math.hypot(h.x - x, h.y - y); if (d < near) { near = d; best = h.play; } }
    if (best) return { play: best };
    const under = [...this.nodes.keys()].filter(k => { const p = this.at.get(k), [a, b] = iso(p.x, p.y); return Math.abs(x - a) < 46 && y > b - 56 && y < b + 34; });
    return { node: under.sort((a, b) => this.at.get(b).x + this.at.get(b).y - this.at.get(a).x - this.at.get(a).y)[0] };
  }

  poly(pts, fill) { const g = this.g; g.beginPath(); pts.forEach(([x, y], i) => i ? g.lineTo(x, y) : g.moveTo(x, y)); g.closePath(); g.fillStyle = fill; g.fill(); }
  box(x, y, z, w, d, h, color) { // centred on x, y
    const [a, b, c, e] = [[-w, -d], [w, -d], [w, d], [-w, d]].map(([i, j]) => [x + i / 2, y + j / 2]);
    this.poly([iso(...e, z), iso(...c, z), iso(...c, z + h), iso(...e, z + h)], shade(color, .82));
    this.poly([iso(...b, z), iso(...c, z), iso(...c, z + h), iso(...b, z + h)], shade(color, .64));
    this.poly([iso(...a, z + h), iso(...b, z + h), iso(...c, z + h), iso(...e, z + h)], shade(color, 1.18));
  }
  drum(x, y, z, r, h, color) {
    const g = this.g, [cx, cy] = iso(x, y, z), rx = r * TW * 1.41, ry = r * TH * 1.41;
    g.fillStyle = shade(color, .74); g.beginPath(); g.ellipse(cx, cy, rx, ry, 0, 0, Math.PI); g.lineTo(cx - rx, cy - h); g.ellipse(cx, cy - h, rx, ry, 0, Math.PI, 0, true); g.lineTo(cx + rx, cy); g.fill();
    g.fillStyle = shade(color, 1.2); g.beginPath(); g.ellipse(cx, cy - h, rx, ry, 0, 0, 7); g.fill();
  }

  building(n, p, busy) {
    const { x, y } = p, c = rgb(looks[n.Shape].color), box = (...a) => this.box(...a);
    if (n.Shape === "db") for (let i = 0; i < 3; i++) this.drum(x, y, i * 16, .52, 13, c);
    else if (n.Shape === "cache") { box(x, y, 0, 1.3, 1.3, 12, c); for (const [i, j] of [[-.3, -.3], [.3, -.3], [-.3, .3], [.3, .3]]) box(x + i, y + j, 12, .36, .36, 7, c.map(v => Math.min(255, v * 1.15))); }
    else if (n.Shape === "queue") { box(x, y, 0, 2, .9, 10, c); for (let i = -2; i < 3; i++) box(x + i * .38, y, 10, .1, .8, 2, [119, 119, 119]); }
    else if (n.Shape === "gate") { box(x, y - .55, 0, .5, .35, 34, c); box(x, y + .55, 0, .5, .35, 34, c); box(x, y, 34, .6, 1.5, 9, c); }
    else if (n.Shape === "caller") { box(x, y, 0, .6, .9, 4, c); box(x, y, 4, .2, .3, 8, c); box(x, y, 12, .18, 1.5, 27, c); }
    else if (n.Shape === "cloud") {
      const g = this.g, [cx, cy] = iso(x, y, 26);
      g.fillStyle = shade(c, 1.15);
      for (const [i, j, r] of [[-22, 4, 14], [0, -5, 20], [22, 4, 15], [0, 8, 16]]) { g.beginPath(); g.ellipse(cx + i, cy + j, r, r * .75, 0, 0, 7); g.fill(); }
    } else {
      box(x, y, 0, 1.5, 1.5, 44, c);
      for (let f = 0; f < 3; f++) for (let i = 0; i < 3; i++) { // windows light up with the work
        const u = x - .5 + i * .5, v = y + .75, z = 8 + f * 12;
        this.poly([iso(u - .13, v, z), iso(u + .13, v, z), iso(u + .13, v, z + 7), iso(u - .13, v, z + 7)], busy * 3 > f * 3 + i ? "#ffe9a3" : shade(c, .5));
      }
    }
  }

  // draw shows a moment. packets are { play, road, f (part of the way), back,
  // error, data (a small one that is only data) }, stays are { play, node,
  // waits, error, name }.
  draw(packets, stays, { selected, jump }) {
    const g = this.g, c = theme(), r = this.ratio, v = this.view;
    if (!this.w) return;
    g.setTransform(r, 0, 0, r, 0, 0);
    g.fillStyle = c.page; g.fillRect(0, 0, this.w, this.h);
    g.setTransform(r * v.k, 0, 0, r * v.k, r * v.x, r * v.y);
    for (const i of this.islands) this.island(i, c);
    g.lineJoin = g.lineCap = "round";
    for (const rd of this.roads) {
      g.strokeStyle = c.road; g.lineWidth = rd.seen ? 9 : 2; g.setLineDash(rd.seen ? [] : [5, 6]);
      g.beginPath(); this.lines.get(rd.from + "\n" + rd.to).points.forEach((p, i) => i ? g.lineTo(...iso(p.x, p.y)) : g.moveTo(...iso(p.x, p.y))); g.stroke();
    }
    g.setLineDash([]);

    this.hits = [];
    const things = [], at = new Map([...this.nodes.keys()].map(k => [k, []]));
    for (const p of packets) {
      const way = this.road(...p.road);
      if (!way) continue;
      const q = along(way, p.back ? 1 - p.f : p.f);
      things.push({ d: q.x + q.y, f: p.data ? () => this.box(q.x, q.y, 3, .16, .16, 4, p.play.rgb) : () => { this.box(q.x, q.y, 3, .36, .36, p.back ? 6 : 15, p.play.rgb); this.mark(p, q.x, q.y, 11, selected, c); } });
    }
    for (const s of stays) at.get(s.node)?.push(s);
    for (const [k, n] of this.nodes) {
      const p = this.at.get(k), here = at.get(k), shown = here.slice(0, 9), side = Math.ceil(Math.sqrt(shown.length));
      things.push({ d: p.x + p.y + .1, f: () => {
        const off = n.State && n.State !== "running";
        g.globalAlpha = off ? .4 : 1;
        this.building(n, p, here.filter(s => !s.waits).length);
        g.globalAlpha = 1;
        shown.forEach((s, i) => {
          const x = p.x + (i % side - (side - 1) / 2) * .5, y = p.y + (Math.floor(i / side) - (side - 1) / 2) * .5;
          const z = looks[n.Shape].top + 3 + (s.waits || jump === null ? 0 : Math.abs(Math.sin(jump / 160 + s.play.no)) * 6);
          g.globalAlpha = s.waits ? .42 : 1;
          this.box(x, y, z, .38, .38, 15, s.play.rgb);
          g.globalAlpha = 1;
          this.mark(s, x, y, z + 8, selected, c);
        });
      } });
    }
    things.sort((a, b) => a.d - b.d).forEach(t => t.f());
    // Labels keep their size when the map is zoomed.
    g.setTransform(r, 0, 0, r, 0, 0);
    for (const i of this.islands) {
      if (!i.land) continue;
      const [x, y] = iso(i.land.x0 + i.x, i.land.y0 + i.y);
      g.fillStyle = c.text2; g.font = "600 13px system-ui"; g.textAlign = "center";
      g.fillText(i.project || "Other containers", x * v.k + v.x, y * v.k + v.y - 12);
    }
    for (const [k, n] of this.nodes) this.label(n, this.at.get(k), at.get(k), c);
  }

  island(i, c) {
    if (!i.land) return;
    const g = this.g, x0 = i.land.x0 + i.x, x1 = i.land.x1 + i.x, y0 = i.land.y0 + i.y, y1 = i.land.y1 + i.y;
    this.poly([iso(x0, y1), iso(x1, y1), iso(x1, y1, -12), iso(x0, y1, -12)], c.side);
    this.poly([iso(x1, y0), iso(x1, y1), iso(x1, y1, -12), iso(x1, y0, -12)], c.side);
    this.poly([iso(x0, y0), iso(x1, y0), iso(x1, y1), iso(x0, y1)], c.land);
    g.strokeStyle = c.grid; g.lineWidth = 1; g.beginPath();
    for (let x = Math.ceil(x0); x < x1; x++) { g.moveTo(...iso(x, y0)); g.lineTo(...iso(x, y1)); }
    for (let y = Math.ceil(y0); y < y1; y++) { g.moveTo(...iso(x0, y)); g.lineTo(...iso(x1, y)); }
    g.stroke();
  }

  mark(p, x, y, z, selected, c) {
    const g = this.g, [cx, cy] = iso(x, y, z);
    if (p.play.id === selected) { g.strokeStyle = c.text; g.lineWidth = 2; g.beginPath(); g.arc(cx, cy, 17, 0, 7); g.stroke(); }
    if (p.error) { g.fillStyle = "#dc3c3d"; g.beginPath(); g.arc(cx + 9, cy - 13, 7, 0, 7); g.fill(); g.fillStyle = "#fff"; g.font = "bold 10px system-ui"; g.textAlign = "center"; g.fillText("✕", cx + 9, cy - 9.5); }
    this.hits.push({ x: cx, y: cy, play: p.play });
  }

  label(n, p, stays, c) {
    const g = this.g, v = this.view, [mx, my] = iso(p.x + .85, p.y + .85), x = mx * v.k + v.x, y = my * v.k + v.y;
    const work = stays.filter(s => !s.waits).map(s => s.name), off = n.State && n.State !== "running";
    const text = work.length > 1 ? `${work.length} at work` : work[0] || (off ? "not running" : "");
    const cut = s => s.length > 34 ? s.slice(0, 33) + "…" : s;
    g.textAlign = "center"; g.font = "600 13px system-ui";
    const w1 = g.measureText(cut(n.Name)).width;
    g.font = "11px system-ui";
    const w = Math.max(w1, g.measureText(cut(text)).width) + 16;
    g.fillStyle = c.pill; g.beginPath(); g.roundRect(x - w / 2, y, w, text ? 34 : 20, 6); g.fill();
    g.fillStyle = c.text; g.font = "600 13px system-ui"; g.fillText(cut(n.Name), x, y + 14.5);
    g.fillStyle = c.text2; g.font = "11px system-ui"; g.fillText(cut(text), x, y + 28);
  }
}
export { rgb };
