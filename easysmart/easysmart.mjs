// easysmart-deploy's engine: diff or converge a TP-Link Easy Smart switch's
// 802.1Q VLAN table and PVIDs against easysmart/config.nix.
//
// Node rather than bash because the switch publishes its state as JavaScript
// object literals (`var qvlan_ds = { tagMbrs:[0x0,0xFF], ... }`), hex and all.
// Each literal is evaluated in an empty node:vm context with a timeout -- no
// globals, no require, no I/O -- which reads it exactly as the switch's own UI
// does without trusting it with anything.
//
// The request shapes follow lucavb/terraform-provider-tplink-easysmart's
// internal/client/webui package, which was written against the same web UI.
// That provider is not used directly: its reads come from the TL-SG108PE's
// 8-port config-backup layout, which a 24-port switch does not share. This
// reads the live pages instead.
//
// Environment (set by deploy.nix): EASYSMART_URL, EASYSMART_PASSWORD,
// EASYSMART_EXPECTED (path to the generated JSON).
//
//   diff                 show what apply would change; changes nothing
//   apply [--cut-uplink] converge, then re-read and fail on any difference
//
// Never written: the management IP (changing it cuts this tool's own path, so
// it is reported for you to set by hand) and VLAN 1 (see config.nix).

import fs from "node:fs";
import net from "node:net";
import vm from "node:vm";

const base = process.env.EASYSMART_URL;
const password = process.env.EASYSMART_PASSWORD;
const want = JSON.parse(fs.readFileSync(process.env.EASYSMART_EXPECTED, "utf8"));

const [cmd, ...flags] = process.argv.slice(2);
const cutUplink = flags.includes("--cut-uplink");

// ---- HTTP, by hand ----------------------------------------------------------
//
// Not fetch(). The switch's web server drops a POST from Node's fetch (undici)
// without a byte of reply -- "other side closed" -- while the same POST from
// curl or a browser works, and GETs work from both. undici writes a request's
// headers and body separately, with lowercase header names; this server
// evidently wants the whole request at once, in the usual casing. So each
// request goes out as one write of a plain HTTP/1.1 message with
// `Connection: close`, and the reply is read to EOF and parsed leniently.

const cookies = new Map();

function exchange(path, method, headers, body) {
  const { hostname, port } = new URL(base);
  const lines = [`${method} ${path} HTTP/1.1`, `Host: ${hostname}:${port}`];
  for (const [k, v] of Object.entries(headers)) lines.push(`${k}: ${v}`);
  if (body !== undefined) lines.push(`Content-Length: ${Buffer.byteLength(body)}`);
  lines.push("Connection: close", "", body ?? "");
  const raw = lines.join("\r\n");

  return new Promise((resolve, reject) => {
    const chunks = [];
    const sock = net.connect({ host: hostname, port: Number(port) }, () => sock.end(raw));
    sock.setTimeout(15000, () => sock.destroy(new Error(`${path}: timed out`)));
    sock.on("data", (c) => chunks.push(c));
    sock.on("error", reject);
    sock.on("close", () => {
      const text = Buffer.concat(chunks).toString("latin1");
      const split = text.search(/\r?\n\r?\n/);
      if (split < 0) return reject(new Error(`${path}: no HTTP response (${text.length} bytes)`));
      const [status, ...hdrs] = text.slice(0, split).split(/\r?\n/);
      const code = Number(status.split(" ")[1]);
      const setCookies = hdrs.filter((h) => /^set-cookie:/i.test(h)).map((h) => h.slice(h.indexOf(":") + 1));
      resolve({ code, setCookies, body: text.slice(split).replace(/^\r?\n\r?\n/, "") });
    });
  });
}

async function request(path, { form } = {}) {
  const headers = { Referer: `${base}/` };
  if (cookies.size) {
    headers.Cookie = [...cookies].map(([k, v]) => `${k}=${v}`).join("; ");
  }
  let body;
  if (form) {
    headers["Content-Type"] = "application/x-www-form-urlencoded";
    body = new URLSearchParams(form).toString();
  }
  const res = await exchange(path, form ? "POST" : "GET", headers, body);
  for (const c of res.setCookies) {
    const [pair] = c.split(";");
    const i = pair.indexOf("=");
    if (i > 0) cookies.set(pair.slice(0, i).trim(), pair.slice(i + 1).trim());
  }
  if (res.code < 200 || res.code > 299) throw new Error(`${path}: HTTP ${res.code}`);
  return res.body;
}

const isLoginPage = (body) =>
  /var\s+logonInfo\s*=/.test(body) || /action="?\/logon\.cgi/.test(body);

async function login() {
  const body = await request("/logon.cgi", {
    form: { username: "admin", password, cpassword: "", logon: "Login" },
  });
  const m = body.match(/var\s+logonInfo\s*=\s*new\s+Array\(\s*(-?\d+)/);
  if (!m || m[1] !== "0") {
    throw new Error(
      `login failed (logonInfo=${m ? m[1] : "absent"}). Wrong password, or ` +
        "another session holds the switch -- Easy Smart allows one at a time.",
    );
  }
}

// A page or CGI behind the login. A login page in reply means the session
// lapsed; one re-login and retry, as the provider does.
async function protectedGet(path, query) {
  const url = query ? `${path}?${new URLSearchParams(query)}` : path;
  let body = await request(url);
  if (isLoginPage(body)) {
    await login();
    body = await request(url);
    if (isLoginPage(body)) throw new Error(`${path}: still the login page after re-login`);
  }
  return body;
}

// ---- Reading the switch's JS literals --------------------------------------

function literal(body, name) {
  const m = new RegExp(`var\\s+${name}\\s*=\\s*`).exec(body);
  if (!m) throw new Error(`page has no \`var ${name}\``);
  let i = m.index + m[0].length;
  const open = body[i];
  const close = { "{": "}", "[": "]" }[open];
  if (close) {
    // Balanced scan, skipping over quoted strings.
    let depth = 0;
    let quote = null;
    const start = i;
    for (; i < body.length; i++) {
      const c = body[i];
      if (quote) {
        if (c === "\\") i++;
        else if (c === quote) quote = null;
      } else if (c === "'" || c === '"') quote = c;
      else if (c === open) depth++;
      else if (c === close && --depth === 0) break;
    }
    return evalLiteral(body.slice(start, i + 1), name);
  }
  const end = body.indexOf(";", i);
  return evalLiteral(body.slice(i, end), name);
}

function evalLiteral(src, name) {
  try {
    const v = vm.runInNewContext(`(${src})`, Object.create(null), { timeout: 1000 });
    return JSON.parse(JSON.stringify(v));
  } catch (e) {
    throw new Error(`could not read \`${name}\`: ${e.message}`);
  }
}

// Port bitmask: bit k is port k+1.
const portsOf = (mask, n) => [...Array(n).keys()].map((k) => k + 1).filter((p) => (mask >>> (p - 1)) & 1);
const maskOf = (ports) => ports.reduce((m, p) => m | (1 << (p - 1)), 0) >>> 0;

async function readSwitch() {
  const q = literal(await protectedGet("/Vlan8021QRpm.htm"), "qvlan_ds");
  const p = literal(await protectedGet("/Vlan8021QPvidRpm.htm"), "pvid_ds");
  const ip = literal(await protectedGet("/IpSettingRpm.htm"), "ip_ds");
  const portPage = await protectedGet("/PortSettingRpm.htm");
  const ports = literal(portPage, "all_info");
  const n = q.portNum;

  const vlans = new Map();
  q.vids.forEach((vid, i) =>
    vlans.set(vid, {
      vid,
      name: q.names[i],
      tagged: portsOf(q.tagMbrs[i], n),
      untagged: portsOf(q.untagMbrs[i], n),
    }),
  );

  return {
    enabled: q.state !== 0,
    portNum: n,
    maxVids: q.maxVids,
    vlans,
    pvids: p.pvids.slice(0, n),
    ip: {
      dhcp: ip.state !== 0,
      ip: [].concat(ip.ipStr)[0],
      netmask: [].concat(ip.netmaskStr)[0],
      gateway: [].concat(ip.gatewayStr)[0],
    },
    // spd_act is the negotiated speed; 0 means no link.
    linked: (ports.spd_act || []).slice(0, n).map((s) => s !== 0),
  };
}

// ---- Comparing --------------------------------------------------------------

const same = (a, b) => a.length === b.length && a.every((x, i) => x === b[i]);
const fmt = (ports) => (ports.length ? ports.join(",") : "-");

// Differences between the live switch and the intended state. `fix` marks the
// ones apply converges; the rest are reported only.
function compare(live) {
  const out = [];
  const add = (fix, text) => out.push({ fix, text });

  if (live.portNum !== want.portNum) {
    throw new Error(`switch reports ${live.portNum} ports; IPAM says ${want.portNum}. Wrong switch?`);
  }
  if (!live.enabled) add(true, "802.1Q VLAN is disabled");

  for (const v of want.vlans) {
    const l = live.vlans.get(v.vid);
    if (!l) {
      add(true, `VLAN ${v.vid} (${v.name}): missing; untagged ${fmt(v.untagged)}, tagged ${fmt(v.tagged)}`);
      continue;
    }
    if (l.name !== v.name) add(true, `VLAN ${v.vid}: name '${l.name}' -> '${v.name}'`);
    if (!same(l.untagged, v.untagged)) add(true, `VLAN ${v.vid}: untagged ${fmt(l.untagged)} -> ${fmt(v.untagged)}`);
    if (!same(l.tagged, v.tagged)) add(true, `VLAN ${v.vid}: tagged ${fmt(l.tagged)} -> ${fmt(v.tagged)}`);
  }
  for (const [vid, l] of live.vlans) {
    if (vid === 1 || want.vlans.some((v) => v.vid === vid)) continue;
    add(true, `VLAN ${vid} (${l.name}): not in IPAM, will be deleted`);
  }

  want.pvids.forEach((pvid, i) => {
    if (live.pvids[i] !== pvid) add(true, `port ${i + 1}: PVID ${live.pvids[i]} -> ${pvid}`);
  });

  const ip = live.ip;
  if (ip.dhcp || ip.ip !== want.ip.ip || ip.netmask !== want.ip.netmask || ip.gateway !== want.ip.gateway) {
    add(
      false,
      `management IP is ${ip.dhcp ? "DHCP, " : ""}${ip.ip}/${ip.netmask} gw ${ip.gateway}; ` +
        `IPAM wants static ${want.ip.ip}/${want.ip.netmask} gw ${want.ip.gateway} (set by hand in the UI, last)`,
    );
  }

  if (live.linked[want.recoveryPort - 1]) {
    add(false, `warning: something is linked on recovery port ${want.recoveryPort}; it should normally be empty`);
  }
  return out;
}

// The uplink's PVID is what the untagged traffic between it and the Arista
// means. Changing it is safe from a flat switch (PVID 1) and a deliberate
// cutover otherwise, never something to do by accident.
function uplinkCut(live) {
  const i = want.uplinkPort - 1;
  return live.pvids[i] !== 1 && live.pvids[i] !== want.pvids[i];
}

function print(diffs) {
  if (!diffs.length) {
    console.log("    in sync");
    return;
  }
  for (const d of diffs) console.log(`    ${d.fix ? "~" : "!"} ${d.text}`);
}

// ---- Writing ----------------------------------------------------------------

async function upsertVlan(v) {
  const q = { vid: String(v.vid), vname: v.name, qvlan_add: "Add/Modify" };
  for (let p = 1; p <= want.portNum; p++) {
    q[`selType_${p}`] = v.untagged.includes(p) ? "0" : v.tagged.includes(p) ? "1" : "2";
  }
  await protectedGet("/qvlanSet.cgi", q);
}

async function apply(live) {
  if (!live.enabled) {
    console.log("==> Enabling 802.1Q VLAN");
    await protectedGet("/qvlanSet.cgi", { qvlan_en: "1", qvlan_mode: "Apply" });
    live = await readSwitch();
    if (!live.enabled) throw new Error("802.1Q did not enable; turn it on in VLAN > 802.1Q VLAN by hand and rerun");
  }

  // Order matters twice over. A PVID can only name a VLAN the port is already
  // in, so memberships come before PVIDs. And during a cutover the uplink
  // must stay untagged in *some* VLAN throughout -- the switch's CPU answers
  // nothing else -- so the VLAN it becomes untagged in is written before the
  // PVID moves, and the VLAN it leaves only after.
  //
  //   1. the uplink's native VLAN, and any VLAN that does not exist yet
  //   2. PVIDs
  //   3. changes to the remaining VLANs
  //   4. deletions
  const needs = (v) => {
    const l = live.vlans.get(v.vid);
    return !l || l.name !== v.name || !same(l.untagged, v.untagged) || !same(l.tagged, v.tagged);
  };
  const early = (v) => v.untagged.includes(want.uplinkPort) || !live.vlans.has(v.vid);

  for (const v of want.vlans.filter((v) => needs(v) && early(v))) {
    console.log(`==> VLAN ${v.vid}: untagged ${fmt(v.untagged)}, tagged ${fmt(v.tagged)}`);
    await upsertVlan(v);
  }

  // One request per PVID value, so ports that move together move at once.
  const byPvid = new Map();
  want.pvids.forEach((pvid, i) => {
    if (live.pvids[i] !== pvid) byPvid.set(pvid, [...(byPvid.get(pvid) || []), i + 1]);
  });
  for (const [pvid, ports] of byPvid) {
    console.log(`==> PVID ${pvid}: ports ${fmt(ports)}`);
    await protectedGet("/vlanPvidSet.cgi", { pbm: String(maskOf(ports)), pvid: String(pvid) });
  }

  for (const v of want.vlans.filter((v) => needs(v) && !early(v))) {
    console.log(`==> VLAN ${v.vid}: untagged ${fmt(v.untagged)}, tagged ${fmt(v.tagged)}`);
    await upsertVlan(v);
  }

  for (const [vid] of live.vlans) {
    if (vid === 1 || want.vlans.some((v) => v.vid === vid)) continue;
    console.log(`==> Deleting VLAN ${vid}`);
    await protectedGet("/qvlanSet.cgi", { selVlans: String(vid), qvlan_del: "Delete" });
  }
}

// ---- Main -------------------------------------------------------------------

async function main() {
  if (cmd !== "diff" && cmd !== "apply") {
    console.error("usage: easysmart-deploy {diff|apply [--cut-uplink]}");
    process.exit(2);
  }

  await login();
  const live = await readSwitch();
  const diffs = compare(live);

  console.log(`==> ${want.hostname}: live vs IPAM`);
  print(diffs);
  if (cmd === "diff" || !diffs.some((d) => d.fix)) return;

  if (uplinkCut(live) && !cutUplink) {
    const i = want.uplinkPort - 1;
    console.error(
      `\n==> Refusing: this moves uplink port ${want.uplinkPort} from PVID ${live.pvids[i]} to ${want.pvids[i]}, ` +
        "which cuts management until the Arista's native VLAN follows.\n" +
        "    That is the cutover step; rerun with --cut-uplink when you mean it.",
    );
    process.exit(1);
  }

  console.log();
  await apply(live);

  console.log("\n==> Re-reading");
  let after;
  try {
    after = compare(await readSwitch());
  } catch (e) {
    if (cutUplink) {
      console.log(`    switch unreachable after the cut, as expected until the Arista follows (${e.message})`);
      return;
    }
    throw e;
  }
  print(after);
  if (after.some((d) => d.fix)) {
    console.error("\n==> The switch did not take every change above.");
    process.exit(1);
  }
}

main().catch((e) => {
  console.error(`easysmart-deploy: ${e.message}`);
  process.exit(1);
});
