// Drives the WebRTC test page in a running Chrome over the DevTools protocol.
// Each participant is one tab in the same room, or a pionpeer process. After
// the run, it checks that every participant receives decoded video of every
// publisher and exits 1 if not. See run.sh for usage.

import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { parseArgs } from "node:util";

const usage = `usage: drive.mjs [options] participant...

participant: name[:pub|:sub|:pion][:query], pub is the default, query is
extra test page URL parameters such as codec=VP9&simulcast=0. pion is a
pion/webrtc subscriber run by --pion.

options:
  --cdp URL        Chrome DevTools HTTP endpoint (http://127.0.0.1:9333)
  --page URL       test page URL (http://localhost:8081/)
  --room NAME      room of all participants (test)
  --duration S     seconds to run before checking (10)
  --leave I        participant I leaves after the run, then checks again
  --unpublish I    participant I stops publishing after the run, then checks again
  --after S        seconds to wait after --leave or --unpublish (5)
  --pion CMD        pionpeer binary for pion participants
  --out DIR        directory for the video pion participants receive (.)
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
    pion: { type: "string" },
    out: { type: "string", default: "." },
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
  if (!["pub", "sub", "pion"].includes(role)) throw new Error(`bad role in ${arg}`);
  if (role === "pion") return { name, pion: true, pub: false };
  const q = new URLSearchParams(query);
  q.set("room", opt.room);
  q.set("name", name);
  q.set(role === "pub" ? "publish" : "join", "");
  return { name, pub: role === "pub", codec: q.get("codec"), audio: q.get("audio") !== "0", url: `${opt.page}?${q}` };
}

// A participant handle has stats(), log(), act(button) and close().

// tab opens the test page of p in a new tab and drives it over DevTools.
async function tab(p) {
  const t = await (await fetch(`${opt.cdp}/json/new?${encodeURIComponent(p.url)}`, { method: "PUT" })).json();
  const c = await cdp(t.webSocketDebuggerUrl);
  return {
    stats: () => c.eval("window.mrtpStats"),
    log: () => c.eval("window.mrtpLog"),
    act: (button) => c.eval(`document.getElementById(${JSON.stringify(button)}).click()`),
    async close() {
      c.close();
      await fetch(`${opt.cdp}/json/close/${t.id}`).catch(() => {});
    },
  };
}

// pion runs pionpeer for p and talks to it over stdin and stdout.
async function pion(p) {
  if (!opt.pion) throw new Error("pion participant without --pion");
  const { relay } = await (await fetch(new URL("config.json", opt.page))).json();
  const proc = spawn(opt.pion, ["-relay", relay, "-origin", new URL(opt.page).origin, "-room", opt.room,
    "-name", p.name, "-out", opt.out], { stdio: ["pipe", "pipe", "pipe"] });
  const lines = [];
  createInterface({ input: proc.stderr }).on("line", (l) => lines.push(l));
  const replies = createInterface({ input: proc.stdout })[Symbol.asyncIterator]();
  const exited = new Promise((r) => proc.on("exit", r));
  const ask = async (cmd) => {
    proc.stdin.write(cmd + "\n");
    const { value, done } = await replies.next();
    if (done) throw new Error(`pionpeer ${p.name} exited`);
    return JSON.parse(value);
  };
  return {
    stats: () => ask("stats"),
    log: async () => lines,
    async act(button) {
      if (button !== "leave") throw new Error(`pion participant cannot ${button}`);
      await ask("leave");
    },
    async close() {
      proc.stdin.end();
      await exited;
    },
  };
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

async function report(ps, peers, absent) {
  const stats = await Promise.all(peers.map((t) => t.stats()));
  for (const [i, p] of ps.entries()) {
    const st = stats[i];
    const line = (r) => `${r.rid ?? r.kind} ${r.codec} ${r.width ? `${r.width}x${r.height}@${r.fps} ` : ""}` +
      `${r.framesDecoded !== undefined ? `${r.framesDecoded}f ` : ""}${r.kbps}k`;
    const out = st.out.map(line);
    const inn = Object.entries(st.in).map(([from, ts]) => `${from}: ` + ts.map(line).join(", "));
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

const peers = [];
for (const p of ps) {
  peers.push(await (p.pion ? pion(p) : tab(p)));
  await sleep(1500);
}
await sleep(Number(opt.duration) * 1000);

let ok = await report(ps, peers, new Set());
const action = opt.leave !== undefined ? ["leave", opt.leave] : opt.unpublish !== undefined ? ["unpublish", opt.unpublish] : null;
if (action) {
  const [button, idx] = action;
  const i = Number(idx);
  if (!ps[i]) throw new Error(`no participant ${idx}`);
  console.log(`--- ${ps[i].name}: ${button}`);
  await peers[i].act(button);
  await sleep(Number(opt.after) * 1000);
  ok = (await report(ps, peers, new Set([i]))) && ok;
}
for (const [i, p] of ps.entries()) {
  const lines = await peers[i].log();
  console.log(`--- ${p.name} log\n${lines.join("\n")}`);
}
for (const t of peers) await t.close();
console.log(ok ? "PASS" : "FAIL");
process.exit(ok ? 0 : 1);
