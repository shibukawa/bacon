import { h, clock } from "./util.js";
import { lines, sleep, Locked } from "./api.js";
import { parse, render } from "./ansi.js";

const KEEP = 5000; // lines in the page
const LONG = 10000; // characters after which a line is broken

// Logs shows the output of a container. The container never waits for it.
export class Logs {
  constructor(id) {
    this.id = id;
    this.stop = new AbortController();
    this.box = h("div", { className: "log wrap", tabIndex: 0, role: "log", ariaLive: "off", onscroll: () => this.scrolled() });
    this.state = h("span", { className: "muted" });
    this.follow = h("input", { type: "checkbox", checked: true, onchange: () => this.bottom() });
    this.find = h("input", { type: "search", placeholder: "Filter lines", ariaLabel: "Filter lines", oninput: () => this.filter() });
    this.only = h("select", { ariaLabel: "Streams", onchange: () => this.filter() },
      h("option", { value: "" }, "stdout and stderr"), h("option", { value: "1" }, "stdout"), h("option", { value: "2" }, "stderr"));
    const look = (label, cls, on) => h("label", {}, h("input", {
      type: "checkbox", checked: on, onchange: e => { this.box.classList.toggle(cls, e.target.checked); this.bottom(); },
    }), " " + label);
    this.el = h("div", {},
      h("div", { className: "bar" }, this.find, this.only,
        h("label", {}, this.follow, " Follow"), look("Time", "times", false), look("Wrap", "wrap", true),
        h("button", { onclick: () => this.save() }, "Save"), this.state),
      this.box);
    this.run();
  }

  close() { this.stop.abort(); clearTimeout(this.timer); }

  async run() {
    const signal = this.stop.signal;
    while (!signal.aborted) {
      this.open = {}; // unfinished line by stream
      this.style = {}; // colours at the start of the next line by stream
      this.waiting = [];
      this.box.replaceChildren();
      this.state.textContent = "";
      try {
        await lines(`containers/${this.id}/logs?follow=1&tail=1000`, signal, v => this.add(v));
        this.draw();
        this.state.textContent = "The container was removed";
        return;
      } catch (e) {
        if (signal.aborted || e instanceof Locked) return;
        this.state.textContent = "Connecting again…";
      }
      await sleep(2000, signal);
    }
  }

  add(v) {
    if (v.skipped) {
      this.open = {};
      this.waiting.push({ note: "some output is missing here: this page could not keep up" });
    }
    if (v.d) {
      const parts = v.d.split("\n");
      parts.forEach((text, i) => {
        const ended = i < parts.length - 1;
        let l = this.open[v.s];
        if (!l) {
          if (!text && !ended) return;
          l = this.open[v.s] = { t: v.t, s: v.s, raw: "" };
          this.waiting.push(l);
        }
        l.raw += text;
        if (l.el && !l.changed) { l.changed = true; this.waiting.push(l); }
        if (ended || l.raw.length > LONG) this.open[v.s] = null;
      });
    }
    // Drawing is slower than receiving, and these would leave the page at once.
    if (this.waiting.length > 2 * KEEP) this.waiting = this.waiting.slice(-KEEP);
    this.timer ??= setTimeout(() => this.draw(), 100);
  }

  draw() {
    clearTimeout(this.timer);
    this.timer = null;
    const list = this.waiting.slice(-KEEP);
    this.waiting = [];
    const added = document.createDocumentFragment();
    for (const l of list) {
      if (l.note) {
        added.append(h("div", { className: "note" }, "— " + l.note + " —"));
        continue;
      }
      l.start ??= this.style[l.s] || {};
      // A carriage return starts the line again, as progress bars do.
      const raw = l.raw.replace(/\r+$/, "");
      const [parts, end] = parse(raw.slice(raw.lastIndexOf("\r") + 1), l.start);
      this.style[l.s] = end;
      const nodes = [h("time", { title: new Date(l.t).toISOString() }, clock(l.t, true)), h("span", {}, parts.map(render))];
      if (l.el) l.el.replaceChildren(...nodes);
      else added.append(l.el = h("div", { className: l.s === 2 ? "err" : "" }, nodes));
      l.el.hidden = !this.matches(l.el);
      l.changed = false;
    }
    this.box.append(added);
    for (let n = this.box.childElementCount - KEEP; n > 0; n--) this.box.firstChild.remove();
    this.bottom();
  }

  matches(el) {
    if (el.className === "note") return true;
    const want = this.find.value.toLowerCase(), s = this.only.value;
    return (!s || (s === "2") === (el.className === "err")) && (!want || el.lastChild.textContent.toLowerCase().includes(want));
  }

  filter() {
    for (const el of this.box.children) el.hidden = !this.matches(el);
    this.bottom();
  }

  bottom() { if (this.follow.checked) this.box.scrollTop = this.box.scrollHeight; }

  // scrolled stops following when the user scrolls up, and starts it again at
  // the end.
  scrolled() {
    const b = this.box, up = b.scrollTop < (this.top || 0);
    this.top = b.scrollTop;
    if (b.scrollHeight - b.scrollTop - b.clientHeight < 4) this.follow.checked = true;
    else if (up) this.follow.checked = false;
  }

  // save downloads all output that bacon keeps.
  async save() {
    const text = [];
    try {
      await lines(`containers/${this.id}/logs?tail=-1`, this.stop.signal, v => { if (v.d) text.push(v.d); });
    } catch (e) {
      this.state.textContent = e.message;
      return;
    }
    const url = URL.createObjectURL(new Blob(text, { type: "text/plain" }));
    h("a", { href: url, download: this.id.slice(0, 12) + ".log" }).click();
    setTimeout(() => URL.revokeObjectURL(url), 10000);
  }
}
