/* redis-lab explorer — vanilla ES2020, no dependencies. */
'use strict';

const $  = (sel) => document.querySelector(sel);
const $$ = (sel) => Array.from(document.querySelectorAll(sel));

const state = {
  keys: [],
  cursor: '0',
  done: false,
  selected: null,
  history: [],
  historyAt: -1,
  samples: [],       // { ts, ops, mem } for the dashboard sparklines
  pollTimer: null,
};

/* ── transport ─────────────────────────────────────────────────── */

async function api(path, options = {}) {
  const res = await fetch(path, {
    headers: { 'Content-Type': 'application/json' },
    ...options,
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error(body.error || `${res.status} ${res.statusText}`);
    err.status = res.status;
    throw err;
  }
  return body;
}

let toastTimer;
function toast(message) {
  const el = $('#toast');
  el.textContent = message;
  el.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.hidden = true; }, 4200);
}

/* ── formatting ────────────────────────────────────────────────── */

function fmtTTL(seconds) {
  if (seconds === -1) return 'no expiry';
  if (seconds < 0) return '—';
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`;
  return `${Math.floor(seconds / 86400)}d`;
}

function fmtBytes(n) {
  if (!n) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1);
  return `${(n / 1024 ** i).toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
}

function fmtNum(n) {
  return Number(n || 0).toLocaleString();
}

function fmtUptime(seconds) {
  const d = Math.floor(seconds / 86400);
  const h = Math.floor((seconds % 86400) / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (d) return `${d}d ${h}h`;
  if (h) return `${h}h ${m}m`;
  return `${m}m`;
}

// Build DOM instead of interpolating HTML: key names and values are server
// data and must never be parsed as markup.
function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === 'class') node.className = v;
    else if (k === 'dataset') Object.assign(node.dataset, v);
    else if (k.startsWith('on')) node.addEventListener(k.slice(2), v);
    else if (v !== null && v !== undefined) node.setAttribute(k, v);
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

/* ── connection banner ─────────────────────────────────────────── */

async function refreshHealth() {
  try {
    const h = await api('/api/health');
    $('#conn-dot').className = 'dot up';
    $('#conn-addr').textContent = `${h.addr} · db${h.db}`;
    $('#conn-mode').textContent = h.mode;
    $('#conn-latency').textContent = `${h.latency_ms.toFixed(2)} ms`;
  } catch (err) {
    $('#conn-dot').className = 'dot down';
    $('#conn-addr').textContent = 'unreachable';
    $('#conn-mode').textContent = '';
    $('#conn-latency').textContent = err.message;
  }
}

/* ── key browser ───────────────────────────────────────────────── */

async function loadKeys({ reset = false } = {}) {
  if (reset) {
    state.keys = [];
    state.cursor = '0';
    state.done = false;
  }
  const params = new URLSearchParams({ cursor: state.cursor, count: '100' });
  const match = $('#filter-match').value.trim();
  const type = $('#filter-type').value;
  if (match) params.set('match', match);
  if (type) params.set('type', type);

  try {
    const page = await api(`/api/keys?${params}`);
    state.keys.push(...page.keys);
    state.cursor = page.cursor;
    state.done = page.done;
    renderKeys();
  } catch (err) {
    toast(`Could not list keys: ${err.message}`);
  }
}

function renderKeys() {
  const list = $('#keylist');
  list.replaceChildren();

  if (state.keys.length === 0) {
    // "no match" is only true when a filter is actually narrowing the scan;
    // an empty keyspace also finishes its scan and must not blame the filter.
    const filtering = $('#filter-match').value.trim() !== '' || $('#filter-type').value !== '';
    list.append(el('div', { class: 'empty' },
      el('h2', {}, filtering ? 'No matches' : 'Keyspace is empty'),
      el('p', {}, filtering
        ? 'No keys match this pattern or type.'
        : 'This database holds no keys yet.')));
  }

  for (const k of state.keys) {
    const row = el('div', {
      class: 'keyrow' + (k.key === state.selected ? ' selected' : ''),
      onclick: () => selectKey(k.key),
      title: k.key,
    },
      el('span', { class: `type ${k.type}` }, k.type),
      el('span', { class: 'name' }, k.key),
      el('span', { class: 'meta' }, k.ttl === -1 ? '' : fmtTTL(k.ttl)),
    );
    list.append(row);
  }

  $('#key-count').textContent =
    `${state.keys.length} key${state.keys.length === 1 ? '' : 's'}${state.done ? '' : ' (partial)'}`;
  $('#load-more').hidden = state.done;
}

async function selectKey(key) {
  state.selected = key;
  renderKeys();
  try {
    renderDetail(await api(`/api/key?key=${encodeURIComponent(key)}&limit=500`));
  } catch (err) {
    toast(`Could not read ${key}: ${err.message}`);
  }
}

function renderDetail(kv) {
  const pane = $('#detail');
  pane.replaceChildren();

  const facts = el('div', { class: 'facts' },
    fact('type', kv.type),
    fact('ttl', fmtTTL(kv.ttl)),
    kv.encoding ? fact('encoding', kv.encoding) : null,
    fact(kv.type === 'string' ? 'bytes' : 'items', fmtNum(kv.size)),
  );

  pane.append(el('div', { class: 'detail-head' },
    el('div', { style: 'flex:1 1 auto; min-width:0' },
      el('h2', {}, kv.key),
      facts),
    el('button', {
      class: 'mini',
      onclick: () => selectKey(kv.key),
    }, 'Reload'),
    el('button', {
      class: 'mini danger',
      onclick: () => deleteKey(kv.key),
    }, 'Delete'),
  ));

  pane.append(renderValue(kv));

  if (kv.truncated) {
    pane.append(el('p', { class: 'note' },
      `Showing the first 500 of ${fmtNum(kv.size)} elements.`));
  }
}

function fact(label, value) {
  return el('span', { class: 'fact' }, `${label} `, el('b', {}, String(value)));
}

function renderValue(kv) {
  switch (kv.type) {
    case 'string':
      return el('pre', { class: 'value' }, prettyMaybeJSON(kv.string));

    case 'list':
      return table(['#', 'value'],
        (kv.list || []).map((v, i) => [idx(i), v]));

    case 'set':
      return table(['#', 'member'],
        (kv.set || []).map((v, i) => [idx(i), v]));

    case 'hash': {
      const entries = Object.entries(kv.hash || {}).sort(([a], [b]) => a.localeCompare(b));
      return table(['field', 'value'], entries);
    }

    case 'zset':
      return table(['#', 'member', 'score'],
        (kv.zset || []).map((m, i) => [idx(i), m.member, String(m.score)]));

    case 'stream':
      return table(['id', 'fields'],
        (kv.stream || []).map((e) => [
          e.id,
          Object.entries(e.fields).map(([f, v]) => `${f}=${v}`).join('  '),
        ]));

    default:
      return el('pre', { class: 'value' }, `No renderer for type "${kv.type}".`);
  }
}

function idx(i) {
  return el('span', { class: 'dim' }, String(i));
}

function table(headers, rows) {
  const thead = el('thead', {}, el('tr', {}, headers.map((h) => el('th', {}, h))));
  const tbody = el('tbody', {}, rows.map((cells) =>
    el('tr', {}, cells.map((c, i) =>
      el('td', { class: i === 0 && headers[0] === '#' ? 'idx' : '' }, c)))));
  return el('table', {}, thead, tbody);
}

// Values are very often JSON blobs; indenting them makes the pane readable.
function prettyMaybeJSON(text) {
  if (typeof text !== 'string') return String(text);
  const trimmed = text.trim();
  if (!trimmed.startsWith('{') && !trimmed.startsWith('[')) return text;
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return text;
  }
}

async function deleteKey(key) {
  if (!confirm(`Delete "${key}"? This cannot be undone.`)) return;
  try {
    await api(`/api/key?key=${encodeURIComponent(key)}`, { method: 'DELETE' });
    state.selected = null;
    $('#detail').replaceChildren(el('div', { class: 'empty' },
      el('h2', {}, 'Deleted'), el('p', {}, `${key} is gone.`)));
    loadKeys({ reset: true });
  } catch (err) {
    toast(`Delete refused: ${err.message}`);
  }
}

/* ── console ───────────────────────────────────────────────────── */

const CHEATS = [
  ['INFO memory', 'memory usage and policy'],
  ['DBSIZE', 'number of keys in this db'],
  ['SCAN 0 COUNT 20', 'safe keyspace walk'],
  ['SET demo:hello "world" EX 60', 'write with a 60s TTL'],
  ['GET demo:hello', 'read it back'],
  ['TTL demo:hello', 'seconds left'],
  ['OBJECT ENCODING demo:hello', 'how Redis stored it'],
  ['RPUSH demo:q a b c', 'push onto a list'],
  ['LRANGE demo:q 0 -1', 'read the whole list'],
  ['HSET demo:u name Ada plan pro', 'write a hash'],
  ['ZADD demo:board 100 alice 250 bob', 'sorted set'],
  ['ZRANGE demo:board 0 -1 WITHSCORES', 'ranked, ascending'],
  ['XADD demo:ev * type login', 'append to a stream'],
  ['CONFIG GET maxmemory-policy', 'eviction policy'],
];

function renderCheats() {
  $('#cheat-list').replaceChildren(...CHEATS.map(([cmd, note]) =>
    el('li', {
      onclick: () => {
        $('#console-input').value = cmd;
        $('#console-input').focus();
      },
    }, cmd, el('small', {}, note))));
}

function logLine(className, ...children) {
  const log = $('#console-log');
  const line = el('div', { class: `line ${className}` }, ...children);
  log.append(line);
  log.scrollTop = log.scrollHeight;
  return line;
}

async function runCommand(command) {
  if (!command.trim()) return;
  state.history.push(command);
  state.historyAt = state.history.length;

  logLine('sent', el('span', { class: 'caret' }, '>'), command);

  // Claim the reply's slot in the log now, so a slow command cannot have its
  // output land underneath a later one.
  const slot = logLine('reply', '…');

  const fill = (className, ...children) => {
    slot.className = `line ${className}`;
    slot.replaceChildren(...children.flat().map((c) =>
      c instanceof Node ? c : document.createTextNode(String(c))));
    $('#console-log').scrollTop = $('#console-log').scrollHeight;
  };

  try {
    const res = await api('/api/exec', {
      method: 'POST',
      body: JSON.stringify({ command }),
    });
    fill(res.is_error ? 'err' : 'reply',
      res.reply || '(empty)',
      el('span', { class: 'dur' }, `${res.duration_ms.toFixed(2)} ms`));

    // A write may have changed the keyspace under the browser.
    if (!res.is_error) loadKeys({ reset: true });
  } catch (err) {
    fill('err', err.message);
  }
}

/* ── dashboard ─────────────────────────────────────────────────── */

async function refreshStats() {
  let s;
  try {
    s = await api('/api/stats');
  } catch (err) {
    $('#stats').replaceChildren(el('div', { class: 'stat' },
      el('div', { class: 'label' }, 'error'),
      el('div', { class: 'value' }, '—'),
      el('div', { class: 'sub' }, err.message)));
    return;
  }

  state.samples.push({ ts: s.ts, ops: s.ops_per_sec, mem: s.used_memory });
  if (state.samples.length > 60) state.samples.shift();

  const hitRate = s.keyspace_hits + s.keyspace_misses > 0
    ? (100 * s.keyspace_hits / (s.keyspace_hits + s.keyspace_misses)).toFixed(1) + '%'
    : '—';

  const cards = [
    ['keys', fmtNum(s.total_keys), `${Object.keys(s.keyspace || {}).length} database(s)`],
    ['memory', fmtBytes(s.used_memory), `peak ${fmtBytes(s.used_memory_peak)}`],
    ['ops / sec', fmtNum(s.ops_per_sec), `${fmtNum(s.total_commands)} total`],
    ['clients', fmtNum(s.connected_clients), `${fmtNum(s.connected_slaves)} replica(s)`],
    ['hit rate', hitRate, `${fmtNum(s.keyspace_misses)} misses`],
    ['evicted', fmtNum(s.evicted_keys), `${fmtNum(s.expired_keys)} expired`],
    ['uptime', fmtUptime(s.uptime_seconds), s.mode || 'standalone'],
    ['version', s.version || '—', s.maxmemory_policy || ''],
  ];

  $('#stats').replaceChildren(...cards.map(([label, value, sub]) =>
    el('div', { class: 'stat' },
      el('div', { class: 'label' }, label),
      el('div', { class: 'value' }, value),
      el('div', { class: 'sub' }, sub))));

  // Ops is a rate, so anchor it at zero; memory only ever moves in a narrow
  // band, so let it use its own min or the line flattens against the top.
  sparkline($('#spark-ops'), state.samples.map((x) => x.ops), fmtNum, { baselineZero: true });
  sparkline($('#spark-mem'), state.samples.map((x) => x.mem), fmtBytes);
  renderKeyspace(s.keyspace || {});
}

function sparkline(svg, values, format, { baselineZero = false } = {}) {
  svg.replaceChildren();
  if (values.length < 2) {
    svg.append(svgEl('text', { x: 8, y: 24 }, 'collecting samples…'));
    return;
  }

  const W = 600, H = 140;
  const padX = 8, padTop = 22, padBottom = 20;   // room for the range labels
  const rawMax = Math.max(...values);
  const rawMin = baselineZero ? 0 : Math.min(...values);

  // A perfectly flat series has no span; give it one so the line sits centred
  // instead of collapsing onto an edge.
  let [min, max] = [rawMin, rawMax];
  if (max === min) {
    const nudge = Math.abs(max) * 0.1 || 1;
    min -= nudge;
    max += nudge;
  }
  const span = max - min;

  const x = (i) => padX + (i * (W - 2 * padX)) / (values.length - 1);
  const y = (v) => padTop + (1 - (v - min) / span) * (H - padTop - padBottom);

  const line = values.map((v, i) => `${i ? 'L' : 'M'}${x(i).toFixed(1)},${y(v).toFixed(1)}`).join('');
  const floor = H - padBottom;

  svg.append(svgEl('path', { class: 'area', d: `${line}L${x(values.length - 1).toFixed(1)},${floor}L${padX},${floor}Z` }));
  svg.append(svgEl('path', { class: 'line', d: line }));
  svg.append(svgEl('text', { x: padX, y: 13 }, format(rawMax)));
  svg.append(svgEl('text', { x: padX, y: H - 5 }, format(rawMin)));
}

function svgEl(tag, attrs = {}, text) {
  const node = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
  if (text !== undefined) node.textContent = text;
  return node;
}

function renderKeyspace(keyspace) {
  const entries = Object.entries(keyspace).sort(([a], [b]) => a.localeCompare(b));
  const container = $('#keyspace');
  if (entries.length === 0) {
    container.replaceChildren(el('p', { class: 'sub' }, 'No databases hold keys.'));
    return;
  }
  const max = Math.max(...entries.map(([, n]) => n), 1);
  container.replaceChildren(...entries.map(([db, n]) =>
    el('div', { class: 'bar' },
      el('span', {}, db),
      el('span', { class: 'track' },
        el('span', { class: 'fill', style: `width:${(100 * n / max).toFixed(1)}%` })),
      el('span', { class: 'num' }, fmtNum(n)))));
}


/* ── cache-aside demo ──────────────────────────────────────────── */

const cache = { entries: [], events: [], writable: true };

async function refreshCache() {
  try {
    const data = await api('/api/cache/entries');
    cache.entries = data.entries;
    cache.writable = data.writable;
    renderCacheRecords();
    renderCacheStats(data.stats);
  } catch (err) {
    toast(`Cache demo unavailable: ${err.message}`);
  }
}

function ttlChoice() {
  return Number($('#cache-ttl').value) || 30;
}

function renderCacheStats(stats) {
  // Keep the value a single short token; the card's sub line carries the words.
  const speedup = stats.speedup >= 2 ? `${Math.round(stats.speedup)}×` : '—';

  const cards = [
    ['hits', fmtNum(stats.hits), 'served from redis'],
    ['misses', fmtNum(stats.misses), 'went to the origin'],
    ['hit rate', stats.hits + stats.misses ? `${stats.hit_rate.toFixed(0)}%` : '—', 'of all reads'],
    ['avg hit', stats.avg_hit_ms ? `${stats.avg_hit_ms.toFixed(2)} ms` : '—', 'redis round trip'],
    ['avg miss', stats.avg_miss_ms ? `${stats.avg_miss_ms.toFixed(0)} ms` : '—', 'origin round trip'],
    ['speedup', speedup, 'faster than the origin'],
    ['origin load', fmtNum(stats.origin_queries), 'queries it actually saw'],
    ['time saved', stats.saved_ms >= 1000
      ? `${(stats.saved_ms / 1000).toFixed(1)} s`
      : `${Math.round(stats.saved_ms)} ms`, 'by not asking the origin'],
  ];

  $('#cache-stats').replaceChildren(...cards.map(([label, value, sub]) =>
    el('div', { class: 'stat' },
      el('div', { class: 'label' }, label),
      el('div', { class: 'value' }, value),
      el('div', { class: 'sub' }, sub))));
}

function renderCacheRecords() {
  const list = $('#cache-list');
  list.replaceChildren();

  if (!cache.writable) {
    list.append(el('p', { class: 'cache-note' },
      'The server is in readonly mode, so the demo cannot populate the cache. '
      + 'Restart with -mode readwrite to try it.'));
  }

  for (const entry of cache.entries) {
    const { record, cached, ttl } = entry;
    list.append(el('button', {
      class: `crec ${cached ? 'cached' : 'cold'}`,
      onclick: () => fetchThroughCache(record.id),
      title: `Read ${record.name} through the cache`,
    },
      el('span', {},
        el('div', { class: 'cname' }, record.name),
        el('div', { class: 'cmeta' },
          `${record.category} · $${record.price.toFixed(2)} · ${record.stock} in stock`)),
      el('span', { class: 'cmeta' }, cached ? `ttl ${fmtTTL(ttl)}` : ''),
      el('span', { class: `cstate ${cached ? 'hit' : 'cold'}` }, cached ? 'cached' : 'cold'),
    ));
  }
}

async function fetchThroughCache(id) {
  try {
    const data = await api('/api/cache/fetch', {
      method: 'POST',
      body: JSON.stringify({ id, ttl: ttlChoice() }),
    });
    cache.events.unshift(data.result);
    cache.events = cache.events.slice(0, 40);
    renderCacheLog();
    renderCacheStats(data.stats);
    refreshCache();
  } catch (err) {
    toast(`Fetch failed: ${err.message}`);
  }
}

function renderCacheLog() {
  const log = $('#cache-log');
  if (cache.events.length === 0) {
    log.replaceChildren(el('p', { class: 'sub' }, 'No reads yet. Click a record to fetch it.'));
    return;
  }

  log.replaceChildren(...cache.events.map((e) =>
    el('div', { class: 'cevent' },
      el('span', { class: `tag ${e.hit ? 'hit' : 'miss'}` }, e.hit ? 'hit' : 'miss'),
      el('span', { class: 'ckey' }, e.key),
      el('span', { class: 'ctime' },
        `${e.total_ms.toFixed(2)} ms`,
        e.hit ? null : el('small', {}, ` (origin ${e.origin_ms.toFixed(0)} ms)`)))));
}

async function warmCache() {
  // Sequential, not parallel: the point is to watch each miss pay the origin.
  for (const entry of cache.entries) {
    if (!entry.cached) await fetchThroughCache(entry.record.id);
  }
  await refreshCache();
}

async function flushCache() {
  try {
    await api('/api/cache/flush', { method: 'POST' });
    await refreshCache();
  } catch (err) {
    toast(`Invalidate failed: ${err.message}`);
  }
}

/* ── wiring ────────────────────────────────────────────────────── */

function showView(name) {
  $$('.tab').forEach((t) => t.classList.toggle('active', t.dataset.view === name));
  $$('.view').forEach((v) => v.classList.toggle('active', v.id === `view-${name}`));

  clearInterval(state.pollTimer);
  if (name === 'dashboard') {
    refreshStats();
    state.pollTimer = setInterval(refreshStats, 2000);
  } else if (name === 'cache') {
    refreshCache();
    // TTLs tick down, so the cached/cold badges need refreshing.
    state.pollTimer = setInterval(refreshCache, 2000);
  } else if (name === 'console') {
    $('#console-input').focus();
  }
}

function debounce(fn, ms) {
  let timer;
  return (...args) => {
    clearTimeout(timer);
    timer = setTimeout(() => fn(...args), ms);
  };
}

// Fade the bottom of a scroller only while there is more content below it.
function trackScrollFade(...selectors) {
  for (const selector of selectors) {
    const box = $(selector);
    if (!box) continue;

    const update = () => {
      const more = box.scrollTop + box.clientHeight < box.scrollHeight - 2;
      box.classList.toggle('fades-out', more);
    };

    box.addEventListener('scroll', update, { passive: true });
    if (typeof ResizeObserver === 'function') {
      new ResizeObserver(update).observe(box);
      new MutationObserver(update).observe(box, { childList: true, subtree: true });
    }
    update();
  }
}

function init() {
  $$('.tab').forEach((tab) =>
    tab.addEventListener('click', () => showView(tab.dataset.view)));

  const rescan = debounce(() => loadKeys({ reset: true }), 250);
  $('#filter-match').addEventListener('input', rescan);
  $('#filter-type').addEventListener('change', () => loadKeys({ reset: true }));
  $('#load-more').addEventListener('click', () => loadKeys());

  $('#console-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const input = $('#console-input');
    runCommand(input.value);
    input.value = '';
  });

  $('#console-input').addEventListener('keydown', (e) => {
    // Submit explicitly rather than relying on implicit form submission.
    if (e.key === 'Enter') {
      e.preventDefault();
      runCommand(e.target.value);
      e.target.value = '';
      return;
    }
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return;
    if (state.history.length === 0) return;
    e.preventDefault();
    state.historyAt += e.key === 'ArrowUp' ? -1 : 1;
    state.historyAt = Math.max(0, Math.min(state.historyAt, state.history.length));
    e.target.value = state.history[state.historyAt] ?? '';
  });

  trackScrollFade('#keylist', '#detail');

  $('#cache-warm').addEventListener('click', warmCache);
  $('#cache-flush').addEventListener('click', flushCache);
  $('#cache-reset').addEventListener('click', async () => {
    await api('/api/cache/reset', { method: 'POST' });
    cache.events = [];
    renderCacheLog();
    refreshCache();
  });

  renderCheats();
  refreshHealth();
  loadKeys({ reset: true });
  setInterval(refreshHealth, 5000);
}

document.addEventListener('DOMContentLoaded', init);
