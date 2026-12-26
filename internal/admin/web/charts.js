import { clock, count, el, hideTip, showTip, svg } from "./util.js";

const pad = { left: 52, right: 10, top: 10, bottom: 24 };

// nice returns round values for an axis from 0 to at least max.
export function nice(max) {
  if (!(max > 0)) return [0, 1];
  const raw = max / 3, power = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * power).find((s) => s >= raw * 0.999);
  const out = [];
  for (let v = 0; v < max + step * 0.999; v += step) out.push(v);
  return out;
}

// frame draws what all charts have in common: axis, legend, crosshair and table.
function frame(root, { from, step, n, max, format, axis, height, series, table, label, draw }) {
  const W = Math.max(Math.round(root.clientWidth), 200), H = height;
  const ticks = nice(max), high = ticks[ticks.length - 1];
  const x0 = pad.left, x1 = W - pad.right, y0 = H - pad.bottom, y1 = pad.top;
  const X = (i) => x0 + ((x1 - x0) * i) / n, Y = (v) => y0 - ((y0 - y1) * v) / high;
  const g = svg("svg", { viewBox: `0 0 ${W} ${H}`, height: H, tabindex: 0, role: "img", "aria-label": label });
  for (const t of ticks) {
    g.append(svg("path", { class: "grid", d: `M${x0} ${Math.round(Y(t)) + 0.5}H${x1}` }));
    g.append(svg("text", { x: x0 - 8, y: Y(t) + 4.5, "text-anchor": "end" }, (axis ?? format)(t)));
  }
  const when = (i) => clock(Date.parse(from) + i * step * 1000, step);
  const labels = Math.max(2, Math.min(6, Math.floor((x1 - x0) / 110)));
  for (let k = 0; k < labels; k++) {
    const i = Math.round((k * (n - 1)) / (labels - 1));
    g.append(svg("text", { x: X(i + 0.5), y: H - 5, "text-anchor": k === 0 ? "start" : k === labels - 1 ? "end" : "middle" }, when(i)));
  }
  draw(g, X, Y, (x1 - x0) / n);

  const cross = svg("path", { class: "cross", d: "" });
  g.append(cross);
  let at = -1;
  const point = (i, cx, cy) => {
    at = Math.max(0, Math.min(n - 1, i));
    const x = Math.round(X(at + 0.5)) + 0.5, box = g.getBoundingClientRect();
    cross.setAttribute("d", `M${x} ${y1}V${y0}`);
    showTip(cx ?? box.left + (x / W) * box.width, cy ?? box.top + box.height / 2, when(at),
      series.map((s) => [s.name, s.format ? s.format(s.values[at]) : format(s.values[at]), s.colour]));
  };
  const leave = () => { cross.setAttribute("d", ""); hideTip(); };
  g.addEventListener("pointermove", (e) => {
    const box = g.getBoundingClientRect();
    point(Math.floor((((e.clientX - box.left) / box.width) * W - x0) / ((x1 - x0) / n)), e.clientX, e.clientY);
  });
  g.addEventListener("pointerleave", leave);
  g.addEventListener("blur", leave);
  g.addEventListener("focus", () => { if (g.matches(":focus-visible")) point(n - 1); });
  g.addEventListener("keydown", (e) => {
    const move = { ArrowLeft: at - 1, ArrowRight: at + 1, Home: 0, End: n - 1 }[e.key];
    if (move !== undefined) { e.preventDefault(); point(move); }
    if (e.key === "Escape") leave();
  });

  const legend = el("ul", { class: "legend" });
  for (const s of series) {
    const key = el("span", { class: "key" + (s.line ? " line" : "") });
    key.style.background = s.colour;
    legend.append(el("li", {}, key, s.name));
  }

  const open = root.querySelector("details")?.open;
  const details = el("details", { open });
  details.append(el("summary", {}, "Show as a table"));
  const fill = () => {
    if (!details.open || details.children.length > 1) return;
    const body = el("tbody");
    for (let i = n - 1; i >= 0; i--) {
      body.append(el("tr", {}, el("td", {}, when(i)), ...series.map((s) => el("td", { class: "n" }, s.format ? s.format(s.values[i]) : format(s.values[i])))));
    }
    details.append(el("div", { class: "scroll", tabindex: 0 }, el("table", {},
      el("thead", {}, el("tr", {}, el("th", {}, "From"), ...series.map((s) => el("th", { class: "n" }, s.name)))), body)));
  };
  details.addEventListener("toggle", fill);
  fill();

  const focused = root.contains(document.activeElement) && document.activeElement.tagName === "svg";
  root.replaceChildren(g, legend, details);
  if (focused) g.focus({ preventScroll: true });
}

export function columns(root, opts) {
  const n = opts.series[0]?.values.length ?? 0;
  const sums = Array.from({ length: n }, (_, i) => opts.series.reduce((a, s) => a + s.values[i], 0));
  if (!sums.some((v) => v > 0)) return empty(root, opts.nothing);
  frame(root, {
    ...opts, n, max: Math.max(...sums),
    draw(g, X, Y, slot) {
      const w = Math.min(24, Math.max(slot - 2, 1));
      for (let i = 0; i < n; i++) {
        let below = 0;
        const x = X(i) + (slot - w) / 2;
        const last = opts.series.findLastIndex((s) => s.values[i] > 0);
        opts.series.forEach((s, k) => {
          const v = s.values[i];
          if (!(v > 0)) return;
          const bottom = Y(below), y = Y(below + v), gap = below > 0 ? 2 : 0;
          below += v;
          const h = Math.max(bottom - gap - y, k === last ? 1 : 0);
          if (h <= 0) return;
          const r = k === last ? Math.min(3, w / 2, h) : 0;
          g.append(svg("path", { fill: s.colour, d: `M${x} ${y + h}V${y + r}q0 ${-r} ${r} ${-r}h${w - 2 * r}q${r} 0 ${r} ${r}V${y + h}z` }));
        });
      }
    },
  });
}

export function lines(root, opts) {
  const n = opts.series[0].values.length;
  const max = Math.max(...opts.series.flatMap((s) => s.values));
  if (!(max > 0)) return empty(root, opts.nothing);
  frame(root, {
    ...opts, n, max,
    draw(g, X, Y) {
      for (const s of opts.series) {
        // A time without requests has no latency, so the line has a gap there.
        let d = "", pen = false;
        s.values.forEach((v, i) => {
          if (v > 0) {
            const alone = !pen && !(s.values[i + 1] > 0);
            d += `${pen ? "L" : "M"}${X(i + 0.5)} ${Y(v)}${alone ? "h0.01" : ""}`;
          }
          pen = v > 0;
        });
        g.append(svg("path", { d, fill: "none", stroke: s.colour, "stroke-width": 2, "stroke-linejoin": "round", "stroke-linecap": "round" }));
      }
    },
  });
}

function empty(root, text) {
  root.replaceChildren(el("p", { class: "empty" }, text));
}

// A name keeps its colour as long as the page is open, whatever is filtered.
const slots = {};
export function colour(dimension, name) {
  const taken = (slots[dimension] ??= new Map());
  if (!taken.has(name)) taken.set(name, taken.size + 1);
  const slot = taken.get(name);
  return slot <= 5 ? `var(--s${slot})` : null; // the sixth is part of "others"
}

export { count };
