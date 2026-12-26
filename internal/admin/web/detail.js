import { count, el, mark, money, outcomes, svg, time } from "./util.js";
import { nice } from "./charts.js";

const colours = { ok: "clear", failed: "stop", refused: "stop", interrupted: "stop", running: "ink" };

export function detail(body, r) {
  const attempts = r.attempts || [];
  const usage = r.usage || {};
  const input = (usage.input || 0) + (usage.cache_read || 0) + (usage.cache_write_short || 0) + (usage.cache_write_long || 0);
  const facts = el("dl", { class: "facts" });
  const fact = (name, value) => value && facts.append(el("dt", {}, name), el("dd", {}, value));
  fact("Outcome", el("span", { class: "state" }, mark(r.outcome), outcomes[r.outcome] + (r.status ? `, status ${r.status}` : "")));
  fact("Message", r.message);
  fact("From", `${r.team}, key ${r.key}`);
  fact("Asked for", `${r.route}, ${r.format === "anthropic" ? "Anthropic Messages" : "OpenAI Chat Completions"}${r.stream ? ", streamed" : ""}`);
  fact("Answered by", r.cache ? `${r.model}, ${r.cache === "hit" ? "from the cache" : "together with the same request of somebody else"}` : r.model);
  fact("Time", (r.first ? `${time(r.first)} to the first byte, ` : "") + `${time(r.total)} in all`);
  if (input || usage.output) {
    let tokens = `${count(input)} in, ${count(usage.output || 0)} out`;
    if (usage.cache_read) tokens += `, ${count(usage.cache_read)} of the input from the provider's cache`;
    if (usage.reasoning) tokens += `, ${count(usage.reasoning)} of the output for reasoning`;
    fact("Tokens", tokens);
  }
  fact("Cost", money(r.cost) + (r.estimated ? ", partly an upper bound or an estimate, because a provider did not say" : ""));
  for (const n of r.notes || []) fact("Changed", n);
  fact("Request", r.id);
  fact("At the provider", attempts.filter((a) => a.request_id).map((a) => a.request_id).join(", "));
  body.replaceChildren(facts);

  if (attempts.length) {
    const root = el("div", { id: "timeline" });
    body.append(el("h3", {}, attempts.length === 1 ? "One attempt" : `${attempts.length} attempts`), root);
    requestAnimationFrame(() => timeline(root, r, attempts));
    const rows = attempts.map((a) => el("tr", {},
      el("td", {}, String(a.n)), el("td", {}, a.model), el("td", {}, el("span", { class: "state" }, mark(a.outcome), outcomes[a.outcome])),
      el("td", { class: "n" }, a.sent ? time(Math.max(a.sent - a.start, 1)) : "–"),
      el("td", { class: "n" }, a.first ? time(a.first - a.sent) : "–"),
      el("td", { class: "n" }, a.end ? time(Math.max(a.end - a.start, 1)) : "–"),
      el("td", { class: "n" }, a.reserved ? money(a.reserved) : "–"),
      el("td", { class: "n" }, a.sent ? money(a.cost) + (a.estimated ? " at most" : "") : "–")));
    body.append(el("div", { class: "scroll", tabindex: 0 }, el("table", {}, el("thead", {}, el("tr", {},
      el("th", {}, "No."), el("th", {}, "Model"), el("th", {}, "Outcome"), el("th", { class: "n" }, "Queue"), el("th", { class: "n" }, "First byte"),
      el("th", { class: "n" }, "In all"), el("th", { class: "n" }, "Reserved"), el("th", { class: "n" }, "Cost"))), el("tbody", {}, ...rows))));
  }
  if (r.content) {
    body.append(el("h3", {}, "Stored request"), el("pre", { tabindex: 0 }, r.content.request),
      el("h3", {}, "Stored answer"), el("pre", { tabindex: 0 }, r.content.response || "nothing"));
  }
}

// Every attempt is a track. A thin line is time in the queue, a hollow one is time
// without an answer, and a solid one is the answer on its way. A buffer stop ends
// an attempt that led nowhere, and the points lead to the next one.
function timeline(root, r, attempts) {
  const W = root.clientWidth, row = 62, topY = 26, H = topY + attempts.length * row + 4;
  const total = Math.max(r.total, ...attempts.map((a) => a.end || 0), 1);
  const ticks = nice(total / 1.05).filter((t) => t <= total);
  const X = (us) => 2 + ((W - 14) * us) / total;
  const g = svg("svg", { viewBox: `0 0 ${W} ${H}`, height: H, role: "img", "aria-label": "Timeline of the attempts. The table below has the same numbers." });
  ticks.forEach((t, i) => {
    g.append(svg("path", { class: "grid", d: `M${X(t)} 18V${H}` }));
    if (i === 0 || X(t) < W - 50) g.append(svg("text", { class: "axis", x: X(t), y: 12, "text-anchor": i === 0 ? "start" : "middle" }, t === 0 ? "0" : time(t)));
  });
  attempts.forEach((a, i) => {
    const y = topY + i * row + 32;
    const end = a.end || r.total, sent = a.sent || end, first = a.first || end;
    const x0 = X(a.start), x1 = X(sent), x2 = X(first), x3 = Math.max(X(end), x0 + 3);
    const colour = `var(--${colours[a.outcome] || "soft"})`;
    const passed = a.outcome === "skipped";
    if (i > 0 && attempts[i - 1].outcome !== "skipped") {
      // From the track above, at the time when this attempt began.
      g.append(svg("path", { d: `M${Math.max(x0 - 16, 2)} ${y - row}L${x0} ${y}`, stroke: "var(--soft)", "stroke-width": 1.5, fill: "none" }));
    }
    if (!passed) g.append(svg("path", { d: `M${x0} ${y}H${x1}`, stroke: colour, "stroke-width": 2 }));
    if (x2 > x1) {
      g.append(svg("path", { d: `M${x1} ${y}H${Math.min(x2, x3)}`, stroke: colour, "stroke-width": 9 }),
        svg("path", { d: `M${x1 + 1.5} ${y}H${Math.min(x2, x3) - 1.5}`, stroke: "var(--panel)", "stroke-width": 5 }));
    }
    if (a.first) g.append(svg("path", { d: `M${x2} ${y}H${x3}`, stroke: colour, "stroke-width": 9 }));
    if (a.outcome !== "ok" && a.outcome !== "running" && !passed) {
      g.append(svg("path", { d: `M${x3} ${y - 9}V${y + 9}`, stroke: colour, "stroke-width": 4 }));
    }
    const kind = { first: "", retry: "again: ", failover: "next: ", hedge: "in parallel: " }[a.kind] ?? "";
    const label = svg("text", { x: 0, y: y - 13 }, svg("tspan", { class: "name" }, kind + a.model), ` ${outcomes[a.outcome]}${a.message ? ": " + a.message : ""}`);
    g.append(label);
  });
  root.replaceChildren(g);
  // Shorten what does not fit. The table and the facts have the whole text.
  for (const t of g.querySelectorAll("text:not(.axis)")) {
    const rest = t.lastChild;
    let s = rest.textContent, cut = false;
    while (t.getComputedTextLength() > W - 4 && s.length > 4) {
      s = s.slice(0, Math.floor(s.length * 0.93));
      rest.textContent = s + "…";
      cut = true;
    }
    if (cut) t.append(svg("title", {}, attempts[[...g.querySelectorAll("text:not(.axis)")].indexOf(t)].message || ""));
  }
}
