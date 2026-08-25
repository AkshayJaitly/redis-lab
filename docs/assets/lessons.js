/* Guided tours through the Redis data model. Each step is prose plus the
   exact commands it talks about, so the reader can run them as they read. */
'use strict';

export const LESSONS = [
  {
    id: 'strings',
    title: 'Strings & expiry',
    blurb: 'The cache primitive: one key, one value, an optional deadline.',
    steps: [
      {
        text: `A Redis string holds up to 512 MB of anything — text, JSON, a
               serialised image. Writing one is a single round trip.`,
        commands: ['SET page:home "<h1>Welcome</h1>"', 'GET page:home'],
      },
      {
        text: `The point of a cache is that entries go away. <code>EX</code>
               attaches a time-to-live at write time, so you never need a
               separate cleanup job.`,
        commands: ['SET session:abc "user=ada" EX 30', 'TTL session:abc'],
      },
      {
        text: `<code>TTL</code> answers <code>-2</code> for a key that does not
               exist and <code>-1</code> for one with no expiry. Those two are
               different answers, and confusing them is a classic bug.`,
        commands: ['TTL page:home', 'TTL nothing:here'],
      },
      {
        text: `<code>INCR</code> is atomic. Two clients incrementing the same
               counter can never lose an update — no read-modify-write, no
               lock. This is the whole basis of Redis rate limiting.`,
        commands: ['INCR views:home', 'INCRBY views:home 10', 'GET views:home'],
      },
      {
        text: `Redis stores small integers differently from text.
               <code>OBJECT ENCODING</code> shows which representation it
               chose — <code>int</code>, <code>embstr</code> or
               <code>raw</code>.`,
        commands: ['OBJECT ENCODING views:home', 'OBJECT ENCODING page:home'],
      },
    ],
  },

  {
    id: 'lists',
    title: 'Lists as queues',
    blurb: 'Push one end, pop the other, and you have a work queue.',
    steps: [
      {
        text: `A list is a doubly linked sequence. Pushing and popping at
               either end is O(1) regardless of length.`,
        commands: ['RPUSH jobs "resize:1" "resize:2" "email:7"', 'LLEN jobs'],
      },
      {
        text: `<code>LRANGE key 0 -1</code> reads the whole list. Negative
               indexes count back from the end, so <code>-1</code> is the last
               element.`,
        commands: ['LRANGE jobs 0 -1', 'LRANGE jobs 0 0', 'LINDEX jobs -1'],
      },
      {
        text: `Push right, pop left, and the list is FIFO — the queue pattern
               behind countless job runners.`,
        commands: ['LPOP jobs', 'LRANGE jobs 0 -1'],
      },
      {
        text: `<code>LTRIM</code> keeps only a window. Combined with
               <code>LPUSH</code> it gives you a fixed-size "last N events"
               log that can never grow without bound.`,
        commands: [
          'LPUSH feed e1 e2 e3 e4 e5',
          'LTRIM feed 0 2',
          'LRANGE feed 0 -1',
        ],
      },
    ],
  },

  {
    id: 'hashes',
    title: 'Hashes as records',
    blurb: 'Field-level reads and writes on a single object.',
    steps: [
      {
        text: `A hash is a key holding many field/value pairs — the natural
               shape for a record you update piecemeal.`,
        commands: ['HSET user:1 name "Ada Lovelace" plan free logins 0'],
      },
      {
        text: `You can read one field without deserialising the whole object.
               That is the advantage over storing JSON in a plain string.`,
        commands: ['HGET user:1 plan', 'HMGET user:1 name plan', 'HGETALL user:1'],
      },
      {
        text: `<code>HINCRBY</code> is atomic per field, so counters can live
               inside the record they describe.`,
        commands: ['HINCRBY user:1 logins 1', 'HINCRBY user:1 logins 1', 'HGET user:1 logins'],
      },
      {
        text: `Deleting the last field deletes the key. In Redis an empty
               aggregate does not exist.`,
        commands: ['HDEL user:1 logins', 'HLEN user:1', 'EXISTS user:1'],
      },
    ],
  },

  {
    id: 'sets',
    title: 'Sets & membership',
    blurb: 'Uniqueness, and the algebra that comes with it.',
    steps: [
      {
        text: `A set stores unique members with no order. Adding a duplicate
               is a no-op, and the reply tells you how many were actually new.`,
        commands: ['SADD tags:post1 go redis cache', 'SADD tags:post1 go', 'SMEMBERS tags:post1'],
      },
      {
        text: `<code>SISMEMBER</code> is O(1) — the fastest way to answer
               "have I seen this before?"`,
        commands: ['SISMEMBER tags:post1 redis', 'SISMEMBER tags:post1 python'],
      },
      {
        text: `Set algebra runs on the server, so you never ship both sets to
               the client to intersect them.`,
        commands: [
          'SADD tags:post2 redis python gateway',
          'SINTER tags:post1 tags:post2',
          'SDIFF tags:post1 tags:post2',
          'SUNION tags:post1 tags:post2',
        ],
      },
    ],
  },

  {
    id: 'zsets',
    title: 'Sorted sets & leaderboards',
    blurb: 'Every member carries a score, and order is maintained for you.',
    steps: [
      {
        text: `A sorted set is a set where each member has a floating-point
               score. Redis keeps it ordered on write, so reads are cheap.`,
        commands: ['ZADD board 980 alice 870 bob 1240 carol 610 dan'],
      },
      {
        text: `<code>ZRANGE</code> reads by rank, ascending.
               <code>ZREVRANGE</code> gives you the top N — the leaderboard
               query, in one command.`,
        commands: ['ZRANGE board 0 -1 WITHSCORES', 'ZREVRANGE board 0 2 WITHSCORES'],
      },
      {
        text: `Ranks are answered directly, so "what position am I?" does not
               require scanning.`,
        commands: ['ZRANK board dan', 'ZREVRANK board carol', 'ZSCORE board bob'],
      },
      {
        text: `Score ranges make a sorted set a time index too: score by
               timestamp, then trim everything older than your window. That is
               a sliding-window rate limiter in two commands.`,
        commands: ['ZADD hits 1000 r1 1050 r2 1100 r3', 'ZREMRANGEBYSCORE hits 0 1049', 'ZRANGE hits 0 -1 WITHSCORES'],
      },
    ],
  },

  {
    id: 'scan',
    title: 'Walking the keyspace',
    blurb: 'Why KEYS * is a production incident and SCAN is not.',
    steps: [
      {
        text: `Redis runs commands on a single thread. <code>KEYS *</code>
               walks every key before answering, blocking every other client
               for the whole traversal.`,
        commands: ['MSET k1 a k2 b k3 c k4 d k5 e', 'KEYS *'],
      },
      {
        text: `<code>SCAN</code> returns a cursor and a small batch. Each call
               is bounded work, so other clients keep being served. A cursor
               of <code>0</code> means the walk is finished.`,
        commands: ['SCAN 0 COUNT 3', 'SCAN 3 COUNT 3'],
      },
      {
        text: `<code>MATCH</code> filters on the server, and
               <code>TYPE</code> narrows to one data type. Filtering happens
               after the batch is taken, so a batch may come back empty while
               the cursor still advances — that is normal.`,
        commands: ['SCAN 0 COUNT 100 MATCH "k*"', 'SCAN 0 COUNT 100 TYPE string'],
      },
    ],
  },

  {
    id: 'patterns',
    title: 'Two real patterns',
    blurb: 'A rate limiter and a cache-aside read, end to end.',
    steps: [
      {
        text: `<b>Fixed-window rate limiter.</b> Increment a counter keyed by
               client and window. The first request in a window sets the TTL;
               the counter then expires on its own.`,
        commands: [
          'INCR rl:ip:1.2.3.4:minute42',
          'EXPIRE rl:ip:1.2.3.4:minute42 60',
          'INCR rl:ip:1.2.3.4:minute42',
          'TTL rl:ip:1.2.3.4:minute42',
        ],
      },
      {
        text: `Compare the counter against your limit in the application. If
               <code>INCR</code> returns more than the limit, reject — the
               whole check is one round trip.`,
        commands: ['GET rl:ip:1.2.3.4:minute42'],
      },
      {
        text: `<b>Cache-aside.</b> Read first. A <code>(nil)</code> is a miss:
               you fetch from the database, then write it back with a TTL so
               the entry cannot go stale forever.`,
        commands: ['GET cache:user:7', 'SET cache:user:7 "{\\"id\\":7,\\"name\\":\\"Ada\\"}" EX 300', 'GET cache:user:7'],
      },
      {
        text: `<code>INFO</code> reports the hit rate. A low one means your
               keys expire faster than they are reused, or your key naming is
               splitting what should be one entry.`,
        commands: ['INFO'],
      },
    ],
  },
];

/** Sample data used by the "Load sample data" button. */
export const SAMPLE_DATA = [
  'SET demo:greeting "hello from redis-lab"',
  'SET demo:session:abc "{\\"user\\":\\"ada\\",\\"role\\":\\"admin\\"}" EX 900',
  'SET demo:counter 41',
  'INCR demo:counter',
  'RPUSH demo:queue job-1 job-2 job-3 job-4',
  'HSET demo:user:1 name "Ada Lovelace" email ada@example.com plan pro',
  'SADD demo:tags go redis protocol cache gateway',
  'ZADD demo:board 980 alice 870 bob 1240 carol 610 dan',
  'XADD demo:events * type login user alice',
  'XADD demo:events * type purchase user bob amount 42.50',
];
