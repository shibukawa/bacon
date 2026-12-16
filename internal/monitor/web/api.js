// The token comes in the fragment of an address from `bacon ui --remote` or
// from someone who shared the page; the page on this machine needs none. It is
// kept for this address in this browser until it is refused, so that the
// address without it is enough meanwhile. It is not in a cookie: cookies would
// also be sent to pages that containers serve on other ports of the same
// address, while localStorage is separate for each port. With the token, the
// fragment may say which page to show, as to=#/map.
const key = "bacon-token";
const given = new URLSearchParams(location.hash.slice(1));
if (given.get("token")) {
  localStorage.setItem(key, given.get("token"));
  const to = given.get("to") || "";
  history.replaceState(null, "", location.pathname + (to.startsWith("#/") ? to : "#/"));
}
if (!localStorage.getItem(key) && sessionStorage.getItem(key)) localStorage.setItem(key, sessionStorage.getItem(key)); // earlier versions
sessionStorage.removeItem(key);

export const token = () => localStorage.getItem(key) || "";

export class Locked extends Error {}

async function request(path, signal, method, body) {
  const headers = { Authorization: "Bearer " + token() };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch("/api/" + path, {
    method: method || "GET", headers, signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.ok) return res;
  if (res.status === 401) localStorage.removeItem(key); // of an earlier run of bacon serve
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
// which has no values of environment variables and changes nothing.
let only;
export const viewOnly = () => only ??= get("").then(v => !!v.ViewOnly, () => { only = undefined; return false; });

export const remove = path => request(path, undefined, "DELETE");

// post asks for a change, with a JSON body if one is given, and returns the
// answer.
export const post = async (path, body) => (await request(path, undefined, "POST", body)).json();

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
