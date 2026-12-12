// Drives the WebRTC test page in a running Chrome over the DevTools protocol.
// Each participant is one tab in the same room. After the run, it checks that
// every participant receives decoded video of every publisher and exits 1 if
// not. See run.sh for usage.

import { parseArgs } from "node:util";

const usage = `usage: drive.mjs [options] participant...

participant: name[:pub|:sub][:query], pub is the default, query is extra
test page URL parameters such as codec=VP9&simulcast=0.

options:
  --cdp URL        Chrome DevTools HTTP endpoint (http://127.0.0.1:9333)
  --page URL       test page URL (http://localhost:8081/)
  --room NAME      room of all participants (test)
  --duration S     seconds to run before checking (10)
  --leave I        participant I leaves after the run, then checks again
  --unpublish I    participant I stops publishing after the run, then checks again
  --after S        seconds to wait after --leave or --unpublish (5)
  --json           print each participant's stats as JSON
`;

const { values: opt, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    cdp: { type: "string", default: "http://127.0.0.1:9333" },
    page: { type: "string", default: "http://localhost:8081/" },
    room: { type: "string", default: "test" },
    duration: { type: "string", default: "10" },
    leave: { type: "string" },
    unpublish: { type: "string" },
    after: { type: "string", default: "5" },
    json: { type: "boolean", default: false },
    help: { type: "boolean", short: "h", default: false },
  },
});
if (opt.help || positionals.length === 0) {
  process.stdout.write(usage);
  process.exit(opt.help ? 0 : 2);
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function parseParticipant(arg) {
  const [name, role = "pub", query = ""] = arg.split(":");
  if (!["pub", "sub"].includes(role)) throw new Error(`bad role in ${arg}`);
  const q = new URLSearchParams(query);
  q.set("room", opt.room);
  q.set("name", name);
  q.set(role === "pub" ? "publish" : "join", "");
  return { name, pub: role === "pub", codec: q.get("codec"), audio: q.get("audio") !== "0", url: `${opt.page}?${q}` };
}

// cdp is a DevTools connection to one tab.
async function cdp(wsUrl) {
  const ws = new WebSocket(wsUrl);
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });
  let id = 0;
  const pending = new Map();
  ws.onmessage = (e) => {
    const m = JSON.parse(e.data);
    pending.get(m.id)?.(m);
    pending.delete(m.id);
  };
  return {
    async eval(expr) {
      const n = ++id;
      const res = new Promise((r) => pending.set(n, r));
      ws.send(JSON.stringify({ id: n, method: "Runtime.evaluate", params: { expression: expr, returnByValue: true, awaitPromise: true } }));
      const m = await res;
      if (m.result?.exceptionDetails) throw new Error(m.result.exceptionDetails.text);
      return m.result?.result?.value;
    },
    close: () => ws.close(),
  };
}

async function waitFor(url) {
  for (let i = 0; i < 100; i++) {
    try {
      if ((await fetch(url)).ok) return;
    } catch {}
    await sleep(100);
  }
  throw new Error(`${url} not reachable`);
}

// check returns the failures of the participants in ps, with absent
// participants expected to have no tile anywhere.
function check(ps, stats, absent = new Set()) {
  const fail = [];
  for (const [i, p] of ps.entries()) {
    if (absent.has(i) && !p.pub) continue;
    const st = stats[i];
    if (!st.joined && !absent.has(i)) fail.push(`${p.name}: not joined`);
    if (p.pub && !absent.has(i) && st.out.length === 0) fail.push(`${p.name}: publishes nothing`);
    for (const [j, q] of ps.entries()) {
      if (i === j || absent.has(i)) continue;
      const tracks = st.in[q.name];
      if (absent.has(j)) {
        if (tracks) fail.push(`${p.name}: still has tracks of ${q.name}`);
        continue;
      }
      if (!q.pub) continue;
      const video = tracks?.find((t) => t.kind === "video");
      if (!video || !(video.framesDecoded > 0) || !(video.fps > 0)) {
        fail.push(`${p.name}: no video from ${q.name}`);
      } else if (q.codec && video.codec.toLowerCase() !== q.codec.toLowerCase()) {
        fail.push(`${p.name}: video from ${q.name} is ${video.codec}, want ${q.codec}`);
      }
      if (q.audio && !tracks?.some((t) => t.kind === "audio" && t.kbps > 0)) {
        fail.push(`${p.name}: no audio from ${q.name}`);
      }
    }
  }
  return fail;
}

async function report(ps, tabs, absent) {
  const stats = await Promise.all(tabs.map((t) => t.eval("window.mrtpStats")));
  for (const [i, p] of ps.entries()) {
    const st = stats[i];
    const out = st.out.map((r) => `${r.rid ?? r.kind} ${r.codec} ${r.width ? `${r.width}x${r.height}@${r.fps} ` : ""}${r.kbps}k`);
    const inn = Object.entries(st.in).map(([from, ts]) =>
      `${from}: ` + ts.map((r) => `${r.kind} ${r.codec} ${r.width ? `${r.width}x${r.height}@${r.fps} ` : ""}${r.kbps}k`).join(", "));
    console.log(`${p.name}: out [${out.join("; ")}] in [${inn.join("; ")}]`);
    if (opt.json) console.log(JSON.stringify(st));
  }
  const fail = check(ps, stats, absent);
  for (const f of fail) console.log(`FAIL ${f}`);
  return fail.length === 0;
}

const ps = positionals.map(parseParticipant);
await waitFor(`${opt.cdp}/json/version`);
await waitFor(new URL("config.json", opt.page).href);

const targets = [];
const tabs = [];
for (const p of ps) {
  const t = await (await fetch(`${opt.cdp}/json/new?${encodeURIComponent(p.url)}`, { method: "PUT" })).json();
  targets.push(t);
  tabs.push(await cdp(t.webSocketDebuggerUrl));
  await sleep(1500);
}
await sleep(Number(opt.duration) * 1000);

let ok = await report(ps, tabs, new Set());
const action = opt.leave !== undefined ? ["leave", opt.leave] : opt.unpublish !== undefined ? ["unpublish", opt.unpublish] : null;
if (action) {
  const [button, idx] = action;
  const i = Number(idx);
  if (!ps[i]) throw new Error(`no participant ${idx}`);
  console.log(`--- ${ps[i].name}: ${button}`);
  await tabs[i].eval(`document.getElementById(${JSON.stringify(button)}).click()`);
  await sleep(Number(opt.after) * 1000);
  ok = (await report(ps, tabs, new Set([i]))) && ok;
}
for (const [i, p] of ps.entries()) {
  const lines = await tabs[i].eval("window.mrtpLog");
  console.log(`--- ${p.name} log\n${lines.join("\n")}`);
}
for (const [i, t] of targets.entries()) {
  tabs[i].close();
  await fetch(`${opt.cdp}/json/close/${t.id}`).catch(() => {});
}
console.log(ok ? "PASS" : "FAIL");
process.exit(ok ? 0 : 1);
