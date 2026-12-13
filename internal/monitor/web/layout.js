// Where the places of the map stand. Nothing here touches the page.

const DX = 4.4, DY = 3.6; // between layers, and between places of a layer
const MARGIN = 1.7; // of an island around its buildings
const outer = key => key.startsWith("outside:") || key.startsWith("x:");
const caller = key => key.startsWith("outside:");

// layout places the nodes: each project is an island on which calls go from
// the near left to the far right. before has the places of the last time, so
// that little moves when a road is added; moved has those chosen by the user,
// relative to the island.
export function layout(nodes, roads, before = new Map(), moved = {}) {
  const at = new Map(), islands = [], out = [];
  const projects = [...new Set(nodes.map(n => n.Project))], home = new Map(nodes.map(n => [n.Key, n.Project]));
  roads = roads.filter(r => home.has(r.From) && home.has(r.To));
  const has = new Set(roads.filter(r => r.Seen).map(r => r.From + "\n" + r.To));
  // What consumes from a queue needs it, but the calls go the other way.
  roads = roads.filter(r => r.Seen || !has.has(r.To + "\n" + r.From));
  for (const project of projects) {
    const keys = nodes.filter(n => n.Project === project).map(n => n.Key);
    const own = roads.filter(r => home.get(r.From) === project && home.get(r.To) === project);
    const one = island(keys, own, before, moved);
    islands.push({ project, ...one });
  }
  place(islands);
  for (const i of islands) {
    for (const [k, p] of i.at) at.set(k, { x: p.x + i.x, y: p.y + i.y, island: i });
    out.push(...i.roads);
  }
  for (const r of roads) if (home.get(r.From) !== home.get(r.To)) out.push({ from: r.From, to: r.To, seen: r.Seen, path: [r.From, r.To] });
  return { at, roads: out, islands };
}

function island(keys, roads, before, moved) {
  const linked = new Set(roads.flatMap(r => [r.From, r.To])), single = keys.filter(k => !linked.has(k));
  const names = keys.filter(k => linked.has(k)), edges = roads.map(r => [r.From, r.To]);
  // An edge that closes a circle does not count for the layers.
  const next = new Map(names.map(n => [n, []])), state = new Map(), dag = [];
  for (const [a, b] of edges) next.get(a).push(b);
  for (const root of names) {
    if (state.has(root)) continue;
    const stack = [[root, 0]];
    state.set(root, 1);
    while (stack.length) {
      const top = stack.at(-1), n = top[0], m = next.get(n)[top[1]++];
      if (m === undefined) { state.set(n, 2); stack.pop(); continue; }
      if (state.get(m) === 1) continue;
      dag.push([n, m]);
      if (!state.has(m)) { state.set(m, 1); stack.push([m, 0]); }
    }
  }
  // Callers from outside stand before the island, other outsiders behind it.
  const first = names.some(caller) ? 1 : 0, layer = new Map(names.map(n => [n, caller(n) ? 0 : first]));
  for (let again = true; again;) {
    again = false;
    for (const [a, b] of dag) if (layer.get(b) <= layer.get(a)) { layer.set(b, layer.get(a) + 1); again = true; }
  }
  const inside = names.filter(n => !outer(n)), far = Math.max(first, ...inside.map(n => layer.get(n))) + 1;
  for (const n of names) if (outer(n) && !caller(n)) layer.set(n, far);

  // A road over several layers gets a place in each, so that it does not run
  // through a building.
  const layers = [], put = (l, n) => (layers[l] ||= []).push(n), links = new Map(), paths = [];
  const link = (a, b) => { for (const [x, y] of [[a, b], [b, a]]) links.has(x) ? links.get(x).push(y) : links.set(x, [y]); };
  for (const n of names) put(layer.get(n), n);
  edges.forEach(([a, b]) => {
    const la = layer.get(a), lb = layer.get(b), step = lb >= la ? 1 : -1, path = [a];
    if (la !== lb) for (let l = la + step; l !== lb; l += step) { const d = `~${a}\n${b}\n${l}`; put(l, d); path.push(d); }
    path.push(b);
    for (let k = 1; k < path.length; k++) link(path[k - 1], path[k]);
    paths.push(path);
  });
  for (let l = 0; l < layers.length; l++) layers[l] ||= [];
  const pos = new Map(), number = l => l.forEach((n, i) => pos.set(n, i - (l.length - 1) / 2));
  const old = n => before.get(n)?.y ?? Infinity;
  for (const l of layers) { l.sort((a, b) => old(a) === old(b) ? 0 : old(a) - old(b)); number(l); }
  for (let round = 0; round < 12; round++) {
    for (const l of round % 2 ? layers : [...layers].reverse()) {
      const want = new Map(l.map(n => { const v = (links.get(n) || []).map(m => pos.get(m)); return [n, v.length ? v.reduce((a, b) => a + b) / v.length : pos.get(n)]; }));
      l.sort((a, b) => want.get(a) - want.get(b));
      number(l);
    }
  }
  const at = new Map();
  layers.forEach((l, x) => l.forEach(n => at.set(n, { x: x * DX, y: pos.get(n) * DY })));
  // Places without any road stand in rows beside the others.
  const bottom = Math.max(-DY, ...[...at.values()].map(p => p.y)), cols = Math.max(far - first, Math.ceil(Math.sqrt(single.length)));
  single.forEach((n, i) => at.set(n, { x: (first + i % cols) * DX, y: bottom + (1 + Math.floor(i / cols)) * DY }));
  for (const n of keys) if (moved[n]) at.set(n, { x: moved[n][0], y: moved[n][1] });

  const all = keys.map(k => at.get(k)), land = keys.filter(k => !outer(k)).map(k => at.get(k));
  const box = ps => ps.length && { x0: Math.min(...ps.map(p => p.x)) - MARGIN, x1: Math.max(...ps.map(p => p.x)) + MARGIN, y0: Math.min(...ps.map(p => p.y)) - MARGIN, y1: Math.max(...ps.map(p => p.y)) + MARGIN };
  return { at, land: box(land), all: box(all), roads: roads.map((r, i) => ({ from: r.From, to: r.To, seen: r.Seen, path: paths[i] })) };
}

// place puts the islands beside each other as seen on the screen, where a step
// in x goes down to the right and one in y down to the left.
function place(islands) {
  const size = i => { const b = i.all; return { l: b.x0 - b.y1, r: b.x1 - b.y0, t: b.x0 + b.y0, b: b.x1 + b.y1 }; };
  const area = islands.reduce((n, i) => { const s = size(i); return n + (s.r - s.l) * (s.b - s.t); }, 0);
  const wide = Math.max(Math.sqrt(area * 1.1), ...islands.map(i => { const s = size(i); return s.r - s.l; }));
  let u = 0, v = 0, row = 0;
  for (const i of islands) {
    const s = size(i), w = s.r - s.l, h = s.b - s.t;
    if (u > 0 && u + w > wide * 1.01) { u = 0; v += row + 2; row = 0; }
    const du = u - s.l, dv = v - s.t;
    i.x = (du + dv) / 2;
    i.y = (dv - du) / 2;
    u += w + 2;
    row = Math.max(row, h);
  }
}

// line returns the corners of a road and how far each is from its start.
export function line(points) {
  const out = [points[0]];
  for (let i = 1; i < points.length; i++) {
    const a = points[i - 1], b = points[i], mid = (a.x + b.x) / 2 + Math.max(-.6, Math.min(.6, (a.y - b.y) * .06));
    if (Math.abs(a.x - b.x) < .01) {
      // In the same layer it goes around in front of what is in between.
      if (Math.abs(a.y - b.y) > DY * 1.5) out.push({ x: a.x + DX / 2, y: a.y }, { x: a.x + DX / 2, y: b.y });
    } else if (Math.abs(a.y - b.y) > .01) out.push({ x: mid, y: a.y }, { x: mid, y: b.y });
    out.push(b);
  }
  let len = 0;
  const lens = out.map((q, i) => i ? len += Math.abs(q.x - out[i - 1].x) + Math.abs(q.y - out[i - 1].y) : 0);
  return { points: out, lens, len };
}

// along returns the point at a part of a line, from 0 to 1.
export function along({ points, lens, len }, f) {
  const d = Math.max(0, Math.min(1, f)) * len;
  let i = 1;
  while (i < lens.length - 1 && lens[i] < d) i++;
  const k = (d - lens[i - 1]) / (lens[i] - lens[i - 1] || 1), a = points[i - 1], b = points[i];
  return { x: a.x + (b.x - a.x) * k, y: a.y + (b.y - a.y) * k };
}
