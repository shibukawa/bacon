// The time of a trace and the time on the screen. Nothing here touches the
// page.

const LONGEST = 5000; // ms on the screen without an event
const shortest = slow => Math.min(800, 8 * slow); // ms on the screen for a way there and back
const PACKET = 10 * 1024; // bytes that a small packet stands for
// packets is how many are shown for some bytes: one for up to PACKET, and
// two more each time that doubles, so that a large answer is a long row but
// not an endless one.
const packets = bytes => 1 + Math.max(0, Math.round(2 * Math.log2(bytes / PACKET)));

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

// warp plans how a trace is played at 1/slow of its speed. Within the
// services, a request and its answer take no time worth showing, and a way
// that took longer would look like slow traffic, while it was spent waiting
// to be handled. So each way takes the same short time on the screen: a
// request leaves when it is sent and waits where it arrived until its answer
// has to leave to be back in time. Where a call took less than both ways, the
// time of the trace goes slower there, so that it can go and come back at
// once; a long time without any event takes less. The time never stands
// still, and the order of all that happens is kept.
export function warp(m, slow) {
  const t = shortest(slow) / 2, visits = m.Visits;
  const through = new Map(m.Hops.map(h => [h.Visit, h]));
  // The moments that a request leaves and its answer is back. Those that
  // happened at the same time as that of the caller come a little after it,
  // so that each has some time.
  const e = 1e-6, go = [], back = [];
  visits.forEach((v, i) => {
    const h = through.get(i);
    if (!h) return;
    go[i] = Math.min(h.Sent, v.Start);
    if (h.By >= 0 && go[h.By] !== undefined) go[i] = Math.max(go[i], go[h.By] + e);
    back[i] = h.Done >= 0 ? Math.max(h.Done, v.End, go[i] + e) : -1;
  });
  for (let i = visits.length - 1; i >= 0; i--) {
    const h = through.get(i);
    if (h && h.By >= 0 && back[i] >= 0 && back[h.By] >= 0) back[h.By] = Math.max(back[h.By], back[i] + e);
  }
  const times = [...new Set([0, m.Ms, ...visits.flatMap(v => [v.Start, v.End]), ...go.filter(x => x !== undefined), ...back.filter(x => x >= 0)])].sort((a, b) => a - b);
  const index = new Map(times.map((x, i) => [x, i]));

  // longer has the time on the screen before each moment. It is at least
  // that of each part of the trace that has to hold a way or two.
  const longer = times.map((x, i) => i ? Math.min((x - times[i - 1]) * slow, LONGEST) : 0);
  const hold = (a, b, d) => {
    if (!(b > a)) return;
    for (let k = index.get(a) + 1; k <= index.get(b); k++) longer[k] = Math.max(longer[k], d * (times[k] - times[k - 1]) / (b - a));
  };
  visits.forEach((v, i) => {
    if (go[i] === undefined) return;
    const kids = m.Hops.filter(h => h.By === i).map(h => h.Visit);
    const end = back[i] >= 0 ? back[i] : Math.max(v.End, go[i] + e);
    // The request is there before it is passed on, and the answers of
    // those are back before it leaves itself.
    hold(go[i], Math.min(end, ...kids.map(k => go[k])), t);
    if (back[i] < 0) return;
    hold(go[i], back[i], 2 * t);
    const last = Math.max(go[i], ...kids.map(k => back[k] >= 0 ? back[k] : go[k]));
    if (last < back[i]) hold(last, back[i], t);
  });
  const before = [];
  let s = 0;
  times.forEach((x, i) => { before[i] = s += longer[i]; });
  const after = before;
  const at = x => before[index.get(x)];

  const ways = [];
  const spots = visits.map(v => ({ v, from: at(v.Start), to: at(v.End), waits: [] }));
  visits.forEach((v, i) => {
    const h = through.get(i);
    if (!h) return;
    const there = { h, i, back: false, from: at(go[i]), to: at(go[i]) + t }, spot = spots[i];
    ways.push(there);
    spot.from = there.to;
    spot.to = Math.max(spot.from, at(v.End));
    // Until it is handled, the request waits where it arrived.
    if (at(v.Start) > there.to) spot.waits.push([there.to, at(v.Start)]);
    if (back[i] < 0) return;
    const home = { h, i, back: true, from: at(back[i]) - t, to: at(back[i]) };
    ways.push(home);
    spot.to = home.from;
    if (h.By >= 0) spots[h.By].waits.push([there.from, home.to]);
  });

  const find = (list, x) => { let lo = 0, hi = list.length - 1; while (lo < hi) { const k = (lo + hi) >> 1; if (list[k] >= x) hi = k; else lo = k + 1; } return lo; };
  // time is the time in the trace at a time on the screen.
  const time = x => {
    const i = find(after, x);
    if (x >= before[i] || i === 0) return times[i];
    return times[i - 1] + (x - after[i - 1]) / (before[i] - after[i - 1] || 1) * (times[i] - times[i - 1]);
  };
  const screen = t => {
    const i = find(times, t);
    if (t >= times[i]) return before[i];
    return i ? after[i - 1] + (t - times[i - 1]) / (times[i] - times[i - 1]) * (before[i] - after[i - 1]) : 0;
  };

  // Data that went through the connection follows as small packets while it
  // went, all as fast as the request. More data are more packets; a pause,
  // like between chunks of an answer, is a gap between them.
  const train = [], gap = t / 4;
  for (const w of ways) {
    const flows = (w.back ? w.h.Back : w.h.Go) || [];
    if (flows.length < 2 && !(flows[0]?.Bytes > PACKET)) continue;
    let next = -Infinity;
    for (const f of flows) {
      const n = packets(f.Bytes), a = screen(f.At), every = n > 1 ? Math.max(gap, (screen(f.At + f.Ms) - a) / (n - 1)) : 0;
      for (let k = 0; k < n; k++) {
        const from = Math.max(a + k * every, next);
        next = from + gap;
        train.push({ w, from, to: from + t });
      }
    }
  }
  return {
    ways, spots, train, total: Math.max(s, ...train.map(t => t.to)),
    // arrived is when the last request is where it goes to.
    arrived: Math.max(0, ...ways.filter(w => !w.back).map(w => w.to)),
    time, screen,
  };
}
