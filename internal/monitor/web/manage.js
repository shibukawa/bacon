import { h, setText, bytes, count, dateTime } from "./util.js";
import { get, post, remove, lines, viewOnly } from "./api.js";

// What changes something: containers are started, stopped and removed, images
// pulled and removed, volumes and networks removed. The page for other
// machines has none of the buttons, and bacon serve would refuse them.

// ContainerActions are the buttons of one container.
export class ContainerActions {
  constructor() {
    const button = (label, doing, f) => h("button", { className: "small", onclick: e => this.run(e.target, label, doing, f) }, label);
    this.start = button("Start", "Starting…", c => post(`containers/${c.ID}/start`));
    this.stop = button("Stop", "Stopping…", c => post(`containers/${c.ID}/stop`));
    this.restart = button("Restart", "Restarting…", c => post(`containers/${c.ID}/restart`));
    this.remove = button("Remove", "Removing…", c => {
      const running = c.State === "running";
      if (!confirm(`${running ? "Stop and remove" : "Remove"} ${c.Name}? Its files outside of volumes are lost.`)) return;
      return remove(`containers/${c.ID}${running ? "?force=1" : ""}`);
    });
    this.msg = h("div", { className: "problem", role: "alert" });
    this.el = h("div", { className: "actions" }, this.start, this.stop, this.restart, this.remove, this.msg);
  }

  update(c) {
    this.c = c;
    const running = c.State === "running", busy = this.busy || c.State === "removing";
    this.start.hidden = running;
    this.stop.hidden = this.restart.hidden = !running;
    for (const b of [this.start, this.stop, this.restart, this.remove]) b.disabled = busy;
    for (const b of [this.start, this.stop, this.restart, this.remove]) b.ariaLabel = b.textContent + " " + c.Name;
  }

  async run(el, label, doing, f) {
    if (this.busy) return;
    setText(this.msg, "");
    try {
      const done = f(this.c);
      if (!done) return; // not confirmed
      this.busy = true;
      setText(el, doing);
      this.update(this.c);
      await done;
    } catch (e) {
      setText(this.msg, e.message);
    } finally {
      this.busy = false;
      setText(el, label);
      this.update(this.c);
    }
  }
}

// ProjectActions are the buttons of a docker compose project: they act on all
// its containers, in the order of depends_on.
export class ProjectActions {
  constructor(project) {
    this.project = project;
    const p = encodeURIComponent(project);
    const button = (label, doing, f) => h("button", { className: "small", onclick: e => this.run(e.target, label, doing, f), ariaLabel: `${label} ${project}` }, label);
    this.start = button("Start all", "Starting…", () => post(`projects/${p}/start`));
    this.stop = button("Stop all", "Stopping…", () => post(`projects/${p}/stop`));
    this.restart = button("Restart all", "Restarting…", () => post(`projects/${p}/restart`));
    this.remove = button("Remove…", "Removing…", () => {
      const n = this.list.length;
      if (!confirm(`Remove project ${project}: ${n === 1 ? "its container" : `its ${n} containers`} and its networks, like docker compose down? ` +
        "Files of the containers outside of volumes are lost. docker compose up makes them again.")) return;
      const volumes = confirm(`Also remove the volumes of ${project}, like docker compose down -v? Their data is lost.\n\nOK: remove them too. Cancel: keep them.`);
      return remove(`projects/${p}${volumes ? "?volumes=1" : ""}`);
    });
    this.msg = h("div", { className: "problem", role: "alert" });
    this.el = h("div", { className: "actions project-actions" }, this.start, this.stop, this.restart, this.remove, this.msg);
    this.list = [];
  }

  update(list) {
    this.list = list;
    const running = list.some(c => c.State === "running"), stopped = list.some(c => c.State !== "running");
    this.start.hidden = !stopped;
    this.stop.hidden = this.restart.hidden = !running;
    for (const b of [this.start, this.stop, this.restart, this.remove]) b.disabled = !!this.busy || list.some(c => c.State === "removing");
  }

  async run(el, label, doing, f) {
    if (this.busy) return;
    setText(this.msg, "");
    try {
      const done = f();
      if (!done) return; // not confirmed
      this.busy = true;
      setText(el, doing);
      this.update(this.list);
      await done;
    } catch (e) {
      setText(this.msg, e.message);
    } finally {
      this.busy = false;
      setText(el, label);
      this.update(this.list);
    }
  }
}

const usedBy = names => names.length ? names.join(", ") : h("span", { className: "muted" }, "–");

// List is a page with a table that is read again every few seconds, as docker
// commands change it too.
class List {
  constructor(title, path, columns) {
    this.path = path;
    this.sum = h("span", { className: "muted" });
    this.msg = h("div", { className: "problem", role: "alert" });
    this.body = h("tbody");
    this.card = h("section", { className: "card scroll", hidden: true }, h("table", { className: "list" },
      h("thead", {}, h("tr", {}, columns.map(c => {
        const [name, kind] = c.split(":");
        return h("th", { scope: "col", className: kind === "n" ? "num" : "" }, name);
      }))), this.body));
    this.none = h("div", { className: "empty", hidden: true });
    this.bar = h("div", { className: "bar" });
    this.el = h("div", {}, this.bar, this.msg, this.card, this.none);
    this.stop = new AbortController();
    this.ticks = 0;
    document.title = title + " – bacon monitor";
    viewOnly().then(only => { this.only = only; this.load(); });
  }

  // update is called every second.
  update() { if (++this.ticks % 5 === 0) this.load(); }
  close() { this.stop.abort(); }

  async load() {
    if (this.only === undefined || this.loading) return;
    this.loading = true;
    try {
      const v = await get(this.path, this.stop.signal);
      if (!this.stop.signal.aborted) this.show(v);
    } catch (e) {
      if (!this.stop.signal.aborted) setText(this.sum, "Cannot load the list: " + e.message);
    }
    this.loading = false;
  }

  // fill shows the rows, or why there are none.
  fill(rows, empty) {
    this.body.replaceChildren(...rows);
    this.card.hidden = !rows.length;
    this.none.hidden = !!rows.length;
    if (!rows.length) this.none.replaceChildren(...empty);
  }

  // change runs f, which changes something, and then loads the list again.
  async change(button, f) {
    setText(this.msg, "");
    if (this.progress) this.progress.hidden = true; // what it said is over
    if (button) button.disabled = true;
    try { await f(); } catch (e) { setText(this.msg, e.message); }
    if (button) button.disabled = false;
    await this.load();
  }

  // removal makes a button that removes one row after a question. why says
  // why it cannot be removed now, if so.
  removal(name, question, path, why) {
    if (this.only) return null;
    return h("button", { className: "small", disabled: !!why, title: why || "", ariaLabel: "Remove " + name,
      onclick: e => { if (confirm(question)) this.change(e.target, () => remove(path)); } }, "Remove");
  }
}

export class Images extends List {
  constructor() {
    super("Images", "images", ["Image", "ID", "Size:n", "Created", "Containers", ""]);
    this.name = h("input", { type: "search", className: "wide", placeholder: "Image to pull, like nginx:alpine", ariaLabel: "Image to pull" });
    this.go = h("button", {}, "Pull");
    this.form = h("form", { className: "bar", onsubmit: e => { e.preventDefault(); this.pull(); } }, this.name, this.go);
    this.unused = h("button", { onclick: e => this.prune(e.target) }, "Remove unused images");
    this.progress = h("section", { className: "card", hidden: true });
    this.bar.append(this.form, this.unused, this.sum);
    this.bar.after(this.progress);
    viewOnly().then(only => { if (only) { this.form.remove(); this.unused.remove(); } });
  }

  show(v) {
    const total = v.Images.reduce((n, i) => n + i.Size, 0);
    setText(this.sum, v.Images.length ? `${count(v.Images.length, "image")} for linux/${v.Arch} · ${bytes(total)} before sharing layers` : "");
    this.unused.disabled = !v.Images.some(i => !i.Containers.length);
    this.fill(v.Images.map(i => {
      const name = i.Names[0] || i.ID.replace("sha256:", "").slice(0, 12);
      const what = i.Names.length > 1 ? `${name} with its ${i.Names.length} names` : name;
      return h("tr", {},
        h("td", { className: "names" }, i.Names.length ? i.Names.map(n => h("div", {}, n)) : h("span", { className: "muted" }, "no name")),
        h("td", {}, h("code", { title: i.ID }, i.ID.replace("sha256:", "").slice(0, 12))),
        h("td", { className: "num" }, bytes(i.Size)),
        h("td", {}, dateTime(i.Created)),
        h("td", { className: "names" }, usedBy(i.Containers)),
        h("td", { className: "num" }, this.removal(name, `Remove the image ${what}?`, "images?ref=" + encodeURIComponent(i.ID),
          i.Containers.length ? "Remove its containers first" : "")));
    }), [h("h1", {}, "No images"), h("p", {}, "Pull one here, or with docker pull or docker build.")]);
  }

  async pull() {
    const ref = this.name.value.trim();
    if (!ref || this.pulling) return;
    this.pulling = this.go.disabled = true;
    const line = h("p", {}, `Pulling ${ref}…`), bar = h("progress", { max: 1, value: 0, hidden: true });
    this.progress.replaceChildren(line, bar);
    this.progress.hidden = false;
    let layers = 0, problem = "", done = false;
    try {
      await lines("images/pull?ref=" + encodeURIComponent(ref), this.stop.signal, p => {
        if (p.error) problem = p.error;
        if (p.done) done = true;
        if (p.status === "Pull complete" || p.status === "Already exists") layers++;
        if (p.status === "Downloading") {
          bar.hidden = false;
          bar.value = p.total ? p.cur / p.total : 0;
          setText(line, `Pulling ${ref}: layer ${layers + 1}, ${bytes(p.cur)} of ${bytes(p.total)}`);
        } else if (p.status) {
          bar.hidden = true;
          setText(line, `Pulling ${ref}: ${count(layers, "layer")} done`);
        }
      }, "POST");
      if (!done && !problem) problem = "the connection to bacon serve ended";
    } catch (e) { problem = e.message; }
    this.pulling = this.go.disabled = false;
    if (this.stop.signal.aborted) return;
    bar.hidden = true;
    if (problem) {
      line.className = "problem";
      setText(line, `Cannot pull ${ref}: ${problem}`);
    } else {
      setText(line, `Pulled ${ref}.`);
      this.name.value = "";
    }
    this.load();
  }

  prune(button) {
    if (!confirm("Remove all images that no container was made from?")) return;
    this.change(button, async () => {
      const v = await post("images/prune?all=1");
      this.progress.replaceChildren(h("p", {}, v.Images ? `Removed ${count(v.Images, "image")}.` : "There was nothing to remove."));
      this.progress.hidden = false;
    });
  }
}

export class Volumes extends List {
  constructor() {
    super("Volumes", "volumes", ["Volume", "Compose project", "Created", "Containers", ""]);
    this.bar.append(this.sum);
  }

  show(v) {
    setText(this.sum, v.Volumes.length ? count(v.Volumes.length, "volume") : "");
    this.fill(v.Volumes.map(o => h("tr", {},
      h("td", { className: "names" }, o.Name), h("td", {}, o.Project || h("span", { className: "muted" }, "–")),
      h("td", {}, dateTime(o.Created)), h("td", { className: "names" }, usedBy(o.Containers)),
      h("td", { className: "num" }, this.removal(o.Name, `Remove the volume ${o.Name} and all files in it?`, "volumes/" + encodeURIComponent(o.Name),
        o.Containers.length ? "Remove its containers first" : "")))),
    [h("h1", {}, "No volumes"), h("p", {}, "Volumes are made with docker volume create, docker run -v NAME:/path or a compose file.")]);
  }
}

export class Networks extends List {
  constructor() {
    super("Networks", "networks", ["Network", "Driver", "Addresses", "Compose project", "Containers", ""]);
    this.bar.append(this.sum);
  }

  show(v) {
    setText(this.sum, count(v.Networks.length, "network"));
    this.fill(v.Networks.map(o => h("tr", {},
      h("td", { className: "names" }, o.Name, o.Builtin && h("span", { className: "muted" }, " pre-defined")), h("td", {}, o.Driver),
      h("td", {}, o.Subnet || h("span", { className: "muted" }, "–")), h("td", {}, o.Project || h("span", { className: "muted" }, "–")),
      h("td", { className: "names" }, usedBy(o.Containers)),
      h("td", { className: "num" }, !o.Builtin && this.removal(o.Name, `Remove the network ${o.Name}?`, "networks/" + encodeURIComponent(o.ID),
        o.Containers.length ? "Remove its containers first" : "")))), []);
  }
}
