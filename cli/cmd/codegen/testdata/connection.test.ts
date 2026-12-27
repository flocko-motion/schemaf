// Tests of connection.gen.ts with a fake fetch and clock. Run by
// TestConnectionTS (connection_test.go) in a directory with the generated file.
import assert from "node:assert/strict";
import { afterEach, beforeEach, mock, test } from "node:test";

type Module = typeof import("./connection.gen.ts");
type Reply = Response | Error | "hang";
type Sent = { method: string; url: string; key: string | null; body: unknown; at: number };

const ORIGIN = "http://app.test";
const APP = { "X-Schemaf-Version": "1.0.0" };
const realFetch = globalThis.fetch;

const ok = (body = "{}") => new Response(body, { status: 200, headers: APP });
const proxy = (status: number) => new Response("<html>", { status });
const down = () => new TypeError("Failed to fetch");

let m: Module; // a fresh module per test: its state is module-wide
let loads = 0;
let calls: Sent[]; // without the probes
let probes: number[]; // their times
let onCall: (n: number, sent: Sent) => Reply | Promise<Reply>;
let onProbe: (n: number) => Reply;
let states: string[];

function answer(reply: Reply, signal?: AbortSignal | null): Promise<Response> {
  if (reply === "hang") {
    return new Promise((_, reject) => {
      signal?.addEventListener("abort", () => reject(signal.reason));
    });
  }
  return reply instanceof Error ? Promise.reject(reply) : Promise.resolve(reply);
}

beforeEach(async () => {
  mock.timers.enable({ apis: ["setTimeout", "Date"], now: 0 });
  calls = [];
  probes = [];
  states = [];
  onCall = () => ok();
  onProbe = () => ok();
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = input instanceof Request ? input.url : String(input);
    if (url === `${ORIGIN}/api/config`) {
      probes.push(Date.now());
      return answer(onProbe(probes.length), init?.signal);
    }
    const sent: Sent = {
      method: (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase(),
      url,
      key: new Headers(init?.headers).get("Idempotency-Key"),
      body: input instanceof Request ? await input.text() : init?.body,
      at: Date.now(),
    };
    calls.push(sent);
    return answer(await onCall(calls.length, sent), init?.signal);
  }) as typeof fetch;
  m = (await import(`./connection.gen.ts?${++loads}`)) as Module;
  m.connection.subscribe((s) => states.push(s));
});

afterEach(() => {
  mock.timers.reset();
  globalThis.fetch = realFetch;
});

// settle lets everything that needs no timer happen.
async function settle() {
  for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r));
}

// advance moves the clock in small steps, so timers set on the way fire too.
async function advance(ms: number) {
  await settle();
  for (let left = ms; left > 0; left -= 500) {
    mock.timers.tick(Math.min(500, left));
    await settle();
  }
}

// track follows a call without leaving its rejection unhandled.
function track(p: Promise<Response>) {
  const t: { value?: Response; error?: any; done: boolean } = { done: false };
  p.then(
    (v) => ((t.value = v), (t.done = true)),
    (e) => ((t.error = e), (t.done = true)),
  );
  return t;
}

const get = (init?: RequestInit) => track(m.apiFetch(`${ORIGIN}/api/games`, init));
const post = (init?: RequestInit) =>
  track(m.apiFetch(`${ORIGIN}/api/games`, { method: "POST", body: "chess", ...init }));

test("an answered call changes nothing", async () => {
  const c = get();
  await settle();
  assert.equal(await c.value!.text(), "{}");
  assert.deepEqual([states, probes, calls[0]!.key], [[], [], null]);
});

test("a write carries one key across its resends, each call its own", async () => {
  onCall = (n) => (n <= 2 ? down() : ok("done"));
  const c = post();
  await advance(5000);
  assert.equal(await c.value!.text(), "done");
  assert.equal(calls.length, 3);
  assert.match(calls[0]!.key!, /^[0-9a-f]{32}$/);
  assert.deepEqual(new Set(calls.map((s) => s.key)).size, 1);
  assert.deepEqual(calls.map((s) => s.body), ["chess", "chess", "chess"]);
  post();
  await settle();
  assert.notEqual(calls[3]!.key, calls[0]!.key);
});

test("every write method carries a key, a caller's own key is kept", async () => {
  for (const method of ["POST", "PUT", "PATCH", "DELETE"]) get({ method });
  get({ method: "HEAD" });
  get({ method: "PUT", headers: { "Idempotency-Key": "mine" } });
  await settle();
  assert.deepEqual(calls.map((s) => (s.key === null ? null : s.key.length)), [32, 32, 32, 32, null, 4]);
});

test("unreachable: held, probed at growing intervals, then resent", async () => {
  onCall = (n) => (n === 1 ? down() : ok());
  onProbe = (n) => (n <= 7 ? down() : ok());
  const c = get();
  await advance(34000);
  assert.equal(m.connection.state, "unreachable");
  assert.deepEqual([c.done, calls.length], [false, 1]);
  await advance(1500);
  assert.deepEqual(probes, [0, 1000, 3000, 7000, 15000, 25000, 35000].concat(probes.slice(7)));
  await advance(10000);
  assert.deepEqual([c.value?.status, states, calls.length], [200, ["unreachable", "online"], 2]);
});

test("unavailable: 502, 503 and 504 from a proxy, but not from the app", async () => {
  for (const status of [502, 503, 504]) {
    states.length = 0;
    calls.length = 0;
    onCall = (n) => (n === 1 ? proxy(status) : ok());
    const c = get();
    await settle();
    assert.deepEqual([c.value?.status, states], [200, ["unavailable", "online"]], `proxy ${status}`);

    states.length = 0;
    onCall = () =>
      new Response(JSON.stringify({ error: "Bad", code: "own_code", id: "abc" }), { status, headers: APP });
    const own = get();
    await settle();
    assert.ok(own.error instanceof m.ServerError && own.error instanceof m.ApiError);
    assert.deepEqual(
      [own.error.status, own.error.code, own.error.message, own.error.id, states],
      [status, "own_code", "Bad", "abc", []],
    );
  }
});

test("a probe a proxy answers doesn't count, whatever its status", async () => {
  onCall = (n) => (n === 1 ? down() : ok());
  onProbe = (n) => (n === 1 ? proxy(200) : ok());
  get();
  await settle();
  assert.equal(m.connection.state, "unavailable");
  await advance(1000);
  assert.deepEqual(states, ["unreachable", "unavailable", "online"]);
});

test("a hanging call keeps waiting while the probe succeeds", async () => {
  let reply!: (r: Reply) => void;
  onCall = () => new Promise<Reply>((r) => (reply = r));
  const c = post();
  await advance(9500);
  assert.equal(probes.length, 0);
  await advance(6 * 60 * 1000); // past the write limit: the server is working on it
  assert.ok(probes.length > 30);
  assert.deepEqual([c.done, calls.length, states], [false, 1, []]);
  reply(ok("slow"));
  await settle();
  assert.equal(await c.value!.text(), "slow");
});

test("a hanging call is aborted and held when the probe fails or hangs too", async () => {
  for (const probe of [down(), "hang"] as Reply[]) {
    states.length = 0;
    calls.length = 0;
    probes.length = 0;
    onCall = (n) => (n === 1 ? "hang" : ok());
    onProbe = (n) => (n === 1 ? probe : ok());
    const c = post();
    await advance(25000);
    assert.deepEqual([c.value?.status, states, calls.length], [200, ["unreachable", "online"], 2]);
    assert.equal(calls[0]!.key, calls[1]!.key);
  }
});

test("a write that was sent is given up 5 minutes after its first send", async () => {
  onCall = down;
  onProbe = down;
  const c = post();
  await advance(299000);
  assert.equal(c.done, false);
  await advance(1000);
  assert.ok(c.error instanceof m.ConnectionLostError);
  assert.equal(c.error.message.includes("POST /api/games"), true);
  onProbe = () => ok();
  onCall = () => ok();
  await advance(20000);
  assert.equal(calls.length, 1, "nothing is resent after giving up");
});

test("a write that fails with the server reachable is resent with pauses, up to the limit", async () => {
  onCall = () => proxy(504);
  const c = post();
  await advance(300000);
  assert.ok(c.error instanceof m.ConnectionLostError);
  assert.ok(calls.length > 20 && calls.length < 40, `${calls.length} sends`);
  assert.ok(calls.at(-1)!.at < 300000);
});

test("calls started while not online wait as long as it takes", async () => {
  onCall = down;
  onProbe = down;
  const first = get();
  await settle();
  const write = post();
  const read = get();
  await advance(20 * 60 * 1000);
  assert.deepEqual([first.done, write.done, read.done, calls.length], [false, false, false, 1]);
  onCall = () => ok();
  onProbe = () => ok();
  await advance(10000);
  assert.deepEqual([first, write, read].map((c) => c.value?.status), [200, 200, 200]);
  assert.equal(calls.length, 4);
});

test("a read is given up after 3 resends with the server reachable", async () => {
  onCall = () => proxy(504);
  const c = get();
  await advance(60000);
  assert.ok(c.error instanceof m.ConnectionLostError);
  assert.equal(calls.length, 4);
});

test("an outage doesn't count towards the 3 resends", async () => {
  onCall = (n) => (n <= 6 ? down() : ok());
  onProbe = (n) => (n % 2 === 1 ? down() : ok()); // one failed probe per failed send
  const c = get();
  await advance(120000);
  assert.deepEqual([c.value?.status, calls.length], [200, 7]);
});

test("the caller's signal ends a waiting call and a running one", async () => {
  onProbe = down;
  for (const reply of [down(), "hang"] as Reply[]) {
    onCall = () => reply;
    const ctl = new AbortController();
    const c = post({ signal: ctl.signal });
    await settle();
    assert.equal(c.done, false);
    ctl.abort();
    await settle();
    assert.equal(c.error?.name, "AbortError");
  }
  const before = calls.length;
  const aborted = get({ signal: AbortSignal.abort() });
  await settle();
  assert.deepEqual([aborted.error?.name, calls.length], ["AbortError", before]);
});

test("an abort is no outage", async () => {
  onCall = () => "hang";
  const ctl = new AbortController();
  get({ signal: ctl.signal });
  await settle();
  ctl.abort();
  await settle();
  assert.deepEqual([states, probes], [[], []]);
});

test("retryNow and the browser's online event probe at once", async () => {
  const events = new EventTarget();
  const g = globalThis as any;
  g.addEventListener = events.addEventListener.bind(events);
  g.removeEventListener = events.removeEventListener.bind(events);
  try {
    m.connection.retryNow(); // online: nothing to do
    assert.equal(probes.length, 0);
    for (const trigger of [m.connection.retryNow, () => events.dispatchEvent(new Event("online"))]) {
      probes.length = 0;
      calls.length = 0;
      onCall = (n) => (n === 1 ? down() : ok());
      onProbe = down;
      const c = get();
      await advance(16000);
      const n = probes.length;
      onProbe = () => ok();
      trigger();
      await settle();
      assert.deepEqual([probes.length, c.value?.status, m.connection.state], [n + 1, 200, "online"]);
    }
    events.dispatchEvent(new Event("online"));
    assert.equal(m.connection.state, "online");
  } finally {
    delete g.addEventListener;
    delete g.removeEventListener;
  }
});

test("answers with an error status throw ApiError or ServerError", async () => {
  onCall = () =>
    new Response('{"error":"needs a head","code":"last_head"}', { status: 409, headers: APP });
  const conflict = get();
  await settle();
  assert.ok(conflict.error instanceof m.ApiError && !(conflict.error instanceof m.ServerError));
  assert.deepEqual(
    [conflict.error.status, conflict.error.code, conflict.error.message],
    [409, "last_head", "needs a head"],
  );

  onCall = () => new Response("<h1>413</h1>", { status: 413, statusText: "Too Large" });
  const html = post();
  await settle();
  assert.ok(html.error instanceof m.ApiError);
  assert.deepEqual([html.error.status, html.error.code, html.error.message], [413, "", "Too Large"]);

  onCall = () => proxy(500);
  const server = get();
  await settle();
  assert.ok(server.error instanceof m.ServerError);
  assert.deepEqual([server.error.id, server.error.message, calls.length, states], ["", "HTTP 500", 3, []]);
});

// breaking is a response whose connection breaks in the middle of the body.
function breaking(headers: Record<string, string> = {}) {
  let n = 0;
  const body = new ReadableStream({
    pull(c) {
      if (n++ === 0) c.enqueue(new TextEncoder().encode("ha"));
      else c.error(new TypeError("network error"));
    },
  });
  return new Response(body, { headers: { ...APP, ...headers } });
}

test("clientFetch carries a connection that breaks mid-body, apiFetch returns before", async () => {
  onCall = (n) => (n === 1 ? breaking() : ok("whole"));
  const c = track(m.clientFetch(`${ORIGIN}/api/games`));
  await settle();
  assert.equal(await c.value!.text(), "whole");
  assert.equal(calls.length, 2);

  onCall = () => breaking();
  const raw = get();
  await settle();
  await assert.rejects(raw.value!.text());
  assert.equal(calls.length, 3);
});

test("clientFetch doesn't wait for the end of an event stream", async () => {
  onCall = () => new Response(new ReadableStream({}), { headers: { ...APP, "Content-Type": "text/event-stream" } });
  const c = track(m.clientFetch(`${ORIGIN}/api/events`));
  await settle();
  assert.equal(c.value?.status, 200);
});

test("a ReadableStream body is sent once", async () => {
  onCall = down;
  const body = new Response("x").body!;
  const c = post({ body, duplex: "half" } as RequestInit);
  await settle();
  assert.ok(c.error instanceof m.ConnectionLostError);
  assert.equal(calls.length, 1);
});

test("a Request as input is resent with its method, headers and body", async () => {
  onCall = (n) => (n === 1 ? down() : ok());
  const c = track(m.apiFetch(new Request(`${ORIGIN}/api/games`, { method: "PUT", body: "go" })));
  await settle();
  assert.equal(c.value?.status, 200);
  assert.deepEqual(calls.map((s) => [s.method, s.body, s.key?.length]), [["PUT", "go", 32], ["PUT", "go", 32]]);
  assert.equal(calls[0]!.key, calls[1]!.key);
});

test("a request fetch can't build throws at once", async () => {
  await assert.rejects(m.apiFetch("/no/origin/in/node"), TypeError);
  await assert.rejects(m.apiFetch(`${ORIGIN}/x`, { body: "x" }), TypeError);
  assert.deepEqual([calls, states], [[], []]);
});

test("a call failing while a probe is under way doesn't strand the client", async () => {
  const replies: ((r: Reply) => void)[] = [];
  let endProbe!: () => void;
  const inner = globalThis.fetch;
  globalThis.fetch = ((input: any, init: any) => {
    if (String(input).endsWith("/api/config") && probes.length === 0) {
      probes.push(Date.now());
      return new Promise((_, reject) => (endProbe = () => reject(down())));
    }
    return inner(input, init);
  }) as typeof fetch;
  onCall = (n) => (n === 1 ? "hang" : n <= 3 ? new Promise<Reply>((r) => replies.push(r)) : ok());
  const slow = get();
  await advance(10000); // the probe for the hanging call is under way
  const answered = get();
  const failing = get();
  await settle();
  replies[0]!(ok());
  await settle();
  replies[1]!(down());
  await settle();
  endProbe();
  await advance(3000);
  assert.deepEqual([answered.value?.status, failing.value?.status, slow.value?.status], [200, 200, 200]);
});

test("a listener that throws or unsubscribes doesn't disturb the others", async () => {
  const error = mock.method(console, "error", () => {});
  const seen: string[] = [];
  m.connection.subscribe(() => {
    throw new Error("listener");
  });
  const stop = m.connection.subscribe((s) => seen.push(s));
  onCall = (n) => (n === 1 ? down() : ok());
  const c = get();
  await settle();
  stop();
  calls.length = 0;
  get();
  await settle();
  assert.deepEqual([c.value?.status, seen], [200, ["unreachable", "online"]]);
  assert.equal(error.mock.callCount() > 0, true);
  error.mock.restore();
});

// crowd makes the fake fetch open at most 6 connections, as a browser does
// over HTTP/1.1; everything beyond waits inside the browser. Calls take ms.
function crowd(ms: number, serverUp = () => true) {
  let open = 0;
  const line: (() => void)[] = [];
  globalThis.fetch = ((input: any, init: RequestInit) =>
    new Promise<Response>((resolve, reject) => {
      const isProbe = String(input).endsWith("/api/config");
      let holds = false;
      const leave = () => {
        if (holds) open--;
        holds = false;
        line.shift()?.();
      };
      const start = () => {
        if (init.signal!.aborted) return line.shift()?.();
        holds = true;
        open++;
        if (!isProbe) calls.push({ method: init.method ?? "GET", url: String(input), key: null, body: null, at: Date.now() });
        if (!serverUp()) return; // hangs
        setTimeout(() => {
          if (!holds) return;
          leave();
          resolve(ok());
        }, isProbe ? 10 : ms);
      };
      init.signal!.addEventListener("abort", () => {
        reject(init.signal!.reason);
        if (holds) leave();
      });
      if (open < 6) start();
      else line.push(start);
    })) as typeof fetch;
}

test("slow calls that take up the browser's connections are no outage", async () => {
  crowd(60000);
  const slow = Array.from({ length: 8 }, () => get());
  await advance(130000);
  assert.deepEqual(slow.map((c) => c.value?.status), Array(8).fill(200));
  assert.deepEqual(states, []);
  assert.ok(calls.length <= 10, `${calls.length} sends for 8 calls`);
});

test("many hanging calls on a dead connection are an outage", async () => {
  let up = false;
  crowd(1000, () => up);
  const all = Array.from({ length: 8 }, () => get());
  await advance(35000);
  assert.equal(m.connection.state, "unreachable");
  up = true;
  await advance(40000);
  assert.deepEqual(all.map((c) => c.value?.status), Array(8).fill(200));
  assert.deepEqual(states, ["unreachable", "online"]);
});
