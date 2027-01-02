// What the party queue's pages share: asking band3 (POST /party/api, whose
// calls are src/Party/party_api.h's), drawing songs and who plays them, and
// the songs' search. Text from people and songs only ever goes in as text.
// The guests' page is also on band3's server, for phones anywhere (band3-party
// in the band3-rooms repository, which keeps a copy of this file): ONLINE below.
"use strict";

const $ = (id) => document.getElementById(id);
const PARTS = ["guitar", "bass", "drums", "keys", "vocals", "harm2", "harm3"];
const PART_NAMES = {guitar: "Guitar", bass: "Bass", drums: "Drums", keys: "Keys", vocals: "Vocals",
                    harm2: "Harmony 2", harm3: "Harmony 3"};
const TIERS = ["Warmup", "Apprentice", "Solid", "Moderate", "Challenging", "Nightmare", "Impossible"];
const DIFFICULTIES = ["easy", "medium", "hard", "expert"];
const capital = (text) => text ? text[0].toUpperCase() + text.slice(1) : "";
const singing = (part) => part === "vocals" || part.startsWith("harm");

function el(tag, className, text) {
  const e = document.createElement(tag);
  if (className) e.className = className;
  if (text !== undefined) e.textContent = text;
  return e;
}
function button(text, className, onclick) {
  const b = el("button", className, text);
  b.type = "button";
  b.onclick = onclick;
  return b;
}

// on band3's server, at /p/<the party's code>
const ONLINE = /^\/p(\/|$)/.test(location.pathname);
let code = ONLINE ? location.pathname.slice(3).toUpperCase() : "";

// this phone's, kept if the browser lets it. Who you are is for one party: the
// server has many.
const memory = {};
const kept = {
  key(key) { return "band3.party." + key + (ONLINE && key === "me" ? "." + code : ""); },
  get(key) {
    key = this.key(key);
    try { return localStorage.getItem(key) || memory[key] || ""; } catch (e) { return memory[key] || ""; }
  },
  set(key, value) {
    key = this.key(key);
    memory[key] = value;
    try { localStorage.setItem(key, value); } catch (e) {}
  },
};
// brought from the party's page online, to go on as the same guest here
if (!ONLINE && /^#me=[0-9a-f]{32}$/.test(location.hash)) {
  kept.set("me", location.hash.slice(4));
  history.replaceState(null, "", location.pathname);
}

function time(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return Math.floor(s / 60) + ":" + String(s % 60).padStart(2, "0");
}

let toastTimer = 0;
function toast(text) {
  let t = $("toast");
  if (!t) {
    t = el("div");
    t.id = "toast";
    t.setAttribute("role", "status");
  }
  // over an open sheet, which is above everything else
  (document.querySelector("dialog[open]") || document.body).append(t);
  t.textContent = text;
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.remove(); }, 4500);
}

// ---- band3

let state = null;
let onState = () => {};
let onOffline = () => {};
let misses = 0;
let asked = 0, shown = 0;  // an answer that comes late doesn't undo a newer one

async function ask(what, args) {
  if (ONLINE) return askOnline(what, args);
  const mine = ++asked;
  let reply;
  try {
    const response = await fetch("/party/api", {
      method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({...args, do: what, me: kept.get("me"), host: kept.get("host")}),
    });
    if (response.status === 404) throw new Error("off");
    reply = await response.json();
  } catch (e) {
    misses++;
    onOffline(misses, e.message === "off");
    return {ok: false, error: "Can't reach the game. Check that you're on the same Wi-Fi."};
  }
  if (misses) onOffline(0, false);
  misses = 0;
  if (mine > shown && reply.state) {
    shown = mine;
    state = reply.state;
    onState();
  }
  return reply;
}
// for a button: says why when it couldn't
async function act(what, args, done) {
  const reply = await ask(what, args);
  if (!reply.ok) toast(reply.error || "Something went wrong. Try again.");
  else if (done) toast(done);
  // what it did in the game shows a moment later
  if (reply.ok && !ONLINE) setTimeout(() => ask("state"), 700);
  return reply.ok ? reply : null;
}
function follow() {
  if (ONLINE) return followOnline();
  const again = async () => {
    if (!document.hidden) await ask("state");
    setTimeout(again, 2000);
  };
  document.addEventListener("visibilitychange", () => { if (!document.hidden) ask("state"); });
  again();
}

// ---- band3, by way of the server: it answers when something has changed

let onOver = () => {};  // no such party, or not any more
let seq = 0;            // of what's shown
let since = 0;          // when the song was where the state says
let waiting = null;     // the request that's waiting for news

// what the server sends is everyone's part and this guest's own
function take(reply) {
  if (reply.code && reply.code !== code) {
    // the host made a new code, and guests come along
    const me = kept.get("me");
    kept.set("me", "");
    code = reply.code;
    kept.set("me", me);
    history.replaceState(null, "", "/p/" + code);
  }
  if (!reply.shared || reply.seq < seq) return;
  seq = reply.seq;
  since = Date.now() - reply.age;
  const mine = reply.mine || {me: null, yields: []};
  state = {...reply.shared, host: false, me: mine.me, away: reply.away, push: reply.push || ""};
  for (const [id, part] of mine.yields) {
    for (const e of state.queue) if (e.id === id) for (const s of e.slots) if (s.part === part) s.yields = true;
  }
  state.game.from_ms = state.game.position_ms;
  onward();
}
// the song goes on without the server having to say so
function onward() {
  const g = state.game;
  if (g.in_song && !g.paused && !state.away && g.from_ms >= 0) g.position_ms = Math.min(g.length_ms, g.from_ms + Date.now() - since);
  onState();
}
function post(what, body, signal) {
  return fetch("/p/api/" + code + "/" + what, {
    method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(body), signal,
  });
}
async function askOnline(what, args) {
  if (what === "state") return {ok: true};  // it's on its way as it is
  let reply;
  try {
    const response = await post("call", {...args, do: what, me: kept.get("me")}, AbortSignal.timeout ? AbortSignal.timeout(20000) : undefined);
    reply = await response.json();
    if (response.status === 404) onOver();
  } catch (e) {
    return {ok: false, error: "Can't reach the party. Check your connection."};
  }
  if (reply.token) {
    kept.set("me", reply.token);
    if (waiting) waiting.abort();  // it was for someone without a name
  }
  take(reply);
  return reply;
}
async function followOnline() {
  if (!/^[A-Z2-9]{8}$/.test(code)) return onOver();
  document.addEventListener("visibilitychange", () => { if (!document.hidden && waiting) waiting.abort(); });
  addEventListener("online", () => { if (waiting) waiting.abort(); });
  setInterval(() => { if (state && !document.hidden) onward(); }, 2000);
  for (let missed = 0; ;) {
    if (document.hidden) await new Promise((go) => document.addEventListener("visibilitychange", go, {once: true}));
    const me = kept.get("me"), mine = waiting = new AbortController();
    // it answers within a minute, unless the connection is dead
    const dead = setTimeout(() => mine.abort(), 65000);
    let pause = 0;
    try {
      const response = await post("wait", {me, since: seq}, mine.signal);
      if (response.status === 404) return onOver();
      const reply = await response.json();
      if (!response.ok) throw Object.assign(new Error(), {why: reply.error});
      if (me === kept.get("me")) take(reply);
      if (missed) onOffline(missed = 0, false);
      // never round and round
      pause = 200;
    } catch (e) {
      if (!mine.signal.aborted) {
        // the server's own words, when it's there to have some
        onOffline(e.why ? missed = Math.max(2, missed + 1) : ++missed, false, e.why);
        pause = Math.min(15000, 1000 * 2 ** missed);
      }
    }
    clearTimeout(dead);
    waiting = null;
    if (pause) await new Promise((go) => setTimeout(go, pause));
  }
}

// ---- sheets

function sheet(build) {
  const d = el("dialog");
  const close = () => d.close();
  d.onclose = () => d.remove();
  d.onclick = (e) => { if (e.target === d) close(); };
  build(d, close);
  document.body.append(d);
  d.showModal();
  return d;
}
function confirmSheet(title, text, yes, go, danger) {
  sheet((d, close) => {
    d.append(el("h2", "", title), el("p", "muted", text));
    const actions = el("div", "actions");
    actions.append(button(yes, danger ? "danger" : "", () => { close(); go(); }), button("Cancel", "plain", close));
    d.append(actions);
  });
}

// ---- instruments

// the game's own icons: [column, row] in a 4 by 4 sheet
const GAME_ICONS = "/game_asset/milo_texture?milo=ui/track/gen/track_shared.milo_xbox&name=rb3_icons.bmp";
// the server has nothing of the game's: these are drawn, in the same places
const MIC = '<g transform="rotate(38 32 32)"><circle cx="32" cy="20" r="9"/><path d="M25 31h14l-3 23h-8z"/></g>';
const DRAWN = {
  "0 0": '<g transform="rotate(42 32 32)"><path d="M24 38c-4 3-4 12 0 15 4 3 12 3 16 0 4-3 4-12 0-15-3-2-3-5-1-8h-4V9h-6v21h-4c2 3 2 6-1 8z"/><path d="M26 6h12v5H26zM22 7h4M38 7h4M22 11h4M38 11h4" stroke="#fff" stroke-width="2"/></g>',
  "1 0": '<g transform="rotate(42 32 32)"><circle cx="32" cy="44" r="12"/><circle cx="32" cy="31" r="8"/><path d="M30 10h4v24h-4zM27 5h10v8H27z"/><circle cx="32" cy="40" r="4" fill="#0a1030"/></g>',
  "2 0": '<path d="M14 30v14c0 5 8 9 18 9s18-4 18-9V30c0 5-8 9-18 9s-18-4-18-9z"/><ellipse cx="32" cy="29" rx="18" ry="8"/><path d="M12 11l18 15M52 11L34 26" stroke="#fff" stroke-width="3.5" stroke-linecap="round"/>',
  "3 0": '<path d="M9 19h46v27H9z"/><path d="M18.200 19v27M27.400 19v27M36.600 19v27M45.800 19v27" stroke="#0a1030" stroke-width="2"/><path d="M15 19h6v15h-6zM24.500 19h6v15h-6zM42.500 19h6v15h-6z" fill="#0a1030"/>',
  "0 2": MIC,
  "2 2": '<g transform="translate(-9 4) scale(.86)">' + MIC + '</g><g transform="translate(17 4) scale(.86)">' + MIC + '</g>',
};
const drawnIcons = () => "data:image/svg+xml," + encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" width="256" height="256" fill="#fff">' +
    Object.entries(DRAWN).map(([at, shape]) => {
      const [x, y] = at.split(" ");
      return '<svg x="' + x * 64 + '" y="' + y * 64 + '" width="64" height="64" viewBox="-4 -4 72 72">' + shape + '</svg>';
    }).join("") + '</svg>');
const ICON_SHEET = ONLINE ? drawnIcons() : GAME_ICONS;
const ICONS = {bass: [0, 0], guitar: [1, 0], drums: [2, 0], keys: [3, 0], vocals: [0, 2], harm2: [2, 2], harm3: [2, 2]};
function loadIcons() {
  const sheet = new Image();
  sheet.onload = () => document.documentElement.style.setProperty("--icons", 'url("' + ICON_SHEET + '")');
  // the game can be too busy to read it
  sheet.onerror = () => setTimeout(loadIcons, 3000);
  sheet.src = ICON_SHEET;
}
loadIcons();
function icon(part) {
  const i = el("span", "ico");
  i.setAttribute("aria-hidden", "true");
  const [column, row] = ICONS[part];
  i.style.backgroundPosition = column * 100 / 3 + "% " + row * 100 / 3 + "%";
  return i;
}

// ---- songs

function art(shortname) {
  const box = el("div", "art");
  if (ONLINE) {
    // the album art is the game's too: a color of the song's own
    let hue = 7;
    for (const c of shortname) hue = (hue * 31 + c.charCodeAt(0)) % 360;
    box.style.background = "linear-gradient(135deg, hsl(" + hue + " 45% 46%), hsl(" + (hue + 50) + " 50% 24%))";
    return box;
  }
  const img = el("img");
  img.alt = "";
  img.loading = "lazy";
  img.onerror = () => img.remove();
  img.src = "/album_art?shortname=" + encodeURIComponent(shortname);
  box.append(img);
  return box;
}
function info(title, sub) {
  const i = el("div", "info");
  i.append(el("div", "title", title), el("div", "sub", sub));
  return i;
}
function meters(tiers) {
  const m = el("div", "meters");
  PARTS.forEach((part, i) => {
    if (part.startsWith("harm")) return;
    // one it hasn't got keeps its place, so the instruments line up down the list
    if (tiers[i] < 0) {
      const none = el("span", "meter none");
      none.append(icon(part));
      m.append(none);
      return;
    }
    const one = el("span", "meter");
    one.title = PART_NAMES[part] + ": " + TIERS[tiers[i]];
    one.setAttribute("role", "img");
    one.setAttribute("aria-label", one.title);
    const dots = el("span", tiers[i] === 6 ? "dots devil" : "dots");
    for (let n = 1; n <= 5; n++) dots.append(el("i", tiers[i] >= n ? "on" : ""));
    one.append(icon(part), dots);
    m.append(one);
  });
  return m;
}
// a taken or free part; `tag` "span" for one that can't be pressed
function chip(part, name, className, onclick, difficulty) {
  const c = el(onclick ? "button" : "span", "chip part " + (className || ""));
  if (onclick) {
    c.type = "button";
    c.onclick = onclick;
  }
  c.append(icon(part), el("span", "", PART_NAMES[part] + (difficulty ? " · " + difficulty : "")), el("b", "", name));
  return c;
}

// easy to expert; `pick` gets the one pressed
function difficultyPicker(now, pick) {
  const row = el("div", "levels");
  const all = DIFFICULTIES.map((d) => {
    const b = button(capital(d), "chip", () => {
      for (const o of all) o.setAttribute("aria-pressed", o === b);
      pick(d);
    });
    b.setAttribute("aria-pressed", d === now);
    return b;
  });
  row.append(...all);
  return row;
}

// how long until each song in the queue, in ms: what's left of this one, then
// each song and the minute between them
const BETWEEN = 60000;
function waits() {
  let at = 0;
  if (state.game.in_song) at = Math.max(0, state.game.length_ms - Math.max(0, state.game.position_ms)) + BETWEEN;
  return state.queue.map((e) => {
    const wait = at;
    if (e.aside) return wait;
    at += (e.length_ms || 210000) + BETWEEN;
    return wait;
  });
}
function about(ms) {
  const minutes = Math.round(ms / 60000);
  if (minutes < 1) return "any moment";
  if (minutes < 60) return "about " + minutes + " min";
  return "about " + Math.floor(minutes / 60) + " h" + (minutes % 60 ? " " + (minutes % 60) + " min" : "");
}

let songs = [];
let songsVersion = 0;
async function loadSongs() {
  if (!state || !state.catalog || state.catalog === songsVersion) return false;
  const version = state.catalog;
  try {
    const reply = await (await fetch(ONLINE ? "/p/api/" + code + "/songs?v=" + version : "/party/songs?v=" + version)).json();
    // without any it isn't there yet, and is asked for again
    const list = reply.songs.map(([id, title, artist, genre, year, length, tiers]) => ({
      id, title, artist, genre, year, length, tiers, find: plain(title + " " + artist),
    }));
    songs = list.sort((a, b) => sortKey(a.title).localeCompare(sortKey(b.title)));
    songsVersion = ONLINE ? version : reply.version;
    return true;
  } catch (e) {
    return false;
  }
}
function plain(text) {
  return text.normalize("NFD").replace(/[\u0300-\u036f]/g, "").toLowerCase().replace(/['’.,!?()"-]/g, " ").replace(/\s+/g, " ");
}
// 1980 for 1984; 0 for a song without a year
const decadeOf = (song) => song.year > 1900 ? song.year - song.year % 10 : 0;
const sortKey = (title) => title.replace(/^(the|a|an) /i, "");

// the search box, the filters and the songs, in `root`; `pick` gets the one
// pressed, or a surprise and what finds another
function songSearch(root, pick) {
  const search = el("input", "grow");
  search.type = "search";
  search.placeholder = "Song or artist";
  search.setAttribute("aria-label", "Search songs or artists");
  search.autocomplete = "off";
  const part = el("select");
  part.setAttribute("aria-label", "Instrument");
  part.append(new Option("Any part", ""));
  const hardest = el("select");
  hardest.setAttribute("aria-label", "Maximum difficulty");
  hardest.append(new Option("Any difficulty", ""));
  TIERS.forEach((name, i) => { if (i < 6) hardest.append(new Option("Up to " + name.toLowerCase(), i)); });
  const genre = el("select");
  genre.setAttribute("aria-label", "Genre");
  const decade = el("select");
  decade.setAttribute("aria-label", "Decade");
  const surprise = button("Surprise me", "plain", () => {
    const all = found();
    // not one that's been asked for, while there are others
    const asked = new Set([...state.queue, ...state.history].map((e) => e.song));
    if (state.current) asked.add(state.current.song);
    const fresh = all.filter((s) => !asked.has(s.id) && s !== surprised);
    const from = fresh.length ? fresh : all;
    if (!from.length) return toast(songs.length ? "No songs match. Try fewer filters." : "The songs are still loading.");
    surprised = from[Math.floor(Math.random() * from.length)];
    pick(surprised, surprise.onclick);
  });
  let surprised = null;
  const sort = el("select");
  sort.setAttribute("aria-label", "Sort by");
  sort.append(new Option("By title", "title"), new Option("By artist", "artist"), new Option("Newest first", "year"));
  const count = el("div", "muted");
  count.setAttribute("role", "status");
  const list = el("ul");
  const more = button("Show more", "plain", () => { limit += 100; draw(); });
  let limit = 60;

  const row = el("div", "row"), row2 = el("div", "row"), row3 = el("div", "row found");
  const row4 = el("div", "row");
  row.append(search, surprise);
  row2.append(part, hardest);
  row4.append(genre, decade);
  row3.append(count, sort);
  root.replaceChildren(row, row2, row4, row3, list, more);

  function found() {
    const words = plain(search.value).split(" ").filter(Boolean);
    const cap = hardest.value === "" ? 6 : Number(hardest.value);
    const at = PARTS.indexOf(part.value);
    return songs.filter((s) => words.every((w) => s.find.includes(w)) &&
                               (at < 0 || (s.tiers[at] >= 0 && s.tiers[at] <= cap)) &&
                               (!genre.value || s.genre === genre.value) &&
                               (!decade.value || decadeOf(s) === Number(decade.value)));
  }
  function draw() {
    hardest.disabled = !part.value;
    const all = found();
    if (sort.value === "artist") all.sort((a, b) => sortKey(a.artist).localeCompare(sortKey(b.artist)));
    if (sort.value === "year") all.sort((a, b) => b.year - a.year);
    const queued = new Set(state ? state.queue.map((e) => e.song) : []);
    const played = new Set(state ? state.history.map((e) => e.song) : []);
    count.textContent = !songs.length ? "Loading songs…" :
        all.length + (all.length === 1 ? " song" : " songs");
    list.replaceChildren(...all.slice(0, limit).map((s) => {
      const li = el("li");
      const b = button("", "song pick", () => pick(s));
      const i = info(s.title, s.artist);
      i.append(meters(s.tiers));
      b.append(art(s.id), i, el("div", "end", queued.has(s.id) ? "In the queue" : played.has(s.id) ? "Played" : time(s.length * 1000)));
      li.append(b);
      return li;
    }));
    more.hidden = all.length <= limit;
  }
  function parts() {
    const had = part.value;
    const there = state ? state.rules.parts.filter((p) => !p.startsWith("harm")) : [];
    part.replaceChildren(new Option("Any part", ""), ...there.map((p) => new Option("With " + p, p)));
    part.value = there.includes(had) ? had : "";
  }
  // the genres and decades there are songs of, keeping the ones chosen
  function kinds() {
    const fill = (select, any, options) => {
      const had = select.value;
      select.replaceChildren(new Option(any, ""), ...options.map(([text, value]) => new Option(text, value)));
      select.value = options.some(([, value]) => String(value) === had) ? had : "";
    };
    fill(genre, "Any genre", [...new Set(songs.map((s) => s.genre).filter(Boolean))].sort((a, b) => a.localeCompare(b)).map((g) => [g, g]));
    fill(decade, "Any decade", [...new Set(songs.map(decadeOf).filter(Boolean))].sort((a, b) => b - a).map((d) => [d + "s", d]));
  }
  let kindsOf = -1;
  let drawn = "";
  search.oninput = () => { limit = 60; draw(); };
  for (const s of [part, hardest, genre, decade, sort]) s.onchange = () => { limit = 60; draw(); };
  return {
    // when the songs, the rules or the queue have changed
    update() {
      const now = JSON.stringify([songsVersion, state.rules.parts, state.queue.map((e) => e.song), state.history.map((e) => e.song)]);
      if (now === drawn) return;
      drawn = now;
      parts();
      if (kindsOf !== songsVersion) kinds();
      kindsOf = songsVersion;
      draw();
    },
    search,
  };
}

// chips to choose what someone plays on `tiers`' song: an instrument, a vocal
// part, or one of each. `chosen` is a Set it keeps up to date.
function partPicker(tiers, chosen, there, changed) {
  const chips = el("div", "chips"), all = [];
  PARTS.forEach((part, i) => {
    if (tiers[i] < 0 || !there.includes(part)) return;
    const c = chip(part, TIERS[tiers[i]], "", () => {
      if (chosen.has(part)) chosen.delete(part);
      else {
        for (const other of [...chosen]) if (singing(other) === singing(part)) chosen.delete(other);
        chosen.add(part);
      }
      for (const [p, e] of all) e.setAttribute("aria-pressed", chosen.has(p));
      if (changed) changed();
    });
    c.setAttribute("aria-pressed", chosen.has(part));
    all.push([part, c]);
    chips.append(c);
  });
  return chips;
}
