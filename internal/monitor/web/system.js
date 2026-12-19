import { h, setText } from "./util.js";
import { get, post, viewOnly } from "./api.js";

const code = s => h("code", {}, s);
const states = { on: ["good", "●", "On"], off: ["off", "○", "Off"], waiting: ["warn", "◐", "Waiting for your answer"], error: ["bad", "▲", "Problem"] };

// links makes the addresses in a text that can be opened, like
// http://bacon.local/, into links. Ones with a placeholder like NAME stay text.
const links = text => text.split(/(https?:\/\/[^\s]+[^\s.,])/).map((part, i) =>
  i % 2 && !/[A-Z]/.test(part) ? h("a", { href: part, target: "_blank", rel: "noopener" }, part) : part);

// System is the settings page: what this bacon serve is, and what it has set
// up on this machine.
export class System {
  constructor() {
    this.el = h("div", { className: "settings" }, h("p", { className: "muted" }, "Loading…"));
    this.stop = new AbortController();
    document.title = "Settings – bacon monitor";
    viewOnly().then(only => only
      ? this.el.replaceChildren(h("p", { className: "empty" }, "The settings are only shown on the machine of bacon serve."))
      : this.load());
  }

  update() {}
  close() { this.stop.abort(); clearTimeout(this.again); }

  async load() {
    try {
      const v = await get("settings", this.stop.signal);
      if (!this.stop.signal.aborted) this.show(v);
    } catch (e) {
      if (!this.stop.signal.aborted) this.el.replaceChildren(h("p", { className: "problem" }, e.message));
    }
  }

  show(v) {
    const a = v.About, pairs = [
      ["Version", v.Version], ["Runs on", `${v.OS}/${v.Arch}, with images for linux/${v.ImageArch}`],
      ["Images, containers and volumes", code(a.Home)],
      a.Engine && ["Docker Engine API", h("span", {}, code(a.Engine), h("div", { className: "muted" }, "For docker commands: ", code(`docker -H ${a.Engine} ps`), " or the variable ", code("DOCKER_HOST")))],
      ["This page", code("http://" + a.Monitor)],
      a.Remote && ["Page for other machines", h("span", {}, code("http://" + a.Remote), h("div", { className: "muted" }, "Get its address with ", code("bacon ui -remote")))],
    ].filter(Boolean);
    this.el.replaceChildren(h("section", { className: "card" }, h("h3", {}, "This bacon serve"),
      h("dl", {}, pairs.flatMap(([k, d]) => [h("dt", {}, k), h("dd", {}, d)]))),
      ...(v.Options || []).map(o => this.option(o)), ...v.Features.map(f => this.feature(f, v.Features)));
    // The system may ask the user while this page was opened elsewhere, or
    // before it was opened: look again until the answer is there.
    clearTimeout(this.again);
    if (v.Features.some(f => f.State === "waiting")) this.again = setTimeout(() => this.load(), 2000);
  }

  // option shows a setting with a value, and saves it when it changes.
  option(o) {
    const msg = h("div", { className: "problem", role: "alert" }), saved = h("span", { className: "muted" });
    const id = "option-" + o.Name, fixed = !!o.Fixed;
    const save = async value => {
      setText(msg, "");
      setText(saved, "Saving…");
      try {
        const st = await post(`options/${o.Name}`, { Value: value });
        setText(saved, "Saved. " + st.Applies + ".");
        o.Value = st.Value;
      } catch (e) {
        setText(saved, "");
        setText(msg, e.message);
      }
    };
    let field;
    if (o.Kind === "switch") {
      field = h("label", {}, h("input", { type: "checkbox", id, checked: o.Value === "1", disabled: fixed, onchange: e => save(e.target.checked ? "1" : "0") }), " " + o.Title);
    } else {
      const input = h("input", { type: o.Kind === "number" ? "number" : "text", id, value: o.Value, placeholder: o.Hint || "", disabled: fixed,
        min: o.Kind === "number" ? "0" : undefined, onkeydown: e => e.key === "Enter" && button.click() });
      const button = h("button", { className: "small", disabled: fixed, onclick: () => save(input.value) }, "Save");
      field = h("span", {}, h("label", { htmlFor: id }, o.Title + " "), input, o.Kind === "number" && o.Hint ? " " + o.Hint + " " : " ", button);
    }
    return h("section", { className: "card" }, h("h3", {}, o.Title),
      h("p", {}, o.About),
      h("div", { className: "bar" }, field, saved),
      h("p", { className: "muted" }, fixed ? o.Fixed + ": it cannot be changed here." : o.Applies + "."), msg);
  }

  // feature shows something that bacon sets up on this machine, with a button
  // that turns it on or off.
  feature(f, all) {
    const [cls, icon, word] = states[f.State] || states.error;
    const msg = h("div", { className: "problem", role: "alert" });
    const turn = f.State === "on" ? "off" : "on";
    const asks = f.Note || (f.Admin ? "The system asks for an administrator." : "");
    // A feature that builds on another one can only be turned on after it.
    const needs = turn === "on" && f.Needs && all.find(o => o.Name === f.Needs && o.State !== "on");
    const note = h("span", { className: "muted" }, needs ? `Turn on “${needs.Title}” first.` : asks);
    const button = h("button", { disabled: f.State === "waiting" || !!needs, onclick: async () => {
      button.disabled = true;
      setText(msg, "");
      if (asks) setText(note, "Waiting. The question of the system may wait in the taskbar or behind other windows.");
      try { await post(`settings/${f.Name}?on=${turn === "on" ? 1 : 0}`); } catch (e) { setText(msg, e.message); }
      await this.load();
    } }, "Turn " + turn);
    return h("section", { className: "card" }, h("h3", {}, f.Title),
      h("p", {}, f.About),
      h("p", {}, h("i", { className: "state " + cls, ariaHidden: "true" }, icon), " " + word, f.Detail && h("span", { className: "muted" }, " · ", ...links(f.Detail))),
      h("div", { className: "bar" }, button, note), msg);
  }
}
