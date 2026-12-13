import { h, clock } from "./util.js";

const NS = "http://www.w3.org/2000/svg";

function s(tag, attrs, text) {
  const el = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
  if (text !== undefined) el.textContent = text;
  return el;
}

const GAP = 15000; // a longer time without points is a break in the line
const MAX = 600; // points drawn

// thin reduces points to one per interval with the highest value of each
// series, and returns the interval in ms (0: nothing was left out).
export function thin(points, keys, from, to) {
  if (points.length <= MAX) return [points, 0];
  const step = Math.max(1000, Math.ceil((to - from) / MAX / 1000) * 1000);
  const out = [];
  let slot = -1;
  for (const p of points) {
    const n = Math.floor(p.t / step);
    if (n !== slot) {
      slot = n;
      out.push({ ...p });
      continue;
    }
    const o = out[out.length - 1];
    o.t = p.t;
    for (const k of keys) o[k] = Math.max(o[k], p[k]);
  }
  return [out, step];
}

// niceStep returns a round distance for at most n ticks up to max.
function niceStep(max, n, base) {
  const unit = Math.pow(base, Math.floor(Math.log(max / n) / Math.log(base) + 1e-9));
  const steps = base === 1024 ? [1, 2, 5, 10, 20, 50, 100, 200, 500, 1024] : [1, 2, 5, 10];
  return unit * steps.find(x => x * unit * n >= max * 0.999);
}

const timeSteps = [10, 30, 60, 120, 300, 600, 900, 1800].map(x => x * 1000);

// Chart draws one or two measures of the same unit over time.
//   series: [{key, name, cls}], format: value -> text, base: 10 or 1024,
//   floor: the least maximum of the axis, onhover: called with a time or null
export class Chart {
  constructor({ title, note, series, format, base, floor, onhover }) {
    Object.assign(this, { series, format, base, floor });
    this.points = [];
    this.at = null;
    this.legend = h("div", { className: "legend" }, series.map(x => {
      x.now = h("strong", {}, "–");
      return h("span", {}, h("i", { className: "key " + x.cls }), series.length > 1 ? x.name + " " : "", x.now);
    }));
    this.note = h("span", { className: "muted" }, note || "");
    this.svg = s("svg", { role: "img", tabindex: "0", "aria-label": title + " over time" });
    this.tip = h("div", { className: "tip", hidden: true });
    this.plot = h("div", { className: "plot" }, this.svg, this.tip);
    this.el = h("section", { className: "card chart" },
      h("div", { className: "chart-head" }, h("h3", {}, title), this.note, this.legend), this.plot);
    this.plot.addEventListener("pointermove", e => onhover(this.timeAt(e.clientX - this.plot.getBoundingClientRect().left)));
    this.plot.addEventListener("pointerleave", () => onhover(null));
    this.svg.addEventListener("blur", () => onhover(null));
    this.svg.addEventListener("keydown", e => {
      const d = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
      if (!d || !this.points.length) return;
      e.preventDefault();
      const i = this.at === null ? this.points.length - 1 : this.nearest(this.at) + d;
      onhover(this.points[Math.max(0, Math.min(this.points.length - 1, i))].t);
    });
    new ResizeObserver(() => this.draw()).observe(this.plot);
  }

  timeAt(x) {
    return this.from + (x - this.left) / (this.width - this.left - this.right) * (this.to - this.from);
  }

  nearest(t) {
    let best = 0;
    this.points.forEach((p, i) => { if (Math.abs(p.t - t) < Math.abs(this.points[best].t - t)) best = i; });
    return best;
  }

  update(points, from, to) {
    Object.assign(this, { points, from, to });
    this.draw();
  }

  draw() {
    const W = this.width = this.plot.clientWidth, H = 150;
    if (!W || !this.to) return;
    const L = this.left = 72, R = this.right = 10, T = 8, B = 20;
    const { points: ps, from, to, svg } = this;
    const max = Math.max(this.floor, ...ps.flatMap(p => this.series.map(x => p[x.key])));
    const step = niceStep(max, 3, this.base);
    const top = Math.ceil(max / step - 1e-9) * step;
    const x = t => L + (t - from) / (to - from) * (W - L - R);
    const y = v => H - B - v / top * (H - B - T);
    svg.setAttribute("width", W);
    svg.setAttribute("height", H);
    svg.replaceChildren();
    for (let v = 0; v <= top * 1.001; v += step) {
      svg.append(s("line", { x1: L, x2: W - R, y1: y(v), y2: y(v), class: v ? "grid" : "axis" }));
      svg.append(s("text", { x: L - 8, y: y(v) + 4, "text-anchor": "end" }, this.format(v)));
    }
    const ts = timeSteps.find(d => (to - from) / d <= W / 90) || timeSteps.at(-1);
    for (let t = Math.ceil(from / ts) * ts; t <= to; t += ts) {
      if (x(t) < L + 14 || x(t) > W - R - 14) continue;
      svg.append(s("text", { x: x(t), y: H - 5, "text-anchor": "middle" }, clock(t).slice(0, ts % 60000 ? 8 : 5)));
    }
    const runs = [];
    ps.forEach((p, i) => {
      if (!i || p.t - ps[i - 1].t > GAP) runs.push([]);
      runs.at(-1).push(p);
    });
    for (const se of this.series) {
      for (const r of runs) {
        if (r.length === 1) {
          svg.append(s("circle", { cx: x(r[0].t), cy: y(r[0][se.key]), r: 4, class: "dot " + se.cls }));
          continue;
        }
        const d = r.map((p, i) => (i ? "L" : "M") + x(p.t).toFixed(1) + " " + y(p[se.key]).toFixed(1)).join("");
        if (this.series.length === 1) {
          svg.append(s("path", { d: d + `L${x(r.at(-1).t).toFixed(1)} ${y(0)}L${x(r[0].t).toFixed(1)} ${y(0)}Z`, class: "area " + se.cls }));
        }
        svg.append(s("path", { d, class: "line " + se.cls }));
      }
    }
    if (!ps.length) svg.append(s("text", { x: (L + W - R) / 2, y: H / 2, "text-anchor": "middle" }, "No measurements in this time"));
    this.cursor = s("g", {});
    svg.append(this.cursor);
    this.geometry = { x, y, top: T, bottom: H - B };
    this.hover(this.at);
  }

  // hover shows the values at the point nearest to t.
  hover(t) {
    this.at = t;
    if (!this.cursor) return;
    this.cursor.replaceChildren();
    const p = t !== null && this.points.length ? this.points[this.nearest(t)] : null;
    this.tip.hidden = !p;
    if (!p) return;
    const { x, y, top, bottom } = this.geometry, px = x(p.t);
    this.cursor.append(s("line", { x1: px, x2: px, y1: top, y2: bottom, class: "cross" }));
    for (const se of this.series) this.cursor.append(s("circle", { cx: px, cy: y(p[se.key]), r: 4, class: "dot " + se.cls }));
    this.tip.replaceChildren(h("div", {}, clock(p.t)), ...this.series.map(se =>
      h("div", {}, h("i", { className: "key " + se.cls }), h("strong", {}, this.format(p[se.key])), this.series.length > 1 ? " " + se.name : "")));
    const w = this.tip.offsetWidth;
    this.tip.style.left = (px + 12 + w > this.width ? px - 12 - w : px + 12) + "px";
  }
}

export function newSpark() {
  const svg = s("svg", { width: 72, height: 20, class: "spark", "aria-hidden": "true" });
  svg.append(s("path", { d: "" }));
  return svg;
}

// spark draws a small line without axes into the result of newSpark.
export function spark(svg, points, key, from, to, floor) {
  const max = Math.max(floor, ...points.map(p => p[key]));
  let d = "", last = -Infinity;
  for (const p of points) {
    d += (p.t - last > GAP ? "M" : "L") + ((p.t - from) / (to - from) * 72).toFixed(1) + " " + (19 - p[key] / max * 18).toFixed(1);
    last = p.t;
  }
  svg.firstChild.setAttribute("d", d);
}
