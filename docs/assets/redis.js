/*
 * A Redis-compatible command engine that runs entirely in the browser.
 *
 * It implements the data structures and reply semantics faithfully enough to
 * learn from — real type errors, real arity errors, real TTL behaviour — but
 * it is a teaching model, not a server: no persistence, no replication, no
 * clustering, and no network.
 */
'use strict';

/* ── reply constructors ─────────────────────────────────────────── */

const R = {
  ok:      ()      => ({ kind: 'status',  value: 'OK' }),
  status:  (s)     => ({ kind: 'status',  value: s }),
  int:     (n)     => ({ kind: 'integer', value: n }),
  bulk:    (s)     => ({ kind: 'bulk',    value: s }),
  nil:     ()      => ({ kind: 'nil' }),
  array:   (items) => ({ kind: 'array',   value: items }),
  error:   (msg)   => ({ kind: 'error',   value: msg }),
};

const WRONGTYPE = 'WRONGTYPE Operation against a key holding the wrong kind of value';
const NOT_INT   = 'ERR value is not an integer or out of range';
const NOT_FLOAT = 'ERR value is not a valid float';

function arityError(name) {
  return R.error(`ERR wrong number of arguments for '${name.toLowerCase()}' command`);
}

/* ── the keyspace ───────────────────────────────────────────────── */

class Entry {
  constructor(type, value) {
    this.type = type;      // string | list | hash | set | zset | stream
    this.value = value;
    this.expiresAt = null; // epoch ms, or null for no expiry
  }
}

export class RedisEngine {
  constructor() {
    this.keys = new Map();
    this.stats = { commands: 0, hits: 0, misses: 0, expired: 0 };
    this.streamSeq = 0;
    this.listeners = new Set();
  }

  /** Subscribe to keyspace changes; returns an unsubscribe function. */
  onChange(fn) {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  }

  notify() {
    for (const fn of this.listeners) fn();
  }

  /* --- expiry ---------------------------------------------------- */

  sweep() {
    const now = Date.now();
    let dropped = 0;
    for (const [key, entry] of this.keys) {
      if (entry.expiresAt !== null && entry.expiresAt <= now) {
        this.keys.delete(key);
        this.stats.expired++;
        dropped++;
      }
    }
    if (dropped) this.notify();
    return dropped;
  }

  /** Fetch a live entry, counting the hit or miss. */
  lookup(key) {
    const entry = this.keys.get(key);
    if (!entry) {
      this.stats.misses++;
      return null;
    }
    if (entry.expiresAt !== null && entry.expiresAt <= Date.now()) {
      this.keys.delete(key);
      this.stats.expired++;
      this.stats.misses++;
      return null;
    }
    this.stats.hits++;
    return entry;
  }

  /** Fetch a live entry of an expected type, or null. Throws on mismatch. */
  typed(key, type) {
    const entry = this.lookup(key);
    if (!entry) return null;
    if (entry.type !== type) throw new TypeMismatch();
    return entry;
  }

  /** Fetch or create an entry of the given type. Throws on mismatch. */
  ensure(key, type, empty) {
    const existing = this.lookup(key);
    if (existing) {
      if (existing.type !== type) throw new TypeMismatch();
      return existing;
    }
    const entry = new Entry(type, empty);
    this.keys.set(key, entry);
    return entry;
  }

  ttlSeconds(key) {
    const entry = this.lookup(key);
    if (!entry) return -2;
    if (entry.expiresAt === null) return -1;
    return Math.max(0, Math.ceil((entry.expiresAt - Date.now()) / 1000));
  }

  /* --- dispatch --------------------------------------------------- */

  exec(args) {
    if (!args.length) return R.error('ERR empty command');
    this.sweep();
    this.stats.commands++;

    const name = args[0].toUpperCase();
    const rest = args.slice(1);
    const handler = COMMANDS[name];

    if (!handler) {
      const shown = rest.map((a) => `'${a}', `).join('');
      return R.error(`ERR unknown command '${args[0]}', with args beginning with: ${shown}`);
    }
    if (rest.length < handler.arity) return arityError(name);

    try {
      const reply = handler.run(this, rest);
      if (handler.writes) this.notify();
      return reply;
    } catch (err) {
      if (err instanceof TypeMismatch) return R.error(WRONGTYPE);
      return R.error(`ERR ${err.message}`);
    }
  }

  /** Snapshot of every live key, for the inspector panel. */
  snapshot() {
    this.sweep();
    return [...this.keys.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([key, entry]) => ({
        key,
        type: entry.type,
        ttl: this.ttlSeconds(key),
        size: sizeOf(entry),
        encoding: encodingOf(entry),
        value: entry.value,
      }));
  }

  flush() {
    this.keys.clear();
    this.notify();
  }
}

class TypeMismatch extends Error {}

function sizeOf(entry) {
  switch (entry.type) {
    case 'string': return entry.value.length;
    case 'list':   return entry.value.length;
    case 'hash':   return entry.value.size;
    case 'set':    return entry.value.size;
    case 'zset':   return entry.value.size;
    case 'stream': return entry.value.length;
    default:       return 0;
  }
}

// Redis picks a compact representation for small values and switches to a
// general one past a threshold. Showing that teaches why it matters.
function encodingOf(entry) {
  switch (entry.type) {
    case 'string':
      if (/^-?\d+$/.test(entry.value) && entry.value.length <= 19) return 'int';
      return entry.value.length <= 44 ? 'embstr' : 'raw';
    case 'list':   return entry.value.length <= 128 ? 'listpack' : 'quicklist';
    case 'hash':   return entry.value.size <= 128 ? 'listpack' : 'hashtable';
    case 'set':    return entry.value.size <= 128 ? 'listpack' : 'hashtable';
    case 'zset':   return entry.value.size <= 128 ? 'listpack' : 'skiplist';
    case 'stream': return 'stream';
    default:       return 'unknown';
  }
}

/* ── helpers ────────────────────────────────────────────────────── */

function parseInteger(text) {
  if (!/^[+-]?\d+$/.test(text)) throw new Error(NOT_INT.slice(4));
  return Number(text);
}

function parseFloatStrict(text) {
  if (text === '+inf' || text === 'inf') return Infinity;
  if (text === '-inf') return -Infinity;
  const n = Number(text);
  if (!Number.isFinite(n)) throw new Error(NOT_FLOAT.slice(4));
  return n;
}

/** Resolve Redis's inclusive, negative-capable index pair. */
function resolveRange(startText, stopText, length) {
  let start = parseInteger(startText);
  let stop = parseInteger(stopText);
  if (start < 0) start += length;
  if (stop < 0) stop += length;
  start = Math.max(start, 0);
  stop = Math.min(stop, length - 1);
  return start > stop ? null : [start, stop];
}

/** Glob matching with the same syntax Redis uses for MATCH and KEYS. */
export function globMatch(pattern, text) {
  const source = pattern.replace(/[.+^${}()|\\]/g, '\\$&')
    .replace(/\*/g, '.*')
    .replace(/\?/g, '.');
  return new RegExp(`^${source}$`, 's').test(text);
}

/** Sorted-set members ordered by score, then lexicographically. */
function byScore(map) {
  return [...map.entries()]
    .sort((a, b) => (a[1] - b[1]) || a[0].localeCompare(b[0]))
    .map(([member]) => member);
}

/* ── command table ──────────────────────────────────────────────── */

const cmd = (arity, run, writes = false) => ({ arity, run, writes });

const COMMANDS = {

  /* --- connection & server --- */

  PING: cmd(0, (db, a) => (a.length ? R.bulk(a[0]) : R.status('PONG'))),
  ECHO: cmd(1, (db, a) => R.bulk(a[0])),
  DBSIZE: cmd(0, (db) => R.int(db.keys.size)),
  FLUSHALL: cmd(0, (db) => { db.flush(); return R.ok(); }, true),
  FLUSHDB: cmd(0, (db) => { db.flush(); return R.ok(); }, true),
  COMMAND: cmd(0, () => R.array([])),

  INFO: cmd(0, (db) => {
    const total = db.stats.hits + db.stats.misses;
    const hitRate = total ? ((100 * db.stats.hits) / total).toFixed(2) : '0.00';
    return R.bulk([
      '# Server',
      'redis_version:7.2.0-playground',
      'redis_mode:standalone',
      '',
      '# Stats',
      `total_commands_processed:${db.stats.commands}`,
      `keyspace_hits:${db.stats.hits}`,
      `keyspace_misses:${db.stats.misses}`,
      `keyspace_hit_rate:${hitRate}%`,
      `expired_keys:${db.stats.expired}`,
      '',
      '# Keyspace',
      `db0:keys=${db.keys.size},expires=${[...db.keys.values()].filter((e) => e.expiresAt !== null).length}`,
    ].join('\n'));
  }),

  /* --- generic keyspace --- */

  DEL: cmd(1, (db, a) => {
    let n = 0;
    for (const key of a) if (db.keys.delete(key)) n++;
    return R.int(n);
  }, true),

  UNLINK: cmd(1, (db, a) => COMMANDS.DEL.run(db, a), true),

  EXISTS: cmd(1, (db, a) => R.int(a.filter((k) => db.lookup(k)).length)),

  TYPE: cmd(1, (db, a) => {
    const entry = db.lookup(a[0]);
    return R.status(entry ? entry.type : 'none');
  }),

  KEYS: cmd(1, (db, a) => {
    db.sweep();
    return R.array([...db.keys.keys()].filter((k) => globMatch(a[0], k)).sort().map(R.bulk));
  }),

  RANDOMKEY: cmd(0, (db) => {
    db.sweep();
    const keys = [...db.keys.keys()];
    return keys.length ? R.bulk(keys[Math.floor(Math.random() * keys.length)]) : R.nil();
  }),

  RENAME: cmd(2, (db, a) => {
    const entry = db.lookup(a[0]);
    if (!entry) return R.error('ERR no such key');
    db.keys.delete(a[0]);
    db.keys.set(a[1], entry);
    return R.ok();
  }, true),

  // SCAN uses the sorted key order as a stable cursor space. Real Redis uses a
  // reverse-binary cursor over hash buckets; the guarantee that matters here
  // is the same — it never blocks the server the way KEYS does.
  SCAN: cmd(1, (db, a) => {
    db.sweep();
    let count = 10;
    let match = '*';
    let type = null;
    for (let i = 1; i + 1 < a.length + 1; i += 2) {
      const opt = (a[i] || '').toUpperCase();
      if (opt === 'COUNT') count = parseInteger(a[i + 1]);
      else if (opt === 'MATCH') match = a[i + 1];
      else if (opt === 'TYPE') type = a[i + 1];
    }
    const all = [...db.keys.keys()].sort();
    const cursor = Math.min(Math.max(parseInteger(a[0]), 0), all.length);
    const end = Math.min(cursor + count, all.length);
    const page = all.slice(cursor, end)
      .filter((k) => globMatch(match, k))
      .filter((k) => !type || db.keys.get(k).type === type);
    return R.array([R.bulk(end >= all.length ? '0' : String(end)), R.array(page.map(R.bulk))]);
  }),

  /* --- expiry --- */

  EXPIRE: cmd(2, (db, a) => {
    const entry = db.lookup(a[0]);
    if (!entry) return R.int(0);
    entry.expiresAt = Date.now() + parseInteger(a[1]) * 1000;
    return R.int(1);
  }, true),

  PEXPIRE: cmd(2, (db, a) => {
    const entry = db.lookup(a[0]);
    if (!entry) return R.int(0);
    entry.expiresAt = Date.now() + parseInteger(a[1]);
    return R.int(1);
  }, true),

  TTL: cmd(1, (db, a) => R.int(db.ttlSeconds(a[0]))),

  PTTL: cmd(1, (db, a) => {
    const entry = db.lookup(a[0]);
    if (!entry) return R.int(-2);
    if (entry.expiresAt === null) return R.int(-1);
    return R.int(Math.max(0, entry.expiresAt - Date.now()));
  }),

  PERSIST: cmd(1, (db, a) => {
    const entry = db.lookup(a[0]);
    if (!entry || entry.expiresAt === null) return R.int(0);
    entry.expiresAt = null;
    return R.int(1);
  }, true),

  OBJECT: cmd(2, (db, a) => {
    if (a[0].toUpperCase() !== 'ENCODING') return R.error("ERR unsupported OBJECT subcommand");
    const entry = db.lookup(a[1]);
    return entry ? R.bulk(encodingOf(entry)) : R.error('ERR no such key');
  }),

  /* --- strings --- */

  SET: cmd(2, (db, a) => {
    const entry = new Entry('string', a[1]);
    let nx = false, xx = false, keepTTL = false;

    for (let i = 2; i < a.length; i++) {
      const opt = a[i].toUpperCase();
      if (opt === 'EX')       entry.expiresAt = Date.now() + parseInteger(a[++i]) * 1000;
      else if (opt === 'PX')  entry.expiresAt = Date.now() + parseInteger(a[++i]);
      else if (opt === 'NX')  nx = true;
      else if (opt === 'XX')  xx = true;
      else if (opt === 'KEEPTTL') keepTTL = true;
      else return R.error('ERR syntax error');
    }

    const existing = db.lookup(a[0]);
    if (nx && existing) return R.nil();
    if (xx && !existing) return R.nil();
    if (keepTTL && existing) entry.expiresAt = existing.expiresAt;

    db.keys.set(a[0], entry);
    return R.ok();
  }, true),

  SETEX: cmd(3, (db, a) => COMMANDS.SET.run(db, [a[0], a[2], 'EX', a[1]]), true),
  SETNX: cmd(2, (db, a) => {
    const reply = COMMANDS.SET.run(db, [a[0], a[1], 'NX']);
    return R.int(reply.kind === 'nil' ? 0 : 1);
  }, true),

  GET: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'string');
    return entry ? R.bulk(entry.value) : R.nil();
  }),

  MGET: cmd(1, (db, a) => R.array(a.map((k) => {
    const entry = db.lookup(k);
    return entry && entry.type === 'string' ? R.bulk(entry.value) : R.nil();
  }))),

  MSET: cmd(2, (db, a) => {
    for (let i = 0; i + 1 < a.length; i += 2) db.keys.set(a[i], new Entry('string', a[i + 1]));
    return R.ok();
  }, true),

  APPEND: cmd(2, (db, a) => {
    const entry = db.ensure(a[0], 'string', '');
    entry.value += a[1];
    return R.int(entry.value.length);
  }, true),

  STRLEN: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'string');
    return R.int(entry ? entry.value.length : 0);
  }),

  GETRANGE: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'string');
    if (!entry) return R.bulk('');
    const range = resolveRange(a[1], a[2], entry.value.length);
    return R.bulk(range ? entry.value.slice(range[0], range[1] + 1) : '');
  }),

  INCR:   cmd(1, (db, a) => incrBy(db, a[0], 1), true),
  DECR:   cmd(1, (db, a) => incrBy(db, a[0], -1), true),
  INCRBY: cmd(2, (db, a) => incrBy(db, a[0], parseInteger(a[1])), true),
  DECRBY: cmd(2, (db, a) => incrBy(db, a[0], -parseInteger(a[1])), true),

  INCRBYFLOAT: cmd(2, (db, a) => {
    const entry = db.ensure(a[0], 'string', '0');
    const next = parseFloatStrict(entry.value || '0') + parseFloatStrict(a[1]);
    entry.value = String(next);
    return R.bulk(entry.value);
  }, true),

  /* --- lists --- */

  RPUSH: cmd(2, (db, a) => {
    const entry = db.ensure(a[0], 'list', []);
    entry.value.push(...a.slice(1));
    return R.int(entry.value.length);
  }, true),

  LPUSH: cmd(2, (db, a) => {
    const entry = db.ensure(a[0], 'list', []);
    entry.value.unshift(...a.slice(1).reverse());
    return R.int(entry.value.length);
  }, true),

  RPOP: cmd(1, (db, a) => popFrom(db, a[0], 'end'), true),
  LPOP: cmd(1, (db, a) => popFrom(db, a[0], 'start'), true),

  LLEN: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'list');
    return R.int(entry ? entry.value.length : 0);
  }),

  LINDEX: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'list');
    if (!entry) return R.nil();
    let i = parseInteger(a[1]);
    if (i < 0) i += entry.value.length;
    return i >= 0 && i < entry.value.length ? R.bulk(entry.value[i]) : R.nil();
  }),

  LRANGE: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'list');
    if (!entry) return R.array([]);
    const range = resolveRange(a[1], a[2], entry.value.length);
    if (!range) return R.array([]);
    return R.array(entry.value.slice(range[0], range[1] + 1).map(R.bulk));
  }),

  LTRIM: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'list');
    if (!entry) return R.ok();
    const range = resolveRange(a[1], a[2], entry.value.length);
    entry.value = range ? entry.value.slice(range[0], range[1] + 1) : [];
    if (!entry.value.length) db.keys.delete(a[0]);
    return R.ok();
  }, true),

  LREM: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'list');
    if (!entry) return R.int(0);
    const before = entry.value.length;
    entry.value = entry.value.filter((v) => v !== a[2]);
    if (!entry.value.length) db.keys.delete(a[0]);
    return R.int(before - entry.value.length);
  }, true),

  /* --- hashes --- */

  HSET: cmd(3, (db, a) => {
    if ((a.length - 1) % 2 !== 0) return arityError('HSET');
    const entry = db.ensure(a[0], 'hash', new Map());
    let added = 0;
    for (let i = 1; i + 1 < a.length; i += 2) {
      if (!entry.value.has(a[i])) added++;
      entry.value.set(a[i], a[i + 1]);
    }
    return R.int(added);
  }, true),

  HGET: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    if (!entry || !entry.value.has(a[1])) return R.nil();
    return R.bulk(entry.value.get(a[1]));
  }),

  HMGET: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    return R.array(a.slice(1).map((f) =>
      (entry && entry.value.has(f)) ? R.bulk(entry.value.get(f)) : R.nil()));
  }),

  HGETALL: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    if (!entry) return R.array([]);
    const out = [];
    for (const [f, v] of entry.value) out.push(R.bulk(f), R.bulk(v));
    return R.array(out);
  }),

  HKEYS: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    return R.array(entry ? [...entry.value.keys()].map(R.bulk) : []);
  }),

  HVALS: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    return R.array(entry ? [...entry.value.values()].map(R.bulk) : []);
  }),

  HLEN: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    return R.int(entry ? entry.value.size : 0);
  }),

  HDEL: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    if (!entry) return R.int(0);
    let n = 0;
    for (const f of a.slice(1)) if (entry.value.delete(f)) n++;
    if (!entry.value.size) db.keys.delete(a[0]);
    return R.int(n);
  }, true),

  HEXISTS: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'hash');
    return R.int(entry && entry.value.has(a[1]) ? 1 : 0);
  }),

  HINCRBY: cmd(3, (db, a) => {
    const entry = db.ensure(a[0], 'hash', new Map());
    const next = parseInteger(entry.value.get(a[1]) ?? '0') + parseInteger(a[2]);
    entry.value.set(a[1], String(next));
    return R.int(next);
  }, true),

  /* --- sets --- */

  SADD: cmd(2, (db, a) => {
    const entry = db.ensure(a[0], 'set', new Set());
    let n = 0;
    for (const m of a.slice(1)) if (!entry.value.has(m)) { entry.value.add(m); n++; }
    return R.int(n);
  }, true),

  SREM: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'set');
    if (!entry) return R.int(0);
    let n = 0;
    for (const m of a.slice(1)) if (entry.value.delete(m)) n++;
    if (!entry.value.size) db.keys.delete(a[0]);
    return R.int(n);
  }, true),

  SMEMBERS: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'set');
    return R.array(entry ? [...entry.value].sort().map(R.bulk) : []);
  }),

  SCARD: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'set');
    return R.int(entry ? entry.value.size : 0);
  }),

  SISMEMBER: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'set');
    return R.int(entry && entry.value.has(a[1]) ? 1 : 0);
  }),

  SINTER: cmd(1, (db, a) => R.array(setOp(db, a, 'inter').map(R.bulk))),
  SUNION: cmd(1, (db, a) => R.array(setOp(db, a, 'union').map(R.bulk))),
  SDIFF:  cmd(1, (db, a) => R.array(setOp(db, a, 'diff').map(R.bulk))),

  SPOP: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'set');
    if (!entry || !entry.value.size) return R.nil();
    const members = [...entry.value];
    const picked = members[Math.floor(Math.random() * members.length)];
    entry.value.delete(picked);
    if (!entry.value.size) db.keys.delete(a[0]);
    return R.bulk(picked);
  }, true),

  /* --- sorted sets --- */

  ZADD: cmd(3, (db, a) => {
    const entry = db.ensure(a[0], 'zset', new Map());
    let added = 0;
    for (let i = 1; i + 1 < a.length; i += 2) {
      const score = parseFloatStrict(a[i]);
      if (!entry.value.has(a[i + 1])) added++;
      entry.value.set(a[i + 1], score);
    }
    return R.int(added);
  }, true),

  ZSCORE: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry || !entry.value.has(a[1])) return R.nil();
    return R.bulk(String(entry.value.get(a[1])));
  }),

  ZCARD: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    return R.int(entry ? entry.value.size : 0);
  }),

  ZREM: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.int(0);
    let n = 0;
    for (const m of a.slice(1)) if (entry.value.delete(m)) n++;
    if (!entry.value.size) db.keys.delete(a[0]);
    return R.int(n);
  }, true),

  ZINCRBY: cmd(3, (db, a) => {
    const entry = db.ensure(a[0], 'zset', new Map());
    const next = (entry.value.get(a[2]) ?? 0) + parseFloatStrict(a[1]);
    entry.value.set(a[2], next);
    return R.bulk(String(next));
  }, true),

  ZRANK: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.nil();
    const i = byScore(entry.value).indexOf(a[1]);
    return i < 0 ? R.nil() : R.int(i);
  }),

  ZREVRANK: cmd(2, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.nil();
    const ordered = byScore(entry.value).reverse();
    const i = ordered.indexOf(a[1]);
    return i < 0 ? R.nil() : R.int(i);
  }),

  ZCOUNT: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.int(0);
    const lo = parseFloatStrict(a[1]);
    const hi = parseFloatStrict(a[2]);
    return R.int([...entry.value.values()].filter((s) => s >= lo && s <= hi).length);
  }),

  ZRANGE:    cmd(3, (db, a) => zrange(db, a, false)),
  ZREVRANGE: cmd(3, (db, a) => zrange(db, a, true)),

  ZRANGEBYSCORE: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.array([]);
    const lo = parseFloatStrict(a[1].replace('(', ''));
    const hi = parseFloatStrict(a[2].replace('(', ''));
    const exLo = a[1].startsWith('(');
    const exHi = a[2].startsWith('(');
    const withScores = a.some((x) => x.toUpperCase() === 'WITHSCORES');

    const out = [];
    for (const m of byScore(entry.value)) {
      const s = entry.value.get(m);
      if (exLo ? s <= lo : s < lo) continue;
      if (exHi ? s >= hi : s > hi) continue;
      out.push(R.bulk(m));
      if (withScores) out.push(R.bulk(String(s)));
    }
    return R.array(out);
  }),

  ZREMRANGEBYSCORE: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'zset');
    if (!entry) return R.int(0);
    const lo = parseFloatStrict(a[1]);
    const hi = parseFloatStrict(a[2]);
    let n = 0;
    for (const [m, s] of [...entry.value]) {
      if (s >= lo && s <= hi) { entry.value.delete(m); n++; }
    }
    if (!entry.value.size) db.keys.delete(a[0]);
    return R.int(n);
  }, true),

  /* --- streams --- */

  XADD: cmd(3, (db, a) => {
    const entry = db.ensure(a[0], 'stream', []);
    const id = a[1] === '*' ? `${Date.now()}-${db.streamSeq++}` : a[1];
    const fields = new Map();
    for (let i = 2; i + 1 < a.length; i += 2) fields.set(a[i], a[i + 1]);
    entry.value.push({ id, fields });
    return R.bulk(id);
  }, true),

  XLEN: cmd(1, (db, a) => {
    const entry = db.typed(a[0], 'stream');
    return R.int(entry ? entry.value.length : 0);
  }),

  XRANGE: cmd(3, (db, a) => {
    const entry = db.typed(a[0], 'stream');
    if (!entry) return R.array([]);
    return R.array(entry.value.map((e) => {
      const flat = [];
      for (const [f, v] of e.fields) flat.push(R.bulk(f), R.bulk(v));
      return R.array([R.bulk(e.id), R.array(flat)]);
    }));
  }),
};

function incrBy(db, key, delta) {
  const entry = db.ensure(key, 'string', '0');
  const next = parseInteger(entry.value === '' ? '0' : entry.value) + delta;
  entry.value = String(next);
  return R.int(next);
}

function popFrom(db, key, side) {
  const entry = db.typed(key, 'list');
  if (!entry || !entry.value.length) return R.nil();
  const v = side === 'start' ? entry.value.shift() : entry.value.pop();
  if (!entry.value.length) db.keys.delete(key);
  return R.bulk(v);
}

function setOp(db, keys, op) {
  const sets = keys.map((k) => {
    const entry = db.typed(k, 'set');
    return entry ? entry.value : new Set();
  });
  const [first, ...others] = sets;
  let result = [...first];
  if (op === 'inter') result = result.filter((m) => others.every((s) => s.has(m)));
  if (op === 'diff')  result = result.filter((m) => others.every((s) => !s.has(m)));
  if (op === 'union') result = [...new Set(sets.flatMap((s) => [...s]))];
  return result.sort();
}

function zrange(db, a, reversed) {
  const entry = db.typed(a[0], 'zset');
  if (!entry) return R.array([]);
  let ordered = byScore(entry.value);
  if (reversed) ordered.reverse();

  const range = resolveRange(a[1], a[2], ordered.length);
  if (!range) return R.array([]);
  const withScores = a.some((x) => x.toUpperCase() === 'WITHSCORES');

  const out = [];
  for (const m of ordered.slice(range[0], range[1] + 1)) {
    out.push(R.bulk(m));
    if (withScores) out.push(R.bulk(String(entry.value.get(m))));
  }
  return R.array(out);
}

/* ── input parsing and reply rendering ──────────────────────────── */

/** Split a command line using redis-cli's quoting rules. */
export function tokenize(line) {
  const args = [];
  let current = '';
  let started = false;

  const flush = () => {
    if (started) { args.push(current); current = ''; started = false; }
  };

  for (let i = 0; i < line.length; i++) {
    const ch = line[i];

    if (ch === ' ' || ch === '\t') { flush(); continue; }

    if (ch === '"') {
      started = true;
      i++;
      for (; i < line.length && line[i] !== '"'; i++) {
        if (line[i] !== '\\' || i + 1 >= line.length) { current += line[i]; continue; }
        i++;
        const escapes = { n: '\n', r: '\r', t: '\t', b: '\b' };
        if (line[i] === 'x' && i + 2 < line.length) {
          current += String.fromCharCode(parseInt(line.slice(i + 1, i + 3), 16));
          i += 2;
        } else {
          current += escapes[line[i]] ?? line[i];
        }
      }
      if (i >= line.length) throw new Error('unbalanced double quote');
      continue;
    }

    if (ch === "'") {
      started = true;
      i++;
      for (; i < line.length && line[i] !== "'"; i++) {
        if (line[i] === '\\' && line[i + 1] === "'") i++;
        current += line[i];
      }
      if (i >= line.length) throw new Error('unbalanced single quote');
      continue;
    }

    started = true;
    current += ch;
  }
  flush();
  return args;
}

/** Render a reply the way redis-cli prints it. */
export function formatReply(reply, depth = 0) {
  const indent = '   '.repeat(depth);
  switch (reply.kind) {
    case 'status':  return reply.value;
    case 'error':   return `(error) ${reply.value}`;
    case 'integer': return `(integer) ${reply.value}`;
    case 'nil':     return '(nil)';
    case 'bulk':    return `"${reply.value}"`;
    case 'array':
      if (!reply.value.length) return '(empty array)';
      return reply.value.map((item, i) => {
        const label = `${indent}${i + 1}) `;
        const body = formatReply(item, depth + 1);
        return body.includes('\n') ? `${label}${body.trimStart()}` : label + body;
      }).join('\n');
    default:
      return String(reply.value);
  }
}

export const COMMAND_NAMES = Object.keys(COMMANDS).sort();
