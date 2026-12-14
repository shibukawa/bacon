import { h, setText } from "./util.js";
import { get, post, viewOnly } from "./api.js";

const code = s => h("code", {}, s);
const states = { on: ["good", "●", "On"], off: ["off", "○", "Off"], waiting: ["warn", "◐", "Waiting for your answer"], busy: ["warn", "◐", "Working"], error: ["bad", "▲", "Problem"] };

// System is the settings page: what this tct serve is, and what it has set
// up on this machine.
export class System {
  constructor() {
    this.el = h("div", { className: "settings" }, h("p", { className: "muted" }, "Loading…"));
    this.stop = new AbortController();
    document.title = "Settings – tct monitor";
    viewOnly().then(only => only
      ? this.el.replaceChildren(h("p", { className: "empty" }, "The settings are only shown on the machine of tct serve."))
      : this.load());
  }

  update() {}
  close() { this.stop.abort(); }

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
      a.Remote && ["Page for other machines", h("span", {}, code("http://" + a.Remote), h("div", { className: "muted" }, "Get its address with ", code("tct ui -remote")))],
    ].filter(Boolean);
    this.el.replaceChildren(h("section", { className: "card" }, h("h3", {}, "This tct serve"),
      h("dl", {}, pairs.flatMap(([k, d]) => [h("dt", {}, k), h("dd", {}, d)]))), ...v.Features.map(f => this.feature(f)));
  }

  // feature shows something that tct sets up on this machine, with a button
  // that turns it on or off.
  feature(f) {
    const [cls, icon, word] = states[f.State] || states.error;
    const msg = h("div", { className: "problem", role: "alert" });
    const turn = f.State === "on" ? "off" : "on";
    const asks = f.Note || (f.Admin ? "The system asks for an administrator." : "");
    const note = h("span", { className: "muted" }, asks);
    const button = h("button", { disabled: f.State === "waiting" || f.State === "busy", onclick: async () => {
      button.disabled = true;
      setText(msg, "");
      setText(note, asks ? "Waiting. The question of the system may wait in the taskbar or behind other windows." : "Working…");
      try { await post(`settings/${f.Name}?on=${turn === "on" ? 1 : 0}`); } catch (e) { setText(msg, e.message); }
      await this.load();
    } }, "Turn " + turn);
    return h("section", { className: "card" }, h("h3", {}, f.Title),
      h("p", {}, f.About),
      h("p", {}, h("i", { className: "state " + cls, ariaHidden: "true" }, icon), " " + word, f.Detail && h("span", { className: "muted" }, " · " + f.Detail)),
      h("div", { className: "bar" }, button, note), msg);
  }
}
