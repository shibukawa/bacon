import { h, setText, bytes, rate, percent, duration, clock, dateTime } from "./util.js";
import { get, sleep, Locked } from "./api.js";
import { Chart, thin } from "./chart.js";
import { Logs } from "./logs.js";

// table makes a table; columns ending in ":n" are numbers.
const table = (columns, body) => h("div", { className: "scroll" }, h("table", {},
  h("thead", {}, h("tr", {}, columns.map(c => {
    const [name, kind] = c.split(":");
    return h("th", { className: kind ? "num" : "", scope: "col" }, name);
  }))), body));

const states = {
  R: "running", S: "sleeping", D: "waiting", T: "stopped", t: "traced", Z: "zombie", X: "dead", I: "idle",
};

// Processes shows the process tree.
class Processes {
  constructor(id) {
    this.body = h("tbody");
    this.msg = h("p", { className: "muted" });
    this.el = h("div", {}, this.msg, table(["PID:n", "UID:n", "State", "CPU:n", "CPU time:n", "Threads:n", "Memory:n", "File read:n",
      "File write:n", "Open files:n", "Started", "Command"], this.body));
    this.rows = new Map(); // by process
    this.before = new Map(); // CPU time at the last answer
    this.stop = new AbortController();
    this.run(id);
  }

  close() { this.stop.abort(); }

  async run(id) {
    const signal = this.stop.signal;
    while (!signal.aborted) {
      try {
        const v = await get(`containers/${id}/processes`, signal);
        this.show(v.Now, v.Processes);
      } catch (e) {
        if (signal.aborted || e instanceof Locked) return;
        setText(this.msg, e.message);
        this.body.replaceChildren();
        this.rows.clear();
        this.before.clear();
      }
      await sleep(2000, signal);
    }
  }

  show(now, list) {
    setText(this.msg, `${list.length} ${list.length === 1 ? "process" : "processes"}`);
    const ids = new Set(list.map(p => p.PID)), kids = new Map([[0, []]]);
    list.sort((a, b) => a.PID - b.PID);
    for (const p of list) {
      const up = ids.has(p.PPID) ? p.PPID : 0;
      if (!kids.has(up)) kids.set(up, []);
      kids.get(up).push(p);
    }
    const order = [];
    const walk = (pid, depth) => { for (const p of kids.get(pid) || []) { order.push([p, depth]); walk(p.PID, depth + 1); } };
    walk(0, 0);
    const before = this.before;
    this.before = new Map();
    const els = order.map(([p, depth]) => {
      const key = p.PID + "@" + p.Started, old = before.get(key);
      this.before.set(key, { now, cpu: p.CPU });
      let row = this.rows.get(key);
      if (!row) {
        row = h("tr", {}, Array.from({ length: 12 }, (_, i) => h("td", { className: i === 11 ? "command" : i === 2 || i === 10 ? "" : "num" })));
        this.rows.set(key, row);
      }
      const use = old && now > old.now ? percent(Math.max(0, p.CPU - old.cpu) / ((now - old.now) / 1000)) : "–";
      [p.PID, p.UID, states[p.State] || p.State, use, duration(p.CPU), p.Threads, bytes(p.RSS), bytes(p.ReadBytes),
        bytes(p.WriteBytes), p.Files, clock(p.Started), p.Cmd || `[${p.Name}]`].forEach((v, i) => setText(row.cells[i], String(v)));
      row.cells[10].title = dateTime(p.Started);
      row.cells[11].title = p.Cmd;
      row.cells[11].style.paddingLeft = 10 + depth * 18 + "px";
      return row;
    });
    for (const key of this.rows.keys()) if (!this.before.has(key)) this.rows.delete(key);
    const shown = this.body.children;
    if (els.length !== shown.length || els.some((e, i) => e !== shown[i])) this.body.replaceChildren(...els);
  }
}

const ranges = [["5 minutes", 5], ["15 minutes", 15], ["hour", 60]];

// Graphs shows the resource use. points returns the measurements so far.
class Graphs {
  constructor(id, points) {
    this.points = () => points(id);
    const make = o => new Chart({ onhover: t => this.charts.forEach(c => c.hover(t)), ...o });
    const one = (key, name) => ({ key, name, cls: "s1" }), other = (key, name) => ({ key, name, cls: "s2" });
    this.memory = make({ title: "Memory", series: [one("mem", "In use")], format: bytes, base: 1024, floor: 1 << 20 });
    this.charts = [
      make({ title: "CPU", note: "100% is one CPU", series: [one("cpu", "In use")], format: percent, base: 10, floor: 0.05 }),
      this.memory,
      make({ title: "File I/O", note: "also what Windows had cached", series: [one("r", "Read"), other("w", "Written")], format: rate, base: 1024, floor: 1024 }),
      make({ title: "Network", series: [one("rx", "Received"), other("tx", "Sent")], format: rate, base: 1024, floor: 1024 }),
    ];
    this.range = h("select", { ariaLabel: "Time range", onchange: () => this.update() }, ranges.map(([n, m]) => h("option", { value: m }, "Last " + n)));
    this.note = h("span", { className: "muted" });
    this.body = h("tbody");
    this.details = h("details", { ontoggle: () => this.update() }, h("summary", {}, "Show as a table"),
      table(["Time", "CPU:n", "Memory:n", "File read:n", "File write:n", "Received:n", "Sent:n"], this.body));
    this.el = h("div", {}, h("div", { className: "bar" }, this.range, this.note),
      h("div", { className: "charts" }, this.charts.map(c => c.el)), this.details);
    this.update();
  }

  // update draws again, with a new limit if the container is given.
  update(c) {
    if (c) setText(this.memory.note, c.Limit ? "of " + bytes(c.Limit) : "");
    const to = Date.now(), from = to - this.range.value * 60000;
    const all = this.points(), last = all.at(-1);
    const [ps, step] = thin(all.filter(p => p.t >= from), ["cpu", "mem", "r", "w", "rx", "tx"], from, to);
    setText(this.note, step ? `Each point is the highest value in ${step / 1000} seconds` : "");
    const now = last && to - last.t < 15000 ? last : null;
    for (const c of this.charts) {
      c.update(ps, from, to);
      for (const x of c.series) setText(x.now, now ? c.format(now[x.key]) : "–");
    }
    if (this.details.open) {
      this.body.replaceChildren(...ps.slice().reverse().map(p => h("tr", {}, h("td", {}, clock(p.t)),
        [percent(p.cpu), bytes(p.mem), rate(p.r), rate(p.w), rate(p.rx), rate(p.tx)].map(v => h("td", { className: "num" }, v)))));
    }
  }

  close() {}
}

const code = s => h("code", {}, s);
const section = (title, ...body) => h("section", { className: "card" }, h("h3", {}, title), ...body);
const list = pairs => pairs.length ? h("dl", {}, pairs.flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)])) : h("p", { className: "muted" }, "None");

// Settings shows how the container was created.
class Settings {
  constructor(id) {
    this.el = h("div", { className: "settings" }, h("p", { className: "muted" }, "Loading…"));
    this.stop = new AbortController();
    get(`containers/${id}`, this.stop.signal).then(d => this.show(id, d), e => this.el.replaceChildren(h("p", {}, e.message)));
  }

  close() { this.stop.abort(); }

  show(id, d) {
    const health = d.Health && section("Health", h("p", {}, d.Health.Status + (d.Health.FailingStreak ? `, ${d.Health.FailingStreak} failures in a row` : "")),
      list(d.Health.Log.slice().reverse().map(r => [dateTime(r.Start), h("span", {}, `exit code ${r.ExitCode} `, code(r.Output))])));
    this.el.replaceChildren(
      section("General", list([
        ["ID", code(id)], ["Command", h("span", {}, d.Command.flatMap(a => [code(a), " "]))],
        ["User", d.User || "default"], ["Working directory", d.WorkingDir || "default"],
        ["Memory limit", d.Memory ? bytes(d.Memory) : "default"], ["Restart", d.Restart || "no"], ["Removed when it ends", d.AutoRemove ? "yes" : "no"],
        ["Privileged", d.Privileged ? "yes" : "no"], ["Devices", d.Devices.join(", ") || "none"], ["Networks", d.Networks.join(", ") || "none"],
      ])),
      section("Environment", list(d.Env.map(k => [code(k), this.secret(id, k)]))),
      section("Mounts", list(d.Mounts.map(m => [code(m.Target), `${m.Type} ${m.Source}${m.ReadOnly ? " (read only)" : ""}`]))),
      section("Labels", list(Object.entries(d.Labels).sort().map(([k, v]) => [code(k), v]))),
      ...(health ? [health] : []),
    );
  }

  // secret hides a value. It is not even sent before the user asks for it.
  secret(id, name) {
    const el = h("span");
    const button = (what, f) => h("button", { className: "small", ariaLabel: what + " " + name, onclick: f }, what);
    const hide = () => el.replaceChildren("•••••• ", button("Show", show));
    const show = async () => {
      try {
        const { value } = await get(`containers/${id}/env?name=${encodeURIComponent(name)}`, this.stop.signal);
        el.replaceChildren(code(value), " ", button("Hide", hide));
      } catch (e) { el.replaceChildren(e.message); }
    };
    hide();
    return el;
  }
}

export const tabs = { logs: ["Logs", Logs], processes: ["Processes", Processes], graphs: ["Graphs", Graphs], settings: ["Settings", Settings] };
