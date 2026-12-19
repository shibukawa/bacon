import { h, setText, bytes, rate, percent, go } from "./util.js";
import { get, lines, sleep, Locked, viewOnly, token } from "./api.js";
import { newSpark, spark } from "./chart.js";
import { tabs } from "./container.js";
import { Traces, Trace } from "./traces.js";
import { ServiceMap } from "./map.js";
import { keeping, closeKept } from "./files.js";
import { healthQuery } from "./health.js";
import { ContainerActions, ProjectActions, Images, Volumes, Networks } from "./manage.js";
import { System } from "./system.js";

const main = document.getElementById("main"), connection = document.getElementById("connection");
const HOUR = 3600000, SPARK = 5 * 60000;

let rows = null; // containers; null until known
let latest = null; // of the stream
let cpus = 0;
let page = null;
let shown = null; // the address that page is for
let readOnly = true; // until known: the page for other machines changes nothing
const measured = new Map(); // points by container ID
const points = id => measured.get(id) || [];

// status returns the look of a container's state.
function status(c) {
  if (c.State === "running") return { unhealthy: ["bad", "▲"], starting: ["warn", "◐"] }[c.Health] || ["good", "●"];
  return c.Error || c.State === "exited" && c.ExitCode !== 0 ? ["bad", "■"] : ["off", "○"];
}

function showStatus(el, c) {
  const [cls, icon] = status(c);
  if (el.textContent === icon + " " + c.Status) return;
  el.replaceChildren(h("i", { className: "state " + cls, ariaHidden: "true" }, icon), " " + c.Status);
  el.title = c.Error || "";
}

function portLink(p) {
  // A port on all addresses is shown as other machines reach it: on the
  // local network, and over Tailscale if this machine is on it.
  if (p.Reach?.length) {
    const title = `Other machines reach it at ${p.Reach.map(r => r.Addr + (r.Via ? ` (${r.Via})` : "")).join(", ")}; this one also at localhost:${p.HostPort}`;
    const one = (r, i) => {
      const text = i ? r.Addr : `${r.Addr}→${p.Container}`, label = r.Via ? h("small", { className: "muted" }, " " + r.Via) : null;
      return p.Proto === "tcp"
        ? h("div", {}, h("a", { href: `http://${r.Addr}/`, target: "_blank", rel: "noopener noreferrer", title }, text), label)
        : h("div", { title }, text + (i ? "" : "/" + p.Proto), label);
    };
    // The first of the local network, and the first of each other way.
    const shown = p.Reach.filter((r, i) => p.Reach.findIndex(o => o.Via === r.Via) === i);
    return h("span", {}, shown.map(one));
  }
  const at = (p.Host.includes(":") ? `[${p.Host}]` : p.Host) + ":" + p.HostPort, text = `${p.HostPort}→${p.Container}`;
  return p.Proto === "tcp"
    ? h("a", { href: `http://${at}/`, target: "_blank", rel: "noopener noreferrer", title: "Open " + at }, text)
    : h("span", {}, text + "/" + p.Proto);
}

class Overview {
  constructor() {
    this.find = h("input", { type: "search", placeholder: "Filter containers", ariaLabel: "Filter containers", oninput: () => this.update() });
    this.all = h("input", { type: "checkbox", checked: true, onchange: () => this.update() });
    this.sum = h("span", { className: "muted" });
    this.list = h("div");
    this.els = new Map(); // what changes in a row, by container ID
    this.el = h("div", {}, h("div", { className: "bar" }, this.find, h("label", {}, this.all, " Show stopped containers"), this.sum), this.list);
    document.title = "bacon monitor";
    this.update();
  }

  close() {}

  update() {
    const want = this.find.value.toLowerCase();
    const shown = rows.filter(c => (this.all.checked || c.State === "running")
      && (!want || [c.Name, c.Image, c.Project, c.Service, c.ID].some(s => s.toLowerCase().includes(want))));
    const on = rows.filter(c => c.State === "running"), sum = k => on.reduce((n, c) => n + (c.Last?.[k] || 0), 0);
    setText(this.sum, `${on.length} of ${rows.length} running · CPU ${percent(sum("cpu"))} of ${cpus * 100}% · memory ${bytes(sum("mem"))}`);
    const groups = new Map();
    for (const c of shown) groups.set(c.Project, [...(groups.get(c.Project) || []), c]);
    const order = [...groups.keys()].sort((a, b) => !a - !b || a.localeCompare(b));
    const shape = JSON.stringify([readOnly, order.map(p => [p, groups.get(p).map(c => c.ID)])]);
    if (shape !== this.shape) {
      this.shape = shape;
      this.els.clear();
      this.projects = new Map();
      this.list.replaceChildren(...order.map(p => this.group(p, groups.get(p), order.length > 1)));
      if (!shown.length) {
        this.list.append(h("p", { className: "empty" }, rows.length ? "No container matches." : "There are no containers. Start one with docker run or docker compose up."));
      }
    }
    shown.forEach(c => this.row(c));
    // A project's buttons act on all its containers, also those not shown.
    for (const [p, acts] of this.projects) acts.update(rows.filter(c => c.Project === p));
  }

  group(project, list, several) {
    const head = ["Container", "Status", "CPU", "Memory", "File read / write", "Network in / out", "Ports", ...(readOnly ? [] : [""])];
    let acts = null;
    if (project && !readOnly) this.projects.set(project, acts = new ProjectActions(project));
    return h("section", { className: "card" },
      project ? h("div", { className: "project-head" }, h("h2", {}, project, h("span", { className: "muted" }, " compose project")), acts?.el) : several && h("h2", {}, "Other containers"),
      h("div", { className: "scroll" }, h("table", { className: "containers" + (readOnly ? "" : " acting") },
        h("thead", {}, h("tr", {}, head.map((t, i) => h("th", { scope: "col", className: i >= 2 && i <= 5 ? "num" : "" }, t)))),
        h("tbody", {}, list.map(c => {
          const num = () => h("td", { className: "num" });
          const e = { name: h("a", { href: `#/c/${c.ID.slice(0, 12)}/logs` }), status: h("span"), failing: h("a", { href: `#/c/${c.ID.slice(0, 12)}/health`, hidden: true }), spark: newSpark(), cpu: h("span"), mem: num(), io: num(), net: num(), ports: h("td", { className: "ports" }), acts: readOnly ? null : new ContainerActions() };
          this.els.set(c.ID, e);
          return h("tr", {}, h("td", {}, e.name, h("div", { className: "muted image", title: c.Image }, c.Image)), h("td", {}, e.status, h("div", { className: "image" }, e.failing)),
            h("td", { className: "num" }, e.spark, e.cpu), e.mem, e.io, e.net, e.ports, e.acts && h("td", {}, e.acts.el));
        })))));
  }

  row(c) {
    const e = this.els.get(c.ID), p = c.Last, now = Date.now();
    setText(e.name, c.Project && c.Service ? c.Service : c.Name);
    e.name.title = c.Name;
    showStatus(e.status, c);
    e.acts?.update(c);
    e.failing.hidden = !c.Failing;
    setText(e.failing, c.Failing || "");
    e.failing.title = "The last health check: " + c.Failing;
    setText(e.cpu, p ? percent(p.cpu) : "–");
    setText(e.mem, p ? bytes(p.mem) : "–");
    setText(e.io, p ? `${rate(p.r)} / ${rate(p.w)}` : "–");
    setText(e.net, p ? `${rate(p.rx)} / ${rate(p.tx)}` : "–");
    spark(e.spark, points(c.ID).filter(x => x.t > now - SPARK), "cpu", now - SPARK, now, 0.1);
    const ports = JSON.stringify(c.Ports);
    if (e.shown !== ports) {
      e.shown = ports;
      e.ports.replaceChildren(...c.Ports.map(portLink));
    }
  }
}

class Container {
  constructor(id, tab) {
    this.id = id;
    this.name = h("h1");
    this.image = h("span", { className: "muted" });
    this.status = h("span");
    this.gone = h("p", { className: "empty", hidden: true }, "This container does not exist any more.");
    this.view = new tabs[tab][1](id, points);
    this.acts = readOnly ? null : new ContainerActions();
    this.el = h("div", {}, h("div", { className: "title" }, h("a", { href: "#/" }, "← Containers"), this.name, this.status, this.image, this.acts?.el),
      h("nav", {}, Object.entries(tabs).map(([k, [name]]) => h("a", { href: `#/c/${id.slice(0, 12)}/${k}`, "aria-current": k === tab ? "page" : null }, name))),
      this.gone, this.view.el);
    this.update();
  }

  update() {
    const c = rows.find(c => c.ID === this.id);
    this.gone.hidden = !!c;
    if (this.acts) this.acts.el.hidden = !c;
    if (!c) return;
    this.acts?.update(c);
    setText(this.name, c.Name);
    setText(this.image, c.Image);
    showStatus(this.status, c);
    document.title = c.Name + " – bacon monitor";
    this.view.update?.(c);
  }

  close() { this.view.close(); }
}

const missing = () => ({
  el: h("p", { className: "empty" }, "This container does not exist. ", h("a", { href: "#/" }, "All containers")), update() {}, close() {},
});

const lists = { images: Images, volumes: Volumes, networks: Networks, settings: System };

// route shows the page for the address: #/, #/c/<container ID>/<tab>, #/traces,
// #/traces/<trace ID>, #/map, #/map/<trace ID>, #/files, #/files/<file ID>,
// #/images, #/volumes, #/networks or #/settings.
function route() {
  if (!rows) return;
  shown = location.hash;
  closeKept();
  page?.close();
  const [, kind, id, tab] = location.hash.split("/");
  const c = id && rows.find(c => c.ID.startsWith(id));
  for (const a of document.querySelectorAll("#sections a, #settings")) a.ariaCurrent = a.hash === (["traces", "map"].includes(kind) || Object.hasOwn(lists, kind) ? "#/" + kind : "#/") ? "page" : null;
  const trace = /^[0-9a-f]{32}$/.test(id) ? id : null;
  page = Object.hasOwn(lists, kind) ? new lists[kind]() : kind === "traces" ? (trace ? new Trace(trace) : new Traces()) : kind === "map" ? new ServiceMap(trace) : kind !== "c" ? new Overview() : c ? new Container(c.ID, Object.hasOwn(tabs, tab) ? tab : "logs") : missing();
  main.replaceChildren(page.el);
  page.update(latest);
}

function merge(id, more) {
  const list = points(id), last = list.at(-1)?.t || 0, old = Date.now() - HOUR;
  measured.set(id, [...list, ...more.filter(p => p.t > last)].filter(p => p.t >= old));
}

function lock() {
  page?.close();
  page = rows = null;
  connection.textContent = "";
  share.hidden = true;
  main.replaceChildren(h("div", { className: "empty" }, h("h1", {}, "This page is not connected"),
    h("p", {}, "Run ", h("code", {}, "bacon ui"), " on the machine of bacon serve to open the monitor there, or ", h("code", {}, "bacon ui --remote"),
      " for the address for other machines. That works until bacon serve ends.")));
}

// share copies the address of this page with the token, for others to look at
// it. Without a secure connection the browser has no navigator.clipboard.
const share = h("button", { hidden: true, title: "Copy the address of this page with its token, for others to look at it", onclick: async () => {
  const url = location.origin + "/#" + new URLSearchParams({ token: token(), to: location.hash || "#/" });
  let copied = false;
  try { await navigator.clipboard.writeText(url); copied = true; } catch { /* below */ }
  if (!copied) {
    const t = h("textarea", { value: url, readOnly: true });
    document.body.append(t);
    t.select();
    try { copied = document.execCommand("copy"); } catch { /* below */ }
    t.remove();
  }
  if (!copied) return prompt("The address of this page:", url);
  setText(share, "Copied");
  setTimeout(() => setText(share, "Copy link"), 2000);
} }, "Copy link");
connection.before(share);

let streaming; // can be aborted to connect again
for (const e of ["keepfiles", "healthchecks"]) addEventListener(e, () => streaming?.abort());

async function run() {
  viewOnly().then(only => {
    readOnly = only;
    document.getElementById("settings").hidden = only;
    share.hidden = !only || !token();
    if (rows) route();
  });
  for (;;) {
    streaming = new AbortController();
    try {
      const last = Math.max(0, ...[...measured.values()].map(l => l.at(-1)?.t || 0));
      for (const [id, ps] of Object.entries(await get("metrics?since=" + last))) merge(id, ps);
      await lines(`stream?http=${keeping("http") ? 1 : 0}&files=${keeping("files") ? 1 : 0}&health=${healthQuery()}`, streaming.signal, v => {
        if (v.Seen) return page?.seen?.(v.Seen);
        connection.textContent = "";
        const first = !rows;
        cpus = v.CPUs;
        rows = v.Containers;
        latest = v;
        for (const c of rows) if (c.Last) merge(c.ID, [c.Last]);
        for (const id of measured.keys()) if (!rows.some(c => c.ID === id)) measured.delete(id);
        if (first) route(); else page.update(v);
      });
    } catch (e) {
      if (e instanceof Locked) return lock();
      if (streaming.signal.aborted) continue;
      console.error(e);
    }
    connection.textContent = "Not connected to bacon serve. Trying again…";
    await sleep(2000);
  }
}

// Links within the page go by go, see there. Those to open elsewhere, or
// clicked with a key that asks for that, are left to the browser.
document.addEventListener("click", e => {
  const a = e.target.closest?.("a[href^='#']");
  if (!a || a.target || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.defaultPrevented) return;
  e.preventDefault();
  go(a.getAttribute("href"));
});
// changed shows the page for the address unless it is shown: after go, back
// and forward, or an address that was entered.
const changed = () => {
  // The address from `bacon ui` may be entered into a tab that is open.
  if (location.hash.startsWith("#token=")) location.reload();
  else if (location.hash !== shown) route();
};
for (const e of ["go", "popstate", "hashchange"]) addEventListener(e, changed);
run();
