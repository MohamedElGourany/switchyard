// Names come from the configuration and messages from providers, so nothing here
// ever builds HTML from text.

export function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === "class") node.className = v;
    else if (k.startsWith("on")) node.addEventListener(k.slice(2), v);
    else if (v !== undefined && v !== false) node.setAttribute(k, v === true ? "" : v);
  }
  node.append(...children.filter((c) => c !== undefined && c !== null));
  return node;
}

export function svg(tag, props = {}, ...children) {
  const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, v] of Object.entries(props)) if (v !== undefined) node.setAttribute(k, v);
  node.append(...children);
  return node;
}

// money takes nanodollars.
export function money(nano) {
  const d = nano / 1e9;
  if (d === 0) return "$0";
  if (d >= 1000) return "$" + Math.round(d).toLocaleString("en-US");
  if (d >= 1) return "$" + d.toFixed(2);
  if (d >= 0.01) return "$" + d.toFixed(3);
  if (d < 0.000001) return "under $0.000001";
  return "$" + d.toFixed(6);
}

// time takes microseconds.
export function time(us) {
  if (!us) return "–";
  if (us < 1000) return us + " µs";
  if (us < 1e6) return (us / 1000).toFixed(us < 10000 ? 1 : 0) + " ms";
  if (us < 60e6) return (us / 1e6).toFixed(us < 10e6 ? 2 : 1) + " s";
  return Math.floor(us / 60e6) + " min " + Math.round((us % 60e6) / 1e6) + " s";
}

export function count(n) {
  if (n < 10000) return n.toLocaleString("en-US");
  if (n < 1e6) return (n / 1000).toFixed(n < 1e5 ? 1 : 0) + "K";
  return (n / 1e6).toFixed(n < 1e8 ? 1 : 0) + "M";
}

export function plural(n, one, many = one + "s") {
  return count(n) + " " + (n === 1 ? one : many);
}

export function clock(date, step) {
  const d = new Date(date);
  if (step >= 86400) return d.toLocaleDateString("en-GB", { day: "numeric", month: "short" });
  const opts = { hour: "2-digit", minute: "2-digit" };
  if (step < 60) opts.second = "2-digit";
  return d.toLocaleTimeString("en-GB", opts);
}

export const outcomes = {
  ok: "answered",
  failed: "failed",
  refused: "refused",
  canceled: "client left",
  superseded: "too slow",
  skipped: "passed over",
  interrupted: "server stopped",
  running: "running",
};

// mark draws an outcome as a shape, so that colour is never the only sign.
export function mark(outcome, size = 12) {
  const g = svg("svg", { width: size, height: size, viewBox: "0 0 12 12", "aria-hidden": "true" });
  const line = (d, colour) => svg("path", { d, stroke: `var(--${colour})`, "stroke-width": 2.6, fill: "none" });
  switch (outcome) {
    case "ok": g.append(line("M1.5 6.5l3 3 6-7", "clear")); break;
    case "failed": case "interrupted": g.append(line("M2 2l8 8M10 2l-8 8", "stop")); break;
    case "refused": g.append(line("M1 6h10", "stop")); break;
    case "running": g.append(svg("circle", { cx: 6, cy: 6, r: 4, fill: "none", stroke: "var(--ink)", "stroke-width": 2.4 })); break;
    default: g.append(line("M1 6h10", "soft"));
  }
  return g;
}

export async function api(path, options) {
  const res = await fetch("api/" + path, { credentials: "same-origin", ...options });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw Object.assign(new Error(body.error || "The server answered with status " + res.status), { status: res.status });
  return body;
}

const tip = document.getElementById("tip");

export function showTip(x, y, title, rows) {
  tip.replaceChildren(el("div", {}, title));
  for (const [name, value, colour] of rows) {
    const key = el("span", { class: "key line" });
    if (colour) key.style.background = colour;
    tip.append(el("div", {}, colour ? key : undefined, el("b", {}, value), " " + name));
  }
  tip.hidden = false;
  const box = tip.getBoundingClientRect();
  const left = x + 14 + box.width > innerWidth - 8 ? x - box.width - 14 : x + 14;
  tip.style.left = Math.max(8, left) + "px";
  tip.style.top = Math.max(8, Math.min(y - box.height / 2, innerHeight - box.height - 8)) + "px";
}

export function hideTip() { tip.hidden = true; }
