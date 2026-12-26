// The yard: every team is a track that comes in, every upstream one that goes out.
// Lights are on where a request is on its way right now, and the lamp in front of
// an upstream shows whether it is open for traffic.
import { el, plural, svg } from "./util.js";

const top = 30, maxTeams = 7;
const states = { closed: "clear", open: "stopped", "half-open": "being tested" };

let drawn = "";
let parts = {};

export function yard(root, data) {
  const teams = data.teams.slice(0, maxTeams);
  const width = Math.round(root.clientWidth);
  if (width === 0) return;
  const shape = JSON.stringify([width, teams, data.teams.length, data.upstreams.map((u) => [u.name, Math.min(u.places, 16)])]);
  if (shape !== drawn) {
    draw(root, data, teams, width);
    drawn = shape;
  }
  update(data, teams);
}

function draw(root, data, teams, W) {
  const ups = data.upstreams;
  const rows = Math.max(teams.length, ups.length);
  const small = W < 640, row = small ? 82 : 64;
  const H = rows * row + 10;
  const yOf = (i, n) => top + ((rows - n) * row) / 2 + i * row + 14;
  const mid = top + ((rows - 1) * row) / 2 + 14;
  const half = ((rows - 1) * row) / 2;
  // Where the ladders meet the main line, and where the upstream tracks begin.
  const inX = Math.max(W * (small ? 0.3 : 0.3), (small ? 92 : 170) + half * 0.8);
  const outX = small ? inX + 26 : W * 0.5;
  const slope = small ? 0.35 : 0.8;
  const upX = outX + half * slope + (small ? 8 : 20);

  const g = svg("svg", { viewBox: `0 0 ${W} ${H}`, height: H, role: "img" });
  const title = svg("title");
  g.append(title);
  parts = { title, teams: {}, ups: {} };

  const track = (d) => {
    const lights = svg("path", { class: "lights", d });
    g.append(svg("path", { class: "track", d }));
    return lights;
  };
  const lights = [];
  const main = track(`M${inX} ${mid}H${outX}`);
  lights.push(main);
  parts.main = main;

  teams.forEach((name, i) => {
    const y = yOf(i, teams.length), dx = Math.abs(y - mid) * slope;
    const l = track(`M0 ${y}H${inX - dx}L${inX} ${mid}`);
    lights.push(l);
    const note = svg("text", { x: 0, y: y + 23, class: "note" });
    g.append(svg("text", { x: 0, y: y - 12, class: "name" }, name), note);
    parts.teams[name] = { l, note };
  });
  if (data.teams.length > teams.length) {
    g.append(svg("text", { x: 0, y: H - 2, class: "note" }, `and ${data.teams.length - teams.length} more teams`));
  }

  ups.forEach((u, i) => {
    const y = yOf(i, ups.length), dx = Math.abs(y - mid) * slope;
    const l = track(`M${outX} ${mid}L${outX + dx} ${y}H${W}`);
    lights.push(l);
    const lampX = upX + 6;
    const lamp = svg("circle", { class: "lamp", cx: lampX, cy: y - 21, r: 7 });
    g.append(svg("path", { class: "post", d: `M${lampX} ${y - 14}V${y - 4}` }), lamp);
    g.append(svg("text", { x: lampX + 15, y: y - 14, class: "name" }, u.name));
    // On a phone there is no room beside the name.
    const state = svg("text", { x: W, y: small ? y + 41 : y - 14, class: "note", "text-anchor": "end" });
    const note = svg("text", { x: W, y: y + 23, class: "note", "text-anchor": "end" });
    const shown = Math.min(u.places, small ? 6 : 16), berths = [];
    for (let b = 0; b < shown; b++) {
      const r = svg("rect", { class: "berth", x: upX + b * 13, y: y + 12, width: 9, height: 9 });
      berths.push(r);
      g.append(r);
    }
    g.append(state, note);
    parts.ups[u.name] = { l, lamp, state, note, berths, small };
  });
  // The lights lie on top of all tracks, so a crossing track does not hide them.
  g.append(...lights);
  root.replaceChildren(g);
  if (!data.teams.length) root.append(el("p", { class: "empty" }, "There are no teams in the configuration yet."));
}

function update(data, teams) {
  const running = {}, waiting = {};
  for (const r of data.live) {
    running[r.team] = (running[r.team] || 0) + 1;
    if (!(r.attempts || []).some((a) => a.sent)) waiting[r.team] = (waiting[r.team] || 0) + 1;
  }
  for (const name of teams) {
    const n = running[name] || 0, p = parts.teams[name];
    p.l.classList.toggle("on", n > 0);
    p.note.textContent = n === 0 ? "quiet" : n + " running" + (waiting[name] ? `, ${waiting[name]} of them waiting` : "");
  }
  let any = false;
  const spoken = [];
  for (const u of data.upstreams) {
    const p = parts.ups[u.name];
    any ||= u.used > 0;
    p.l.classList.toggle("on", u.used > 0);
    p.lamp.setAttribute("class", "lamp " + u.state);
    let state = states[u.state];
    if (u.state === "open") state += u.retry_in_ms > 0 ? `, test in ${Math.ceil(u.retry_in_ms / 1000)} s` : ", test with the next request";
    else if (u.cool_ms) state = `${u.cool_model} rests for ${Math.ceil(u.cool_ms / 1000)} s`;
    p.state.textContent = state;
    p.note.textContent = (p.small ? `${u.used} of ${u.places}` : `${u.used} of ${u.places} places`) + (u.waiting ? `, ${u.waiting} waiting` : "");
    const lit = u.used === 0 ? 0 : Math.max(1, Math.round((u.used / u.places) * p.berths.length));
    p.berths.forEach((b, i) => b.classList.toggle("used", i < lit));
    spoken.push(`${u.name} is ${state}, ${u.used} of ${u.places} places used`);
  }
  parts.main.classList.toggle("on", any);
  parts.title.textContent = `${plural(data.live.length, "request")} running. ${spoken.join(". ")}.`;
}
