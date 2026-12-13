// The time of a trace and the time on the screen. Nothing here touches the
// page.

const LONGEST = 5000; // ms on the screen without an event
const shortest = slow => Math.min(800, 8 * slow); // ms on the screen for a way

// glimpse makes moves from requests that were seen when they arrived, sorted
// by time. Nothing has ended yet, as far as that is known.
export function glimpse(id, seen) {
  const t0 = seen[0].At, end = seen.at(-1).At - t0 + 1000, Visits = [], Hops = [];
  const visit = (Node, Start) => Visits.push({ Node, Name: "waiting for spans", Start, End: end }) - 1;
  for (const s of seen) {
    const at = s.At - t0;
    let by = Visits.findLastIndex(v => v.Node === s.From);
    if (by < 0 && !s.From.startsWith("outside:")) by = visit(s.From, at);
    const i = visit(s.To, at);
    Hops.push({ By: by, Visit: i, From: s.From, To: s.To, Sent: at, Done: end });
  }
  return { ID: id, Name: "", Start: t0, Ms: end, Spans: 0, Visits, Hops };
}

// warp plans how a trace is played at 1/slow of its speed. A way between two
// places is too short to be seen, so it takes longer than it did; a long time
// without any event takes less. There is one plan for the whole trace, which
// keeps the order of all that happens in it, also at the same moment.
export function warp(m, slow) {
  const min = shortest(slow), visits = m.Visits, depth = [];
  const ways = []; // { a, b: times, v: visit, back }
  const through = new Map(m.Hops.map(h => [h.Visit, h]));
  visits.forEach((v, i) => {
    const h = through.get(i);
    depth[i] = h && h.By >= 0 ? depth[h.By] + 1 : 0;
    if (!h) return;
    ways.push({ h, i, a: h.Sent, b: v.Start, back: false });
    if (h.Done >= 0) ways.push({ h, i, a: v.End, b: h.Done, back: true });
  });
  // late has the visits of which something starts in the moment they end.
  const late = visits.map(v => v.Start >= v.End);
  for (let i = visits.length - 1; i >= 0; i--) {
    const h = through.get(i);
    if (late[i] && h && h.By >= 0 && h.Done >= visits[h.By].End) late[h.By] = true;
  }
  const times = [...new Set([0, m.Ms, ...visits.flatMap(v => [v.Start, v.End]), ...ways.flatMap(w => [w.a, w.b])])].sort((a, b) => a - b);
  const index = new Map(times.map((t, i) => [t, i]));

  // Ways that took no time at all get steps at that moment: first answers to
  // what was before, then requests, each after that of its caller, then
  // answers to what started at that moment itself.
  const steps = times.map(() => new Map());
  const longer = times.map((t, i) => i ? Math.min((t - times[i - 1]) * slow, LONGEST) : 0);
  for (const w of ways) {
    const i = index.get(w.a);
    if (w.a === w.b) {
      const d = depth[w.i];
      w.step = !w.back ? d : late[w.i] ? 1e6 - d : -1e6 - d;
      steps[i].set(w.step, 0);
      continue;
    }
    for (let k = i + 1; k <= index.get(w.b); k++) longer[k] = Math.max(longer[k], min * (times[k] - times[k - 1]) / (w.b - w.a));
  }
  const before = [], after = [];
  let s = 0;
  times.forEach((t, i) => {
    before[i] = s += longer[i];
    for (const k of [...steps[i].keys()].sort((a, b) => a - b)) { steps[i].set(k, s); s += min; }
    after[i] = s;
  });
  const spots = visits.map(v => ({ v, from: before[index.get(v.Start)], to: after[index.get(v.End)], waits: [] }));
  for (const w of ways) {
    const a = index.get(w.a);
    [w.from, w.to] = w.step === undefined ? [after[a], before[index.get(w.b)]] : [steps[a].get(w.step), steps[a].get(w.step) + min];
    if (w.back) spots[w.i].to = w.from; else spots[w.i].from = w.to;
  }
  for (const w of ways) if (w.back && w.h.By >= 0) spots[w.h.By].waits.push([ways.find(x => x.i === w.i && !x.back).from, w.to]);

  const find = (list, x) => { let lo = 0, hi = list.length - 1; while (lo < hi) { const k = (lo + hi) >> 1; if (list[k] >= x) hi = k; else lo = k + 1; } return lo; };
  return {
    ways, spots, total: s,
    // arrived is when the last request is where it goes to.
    arrived: Math.max(0, ...ways.filter(w => !w.back).map(w => w.to)),
    // time is the time in the trace at a time on the screen.
    time(x) {
      const i = find(after, x);
      if (x >= before[i] || i === 0) return times[i];
      return times[i - 1] + (x - after[i - 1]) / (before[i] - after[i - 1] || 1) * (times[i] - times[i - 1]);
    },
    screen(t) {
      const i = find(times, t);
      if (t >= times[i]) return before[i];
      return i ? after[i - 1] + (t - times[i - 1]) / (times[i] - times[i - 1]) * (before[i] - after[i - 1]) : 0;
    },
  };
}
