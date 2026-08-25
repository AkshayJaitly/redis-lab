/* redis-lab playground — wiring between the engine, the terminal and the
   live keyspace inspector. */
'use strict';

import { RedisEngine, tokenize, formatReply, COMMAND_NAMES } from './redis.js';
import { LESSONS, SAMPLE_DATA } from './lessons.js';

const db = new RedisEngine();

const $ = (sel) => document.querySelector(sel);

const state = {
  history: [],
  historyAt: -1,
  lesson: LESSONS[0],
};

/* ── DOM helper ─────────────────────────────────────────────────── */

// Build nodes rather than assigning innerHTML: everything below flows from
// user input, and must never be parsed as markup.
function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === 'class') node.className = v;
    else if (k === 'html') node.innerHTML = v;          // trusted lesson prose only
    else if (k.startsWith('on')) node.addEventListener(k.slice(2), v);
    else if (v !== null && v !== undefined) node.setAttribute(k, v);
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

/* ── terminal ───────────────────────────────────────────────────── */

function log(className, text) {
  const line = el('div', { class: `line ${className}` }, text);
  $('#log').append(line);
  $('#log').scrollTop = $('#log').scrollHeight;
  return line;
}

function runLine(line) {
  const trimmed = line.trim();
  if (!trimmed) return;

  state.history.push(trimmed);
  state.historyAt = state.history.length;

  log('sent', `127.0.0.1:6379> ${trimmed}`);

  // The page scrolls now, so the terminal may be out of view when a command is
  // run from a lesson button. Bring it just far enough to see the reply.
  document.querySelector('.terminal')?.scrollIntoView({ block: 'nearest' });

  let args;
  try {
    args = tokenize(trimmed);
  } catch (err) {
    log('err', `(error) ERR Protocol error: ${err.message}`);
    return;
  }

  const reply = db.exec(args);
  log(reply.kind === 'error' ? 'err' : 'reply', formatReply(reply));
  $('#cmd-count').textContent = `${db.stats.commands} command${db.stats.commands === 1 ? '' : 's'}`;
}

/* ── keyspace inspector ─────────────────────────────────────────── */

function fmtTTL(seconds) {
  if (seconds === -1) return '∞';
  if (seconds < 0) return '—';
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
  return `${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m`;
}

function previewOf(entry) {
  const { type, value } = entry;
  switch (type) {
    case 'string':
      return value.length > 60 ? `${value.slice(0, 60)}…` : value;
    case 'list':
      return value.slice(0, 6).join(', ') + (value.length > 6 ? ' …' : '');
    case 'set':
      return [...value].slice(0, 6).join(', ') + (value.size > 6 ? ' …' : '');
    case 'hash':
      return [...value].slice(0, 4).map(([f, v]) => `${f}=${v}`).join('  ') + (value.size > 4 ? ' …' : '');
    case 'zset':
      return [...value].sort((a, b) => a[1] - b[1]).slice(0, 5)
        .map(([m, s]) => `${m}:${s}`).join('  ') + (value.size > 5 ? ' …' : '');
    case 'stream':
      return `${value.length} entr${value.length === 1 ? 'y' : 'ies'}, last ${value.at(-1)?.id ?? '—'}`;
    default:
      return '';
  }
}

function renderKeyspace() {
  const rows = db.snapshot();
  $('#key-total').textContent = String(rows.length);

  const container = $('#keyspace');
  if (!rows.length) {
    container.replaceChildren(el('p', { class: 'empty' },
      el('b', {}, 'Keyspace is empty'),
      'Run a command below, or load the sample data.'));
    return;
  }

  container.replaceChildren(...rows.map((row) =>
    el('div', { class: 'kv' },
      el('div', { class: 'kv-head' },
        el('span', { class: `type ${row.type}` }, row.type),
        el('span', { class: 'kv-name', title: row.key }, row.key),
        el('span', { class: 'kv-ttl', title: 'time to live' }, fmtTTL(row.ttl))),
      el('div', { class: 'kv-body' }, previewOf(row)),
      el('div', { class: 'kv-foot' },
        `${row.size} ${row.type === 'string' ? 'bytes' : 'items'} · ${row.encoding}`))));
}

/* ── lessons ────────────────────────────────────────────────────── */

function renderNav() {
  $('#lesson-nav').replaceChildren(...LESSONS.map((lesson) =>
    el('button', {
      class: 'nav-item' + (lesson.id === state.lesson.id ? ' active' : ''),
      onclick: () => { state.lesson = lesson; renderNav(); renderLesson(); },
    },
      el('strong', {}, lesson.title),
      el('small', {}, lesson.blurb))));
}

function renderLesson() {
  const lesson = state.lesson;
  const article = $('#lesson');

  article.replaceChildren(
    el('header', { class: 'lesson-head' },
      el('h2', {}, lesson.title),
      el('button', {
        class: 'ghost-btn small',
        onclick: () => lesson.steps.flatMap((s) => s.commands).forEach(runLine),
      }, 'Run all steps')),

    ...lesson.steps.map((step, i) =>
      el('section', { class: 'step' },
        el('div', { class: 'step-n' }, String(i + 1)),
        el('div', { class: 'step-body' },
          el('p', { html: step.text }),
          el('div', { class: 'cmds' }, step.commands.map((c) =>
            el('button', {
              class: 'cmd',
              title: 'Run this command',
              onclick: () => runLine(c),
            }, c)))))),
  );
  article.scrollTop = 0;
}

/* ── tab completion ─────────────────────────────────────────────── */

function complete(input) {
  const value = input.value;
  const head = value.slice(0, value.lastIndexOf(' ') + 1);
  const word = value.slice(head.length).toUpperCase();
  if (!word) return;

  // Complete the command name on the first word, key names after that.
  const pool = head === ''
    ? COMMAND_NAMES
    : db.snapshot().map((row) => row.key);

  const matches = pool.filter((name) => name.toUpperCase().startsWith(word));
  if (matches.length === 1) {
    input.value = head + matches[0] + ' ';
  } else if (matches.length > 1) {
    log('hint', matches.join('   '));
  }
}

/* ── wiring ─────────────────────────────────────────────────────── */

// The sticky side panels hang below the sticky masthead, so they need its real
// height. Measure it rather than hard-coding a value that drifts the moment
// the header wraps.
function trackChromeHeights() {
  const bands = [['.masthead', '--masthead-h']];

  for (const [selector, prop] of bands) {
    const band = document.querySelector(selector);
    if (!band) continue;

    const apply = () => {
      // Ceil, not round: rounding a fractional band height down leaves the
      // workspace a sub-pixel too tall and the page keeps a 1px scroll.
      const h = Math.ceil(band.getBoundingClientRect().height);
      document.documentElement.style.setProperty(prop, `${h}px`);
    };

    apply();
    if (typeof ResizeObserver === 'function') {
      new ResizeObserver(apply).observe(band);
    } else {
      window.addEventListener('resize', apply);
    }
  }
}

// Fade the bottom of a scroller only while there is more content below it.
function trackScrollFade(...selectors) {
  for (const selector of selectors) {
    const box = document.querySelector(selector);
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
  renderNav();
  renderLesson();
  renderKeyspace();
  db.onChange(renderKeyspace);

  log('hint', 'redis-lab playground — a Redis engine running in this tab.');
  log('hint', 'Try: SET hello "world" EX 60   ·   then: TTL hello');

  $('#prompt-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const input = $('#prompt-input');
    runLine(input.value);
    input.value = '';
  });

  $('#prompt-input').addEventListener('keydown', (e) => {
    if (e.key === 'Tab') {
      e.preventDefault();
      complete(e.target);
      return;
    }
    if (e.key === 'l' && e.ctrlKey) {          // ctrl-L clears, as in a shell
      e.preventDefault();
      $('#log').replaceChildren();
      return;
    }
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return;
    if (!state.history.length) return;
    e.preventDefault();
    state.historyAt += e.key === 'ArrowUp' ? -1 : 1;
    state.historyAt = Math.max(0, Math.min(state.historyAt, state.history.length));
    e.target.value = state.history[state.historyAt] ?? '';
  });

  $('#btn-sample').addEventListener('click', () => {
    SAMPLE_DATA.forEach(runLine);
    $('#prompt-input').focus();
  });

  $('#btn-flush').addEventListener('click', () => {
    db.flush();
    log('hint', 'Keyspace flushed.');
    $('#prompt-input').focus();
  });

  // Keys with a TTL need the panel to keep ticking even when nothing is typed.
  setInterval(() => { db.sweep(); renderKeyspace(); }, 1000);

  trackChromeHeights();
  trackScrollFade('#keyspace');

  $('#prompt-input').focus();
}

document.addEventListener('DOMContentLoaded', init);
