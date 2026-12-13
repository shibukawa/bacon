import { h, setText, clock, count, dateTime, duration, span } from "./util.js";
import { get, sleep, Locked } from "./api.js";

let shown = false; // the traces of health checks; stays when the page is left

export const healthQuery = () => shown ? 1 : 0;

// HealthBox is the checkbox for the traces of health checks. It says how many
// are left out, and which one failed last, as that may matter. page is where
// the link to it goes.
export class HealthBox {
  constructor(page, onchange) {
    this.page = page;
    this.note = h("span", { className: "muted" });
    this.failed = h("a", { hidden: true });
    this.el = h("span", {}, h("label", {}, h("input", { type: "checkbox", checked: shown, onchange: e => { shown = e.target.checked; dispatchEvent(new Event("healthchecks")); onchange(); } }), " Show health checks"),
      " ", this.note, " ", this.failed);
  }

  show(left) {
    setText(this.note, left.Count ? `(${left.Count} left out)` : "");
    const t = left.Last;
    this.failed.hidden = !t;
    if (!t) return;
    this.failed.href = `#/${this.page}/${t.ID}`;
    const text = `${left.Failed} failed, last at ${clock(t.Start)} in ${t.Service}`;
    if (this.text === text) return;
    this.text = text;
    this.failed.replaceChildren(h("span", { className: "state bad", ariaHidden: "true" }, "✕"), " " + text);
    this.failed.title = `${t.Name || "(no name)"}, ${dateTime(t.Start)}`;
  }
}

const seconds = s => s < 1 ? span(s * 1000) : s < 60 ? +s.toFixed(1) + " s" : duration(s).replace(" 0 s", "");
const looks = { healthy: ["good", "●"], starting: ["warn", "◐"], unhealthy: ["bad", "▲"] };
const look = status => looks[status] || ["off", "○"];
const icon = ([cls, text]) => h("i", { className: "state " + cls, ariaHidden: "true" }, text);

// hint says what a failure means, where the reason alone may not do.
function hint(c, d) {
  if (c.Outcome === "timeout") {
    return `The command did not end within ${seconds(d.Timeout)}, so it was stopped. ` + (c.Output ? "Its output up to then is below." : "It had not printed anything.");
  }
  if (c.Reason.startsWith("command not found:")) return "The image has no such program. For a script, the program in its first line (#!) may be missing.";
  if (c.Reason.startsWith("command not found")) return "The shell did not find a program of the command. The output names it.";
  if (c.Outcome === "exit" && !c.Output) return "The command printed nothing that tells more.";
  return "";
}

// Health shows the health check of a container and its latest runs.
export class Health {
  constructor(id) {
    this.state = h("p");
    this.hint = h("p", { className: "muted" });
    this.config = h("dl");
    this.body = h("tbody");
    this.rows = new Map(); // by the first run
    this.left = h("p", { className: "muted" });
    this.msg = h("p", { className: "muted" }, "Loading…");
    this.table = h("section", { className: "card scroll" }, h("table", { className: "checks" },
      h("thead", {}, h("tr", {}, ["Time", "Result", "Duration", "Output"].map((t, i) => h("th", { scope: "col", className: i === 2 ? "num" : "" }, t)))), this.body), this.left);
    this.all = h("div", { hidden: true }, h("section", { className: "card health" }, this.state, this.hint, this.config), this.table);
    this.el = h("div", {}, this.msg, this.all);
    this.stop = new AbortController();
    this.run(id);
  }

  update(c) { this.running = c.State === "running"; }
  close() { this.stop.abort(); }

  async run(id) {
    const signal = this.stop.signal;
    while (!signal.aborted) {
      try {
        this.show(await get(`containers/${id}/health`, signal));
      } catch (e) {
        if (signal.aborted || e instanceof Locked) return;
        setText(this.msg, e.message);
      }
      await sleep(2000, signal);
    }
  }

  show(d) {
    this.all.hidden = !d;
    setText(this.msg, d ? "" : "This container has no health check. One comes from HEALTHCHECK in the image, docker run --health-cmd or healthcheck in the compose file.");
    if (!d) return;
    const key = JSON.stringify([d, this.running]);
    if (key === this.key) return;
    this.key = key;

    const last = d.Checks[0], failing = this.running && d.FailingStreak > 0 && last;
    const words = !this.running ? "The container is not running, so it is not checked" : d.Status + (failing ? `: ${last.Reason}, ${count(d.FailingStreak, "failure")} in a row` : "");
    this.state.replaceChildren(icon(this.running ? look(d.Status) : look()), " ", h("strong", {}, words));
    setText(this.hint, failing ? hint(last, d) : "");
    this.hint.hidden = !this.hint.textContent;
    const config = JSON.stringify([d.Command, d.Interval, d.Timeout, d.Retries, d.StartPeriod, d.StartInterval]);
    if (config !== this.shown) {
      this.shown = config;
      this.config.replaceChildren(...[
        ["Command", h("span", {}, d.Command.flatMap(a => [h("code", {}, a), " "]))],
        ["Interval", `${seconds(d.Interval)} after the end of the last check`], ["Timeout", seconds(d.Timeout)],
        ["Retries", `unhealthy after ${count(d.Retries, "failure")} in a row`],
        ["Start period", d.StartPeriod ? `${seconds(d.StartPeriod)}, checked every ${seconds(d.StartInterval)}; failures do not count until the first success` : "none"],
      ].flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)]));
    }
    this.list(d.Checks);
    this.table.hidden = !d.Checks.length;
    this.left.hidden = !d.Dropped;
    setText(this.left, d.Dropped ? `${count(d.Dropped, "older check")} left out between or before these. Successes go first.` : "");
  }

  // list keeps the rows that stay, so that a selection survives.
  list(checks) {
    const now = new Map(), els = [];
    checks.forEach((c, i) => {
      const key = c.First + c.Outcome, row = this.rows.get(key) || this.row(c);
      now.set(key, row);
      this.fill(row.cells, c);
      els.push(row);
      if (checks[i + 1]?.Run !== c.Run) {
        const start = this.rows.get(c.Run) || h("tr", {}, h("td", { colSpan: 4, className: "muted" }, `The container was started at ${dateTime(c.Run)}`));
        now.set(c.Run, start);
        els.push(start);
      }
    });
    this.rows = now;
    const old = this.body.children;
    if (els.length !== old.length || els.some((e, i) => e !== old[i])) this.body.replaceChildren(...els);
  }

  row(c) {
    return h("tr", {}, h("td", { className: "time" }), h("td", {}, icon(c.Outcome === "ok" ? ["good", "●"] : ["bad", "✕"]), " ", h("strong"), h("span", { className: "num" }),
      c.Status && h("div", {}, "→ ", icon(look(c.Status)), " " + c.Status), c.Ignored && h("div", { className: "muted" }, "in the start period, does not count")),
    h("td", { className: "num" }), h("td", { className: "output" }, h("code"), h("div", { className: "muted" })));
  }

  fill([time, result, took, output], c) {
    const from = clock(c.First), to = clock(c.Last);
    setText(time, from === to ? from : `${from} – ${to}`);
    time.title = c.Count > 1 ? `${dateTime(c.First)} – ${dateTime(c.Last)}` : dateTime(c.First);
    setText(result.querySelector("strong"), c.Reason || "ok");
    setText(result.querySelector(".num"), c.Count > 1 ? ` × ${c.Count}` : "");
    setText(took, span(c.Ms));
    took.title = c.Count > 1 ? `The last one; the longest took ${span(c.MaxMs)}` : "";
    setText(output.firstChild, c.Output.trimEnd());
    setText(output.lastChild, c.Output.trim() ? (!c.Varied ? "" : c.Outcome === "ok" ? "of the last one; it was not always the same" : "of the last one; only times in it differed") : "no output");
  }
}
