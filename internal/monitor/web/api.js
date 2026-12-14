// The token comes in the fragment of the address that `bacon ui` opens. It is
// kept for this tab only, and not in a cookie: cookies would also be sent to
// pages that containers serve on other ports.
const key = "bacon-token";
const given = new URLSearchParams(location.hash.slice(1)).get("token");
if (given) {
  sessionStorage.setItem(key, given);
  history.replaceState(null, "", location.pathname + "#/");
}

export class Locked extends Error {}

async function request(path, signal, method) {
  const res = await fetch("/api/" + path, {
    method: method || "GET",
    headers: { Authorization: "Bearer " + (sessionStorage.getItem(key) || "") }, signal,
  });
  if (res.ok) return res;
  let msg = res.statusText;
  try { msg = (await res.json()).error || msg; } catch { /* not JSON */ }
  throw res.status === 401 ? new Locked(msg) : new Error(msg);
}

export async function get(path, signal) {
  return (await request(path, signal)).json();
}

// data returns the answer as "json" or "arrayBuffer".
export const data = async (path, signal, as) => (await request(path, signal))[as]();

// viewOnly is true on the page for other machines (bacon serve -ui-remote),
// which has no values of environment variables and no contents of files.
let only;
export const viewOnly = () => only ??= get("").then(v => !!v.ViewOnly, () => { only = undefined; return false; });

export const remove = path => request(path, undefined, "DELETE");

// post asks for a change and returns the answer.
export const post = async path => (await request(path, undefined, "POST")).json();

// lines calls f with each value of a stream of JSON lines until it ends.
export async function lines(path, signal, f, method) {
  const res = await request(path, signal, method);
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let rest = "";
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return;
    const parts = (rest + value).split("\n");
    rest = parts.pop();
    for (const p of parts) if (p) f(JSON.parse(p));
  }
}

export const sleep = (ms, signal) => new Promise(resolve => {
  const done = () => { clearTimeout(t); signal?.removeEventListener("abort", done); resolve(); };
  const t = setTimeout(done, ms);
  signal?.addEventListener("abort", done);
});
