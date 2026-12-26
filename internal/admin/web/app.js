import { api, clock, count, el, mark, money, outcomes, plural, time } from "./util.js";
import { colour, columns, lines } from "./charts.js";
import { detail } from "./detail.js";
import { yard } from "./yard.js";

const $ = (id) => document.getElementById(id);
const choice = (name) => document.querySelector(`input[name="${name}"]:checked`).value;
const names = { "5m": "in the last 5 minutes", "1h": "in the last hour", "24h": "in the last 24 hours", "30d": "in the last 30 days" };

let now = null, overview = null, opened = null, timer = 0, round = 0;

// ---- signing in

async function start() {
  // The demo puts the token behind the #, which browsers do not send anywhere.
  const token = /^#([A-Z2-7]{26})$/.exec(location.hash)?.[1];
  if (token) {
    history.replaceState(null, "", location.pathname);
    await login(token).catch(() => {});
  }
  refresh();
}

const login = (token) => api("login", { method: "POST", body: JSON.stringify({ token }) });

$("login").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("login-error").textContent = "";
  try {
    await login($("token").value);
    $("token").value = "";
    refresh();
  } catch (err) {
    $("login-error").textContent = err.status === 401 ? "This is not the admin token." : err.message;
  }
});

$("logout").addEventListener("click", async () => {
  await api("logout", { method: "POST" }).catch(() => {});
  signedOut();
});

function signedOut() {
  clearTimeout(timer);
  $("board").hidden = true;
  $("login").hidden = false;
  $("token").focus();
}

// ---- loading

async function refresh() {
  clearTimeout(timer);
  const mine = ++round;
  try {
    const wanted = [api("now"), api(`requests?n=40&show=${choice("show")}&team=${encodeURIComponent($("team").value)}`)];
    if (!overview || mine % 3 === 0 || overview.range !== choice("range")) {
      const range = choice("range");
      wanted.push(api("overview?range=" + range).then((o) => Object.assign(o, { range })));
    }
    const [n, list, o] = await Promise.all(wanted);
    if (mine !== round) return; // A newer one is on its way.
    now = n;
    $("login").hidden = true;
    $("board").hidden = false;
    problem(n.problem);
    yard($("yard"), n);
    budgets(n.budgets);
    teams(n.teams);
    requests(n.live, list.requests);
    if (o) {
      overview = o;
      draw();
    }
    if (opened) follow();
  } catch (err) {
    if (err.status === 401) return signedOut();
    if (mine === round) problem("The server cannot be reached. What you see is from before. " + (err.status ? err.message : ""));
  }
  if (mine === round) timer = setTimeout(refresh, document.hidden ? 15000 : 1000);
}

function problem(text) {
  $("problem").hidden = !text;
  $("problem").textContent = text || "";
}

for (const id of ["range", "show", "team"]) $(id).addEventListener("change", refresh);
$("split").addEventListener("change", () => overview && draw());
document.addEventListener("visibilitychange", () => !document.hidden && now && refresh());
let resizing = 0;
addEventListener("resize", () => {
  clearTimeout(resizing);
  resizing = setTimeout(() => { if (now) yard($("yard"), now); if (overview) draw(); }, 120);
});

// ---- drawing

function draw() {
  const o = overview, t = o.total, b = o.buckets;
  $("spent").textContent = money(t.cost);
  const parts = [];
  if (t.rescued) parts.push(`${count(t.rescued)} of them only because a second attempt stepped in`);
  if (t.cached) parts.push(`${count(t.cached)} from the cache`);
  const not = [];
  if (t.refused) not.push(`${count(t.refused)} refused by a limit or budget`);
  if (t.failed) not.push(`${count(t.failed)} failed`);
  if (t.canceled) not.push(`${count(t.canceled)} given up by the client`);
  $("sentence").textContent = t.requests === 0 ? `Nothing was spent ${names[o.range]}, because there were no requests.`
    : `spent ${names[o.range]} on ${plural(t.requests, "request")} with ${count(t.input)} tokens in and ${count(t.output)} out. `
      + `${count(t.ok)} answered${parts.length ? ", " + parts.join(", ") : ""}. ${not.length ? not.join(", ") + "." : "None failed."}`
      + (t.unsure ? ` ${money(t.unsure)} of the money is an upper bound or an estimate, for attempts that ended before the provider said what they cost.` : "");

  const base = { from: o.from, step: o.step };
  const split = choice("split"), series = [], others = { name: "others", colour: "var(--other)", values: b.map(() => 0) };
  for (const g of o.by[split]) {
    const c = colour(split, g.name);
    if (c) series.push({ name: g.name, colour: c, values: g.costs });
    else g.costs.forEach((v, i) => (others.values[i] += v));
  }
  series.sort((x, y) => x.colour.localeCompare(y.colour)); // the same order whoever leads
  if (others.values.some((v) => v)) series.push(others);
  columns($("spend-chart"), { ...base, series, height: 230, format: money, axis: (v) => money(v).replace(/(\.\d*?)0+$/, "$1").replace(/\.$/, ""), nothing: "No money was spent in this time.", label: `Spending by ${split} over time` });

  const latency = (id, p50, p95, label) => lines($(id), {
    ...base, height: 190, format: (v) => (v ? time(Math.round(v)) : "0"), label, nothing: "No request was answered in this time.",
    series: [
      { name: "half are faster", colour: "var(--s1)", line: true, values: b.map((x) => x[p50]), format: time },
      { name: "95% are faster", colour: "var(--s2)", line: true, values: b.map((x) => x[p95]), format: time },
    ],
  });
  latency("first-chart", "first50", "first95", "Time to the first byte");
  latency("total-chart", "total50", "total95", "Time to the complete answer");
  columns($("trouble-chart"), {
    ...base, height: 190, format: count, nothing: "Every first attempt worked.", label: "Requests that met trouble over time",
    series: [
      { name: "rescued", colour: "var(--s3)", values: b.map((x) => x.rescued) },
      { name: "refused", colour: "var(--s4)", values: b.map((x) => x.refused) },
      { name: "failed", colour: "var(--stop)", values: b.map((x) => x.failed) },
    ],
  });
  groups(o.by[split], split);
}

function budgets(list) {
  if (!list.length) {
    $("budgets").replaceChildren(el("p", { class: "soft" }, "There are no budgets in the configuration, so nothing limits the spending."));
    return;
  }
  $("budgets").replaceChildren(...list.map((b) => {
    const limit = b.hard ?? b.soft, used = b.spent + b.reserved;
    const share = (v) => Math.min(100, limit ? (100 * v) / limit : 100) + "%";
    const spent = el("i"), reserved = el("i", { class: "reserved" }), meter = el("div", { class: "meter" }, spent, reserved);
    spent.style.width = share(b.spent);
    reserved.style.left = share(b.spent);
    reserved.style.width = `calc(${share(used)} - ${share(b.spent)})`;
    if (b.soft && b.hard) {
      const soft = el("i", { class: "mark" });
      soft.style.left = share(b.soft);
      meter.append(soft);
    }
    const full = b.hard !== undefined && b.spent >= b.hard * 0.98, passed = b.soft !== undefined && used > b.soft;
    const who = [b.team && "Team " + b.team, b.key && "key " + b.key, b.model && "model " + b.model].filter(Boolean).join(", ") || "All requests";
    const notes = [`${who}, per ${b.window}`];
    if (b.reserved) notes.push(`${money(b.reserved)} reserved for running requests`);
    if (full) notes.push("The hard limit is reached");
    else if (passed) notes.push(`Above the soft limit of ${money(b.soft)}`);
    return el("div", { class: "budget" + (full ? " full" : passed ? " soft-passed" : "") },
      el("div", { class: "top" }, el("b", {}, b.name), el("span", {}, el("b", {}, money(b.spent)), " of " + money(limit) + (b.hard === undefined ? ", soft" : ""))),
      meter, el("div", { class: "soft" }, notes.join(". ") + "."));
  }));
}

function groups(list, split) {
  if (!list.length) {
    $("groups").replaceChildren(el("p", { class: "soft" }, "No requests in this time."));
    return;
  }
  const rows = list.slice(0, 12).map((g) => el("tr", {},
    el("td", {}, g.name), el("td", { class: "n" }, count(g.requests)), el("td", { class: "n" }, count(g.requests - g.ok - g.canceled)),
    el("td", { class: "n" }, count(g.input)), el("td", { class: "n" }, count(g.output)), el("td", { class: "n" }, money(g.cost))));
  $("groups").replaceChildren(el("div", { class: "scroll" }, el("table", {},
    el("thead", {}, el("tr", {}, el("th", {}, { team: "Team", key: "Key", model: "Model" }[split]), ...["Requests", "Not answered", "Tokens in", "Tokens out", "Cost"].map((h) => el("th", { class: "n" }, h)))),
    el("tbody", {}, ...rows))));
}

function teams(list) {
  const select = $("team");
  if (select.options.length - 1 === list.length && list.every((t, i) => select.options[i + 1].value === t)) return;
  const old = select.value;
  select.replaceChildren(el("option", { value: "" }, "all teams"), ...list.map((t) => el("option", { value: t }, t)));
  select.value = list.includes(old) ? old : "";
}

// ---- requests

function requests(live, done) {
  const team = $("team").value, show = choice("show");
  const running = show === "all" ? live.filter((r) => !team || r.team === team) : [];
  const list = [...running, ...done].slice(0, 40);
  if (!list.length) {
    $("requests").replaceChildren(el("p", { class: "empty" }, show === "all" ? "No requests yet. Point an SDK at this server, and they appear here." : "No such requests."));
    return;
  }
  // Keep the keyboard where it was while rows move.
  const focus = document.activeElement?.dataset?.id;
  const rows = list.map((r) => {
    const tried = (r.attempts || []).filter((a) => a.sent);
    const marks = el("span", { class: "state" }, ...(r.attempts || []).map((a) => mark(a.outcome)));
    const usage = r.usage || {};
    const input = (usage.input || 0) + (usage.cache_read || 0) + (usage.cache_write_short || 0) + (usage.cache_write_long || 0);
    const button = el("button", { "aria-label": `Request of ${r.team} at ${clock(r.time, 1)}, ${outcomes[r.outcome]}. Show details` }, clock(r.time, 1));
    button.dataset.id = r.id;
    return el("tr", { onclick: () => open(r.id) },
      el("td", {}, button), el("td", {}, r.key),
      el("td", { class: "wide-only" }, r.route), el("td", {}, r.cache ? "cache" : r.model || (tried.length ? tried[tried.length - 1].model : "–")),
      el("td", { class: "wide-only" }, marks), el("td", {}, el("span", { class: "state" }, mark(r.outcome), outcomes[r.outcome])),
      el("td", { class: "n wide-only" }, time(r.first)), el("td", { class: "n" }, time(r.total)),
      el("td", { class: "n wide-only" }, r.outcome === "running" || r.cache ? "–" : `${count(input)} / ${count(usage.output || 0)}`),
      el("td", { class: "n" }, r.outcome === "running" ? "–" : money(r.cost)));
  });
  $("requests").replaceChildren(el("div", { class: "scroll" }, el("table", {},
    el("thead", {}, el("tr", {}, ...["Time", "Key", "Asked for", "Answered by", "Attempts", "Outcome"].map((h) => el("th", {}, h)),
      ...["First byte", "In all", "Tokens in / out", "Cost"].map((h) => el("th", { class: "n" }, h)))),
    el("tbody", {}, ...rows))));
  if (focus) document.querySelector(`button[data-id="${CSS.escape(focus)}"]`)?.focus({ preventScroll: true });
}

async function open(id) {
  try {
    const r = await api("requests/" + encodeURIComponent(id));
    opened = { id, running: r.outcome === "running" };
    $("detail-title").textContent = `${r.key} at ${clock(r.time, 1)}`;
    if (!$("detail").open) $("detail").showModal();
    detail($("detail-body"), r);
  } catch (err) {
    if (err.status === 401) signedOut();
    else problem(err.message);
  }
}

const follow = () => opened.running && open(opened.id);
$("detail-close").addEventListener("click", () => $("detail").close());
$("detail").addEventListener("close", () => {
  // The table was drawn again meanwhile, so the browser cannot find the way back.
  if (opened) document.querySelector(`button[data-id="${CSS.escape(opened.id)}"]`)?.focus({ preventScroll: true });
  opened = null;
});
$("detail").addEventListener("click", (e) => { if (e.target === $("detail")) $("detail").close(); });

start();
