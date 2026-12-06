import { createServer, type Server } from 'node:http';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';

import { Approve, Reject, SignatureRequired, StreamInterrupted, connect, type SignPrompt } from '../src/connection.js';
import { AgentOvenAPIError, BudgetExceededError } from '../src/pro-client.js';

/** A scripted control plane: each route has replies served in order (the last repeats), or a function. */
type Reply = [number, unknown] | ((req: Seen) => Promise<[number, unknown]> | [number, unknown]);
interface Seen { method: string; path: string; headers: Record<string, any>; body: any }

let server: Server;
let url = '';
let routes = new Map<string, Reply[]>();
let seen: Seen[] = [];
const on = (method: string, path: string, ...replies: Reply[]) => routes.set(`${method} ${path}`, replies);
const sent = (method: string, path: string) => seen.filter((r) => r.method === method && r.path === path);

beforeAll(async () => {
  server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on('data', (c) => chunks.push(c));
    req.on('end', async () => {
      const raw = Buffer.concat(chunks).toString();
      const rec: Seen = { method: req.method!, path: req.url!, headers: req.headers, body: raw ? JSON.parse(raw) : undefined };
      seen.push(rec);
      let replies = routes.get(`${rec.method} ${rec.path}`);
      if (!replies && rec.path.startsWith('/api/v1/approvals/pending?session_id=run-')) replies = [[200, { approvals: [] }]];
      let reply: Reply = replies ? (replies.length > 1 ? replies.shift()! : replies[0]) : [404, { error: `no route ${rec.method} ${rec.path}` }];
      const [status, body] = typeof reply === 'function' ? await reply(rec) : reply;
      res.writeHead(status, { 'Content-Type': typeof body === 'string' ? 'text/event-stream' : 'application/json' });
      res.end(typeof body === 'string' ? body : JSON.stringify(body));
    });
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  url = `http://127.0.0.1:${(server.address() as { port: number }).port}`;
});
afterAll(() => { server.closeAllConnections(); server.close(); });
beforeEach(() => { routes = new Map(); seen = []; });

function approval(gate = 'tool_approval', signature = false, run = 'r1', extra: Record<string, unknown> = {}) {
  const recipe = gate === 'recipe_gate';
  const record = recipe ? `${run}:pay` : run;
  return {
    id: record, record_id: record, gate, kind: recipe ? 'recipe' : 'agent', run_id: run, agent: recipe ? '' : 'bot',
    title: 'bot wants to run a tool', signature_required: signature,
    details: { turn: 1, tool_calls: [{ id: 'c1', name: 'refund', arguments: { amount: 4 } }] },
    decide: { method: 'POST', path: recipe ? `/api/v1/approvals/${run}/pay` : `/api/v1/agents/bot/runs/${run}/resume`, note_field: recipe ? 'comments' : 'note' },
    ...extra,
  };
}
const RESUME = '/api/v1/agents/bot/runs/r1/resume';
function pausedRun(item = approval()) {
  on('POST', '/api/v1/agents/bot/invoke', [202, { status: 'paused', trace_id: 'r1', session_id: 's1' }]);
  on('GET', '/api/v1/approvals/pending?run_id=r1', [200, { approvals: [item] }]);
  on('POST', RESUME, [200, { status: 'completed', response: 'done', trace_id: 'r1' }]);
}
const bot = (options: Parameters<typeof connect>[1] = {}) => connect(url, { token: 't', pollIntervalMs: 20, ...options }).agent('bot');

describe('connect', () => {
  it('takes no credential in the URL, and nothing it does not know', () => {
    for (const bad of ['http://h?api_key=s', 'http://h?token=s', 'http://user:s@h', 'h:8080', 'ftp://h', 'http://h?kitchen=a&auth=sso']) {
      expect(() => connect(bad), bad).toThrow();
    }
    expect(() => connect('http://h?kitchen=a', { kitchen: 'b' })).toThrow();
    expect(() => connect('http://h', { apiKey: 'a', token: 'b' })).toThrow();
  });

  it('sends the kitchen from the URL and the credential in a header, and refuses use after close', async () => {
    on('GET', '/api/v1/approvals/pending', [200, { approvals: [] }]);
    const conn = connect(`${url}?kitchen=gxp`, { token: 'person' });
    expect(await conn.approvals()).toEqual([]);
    expect(seen[0].headers['x-kitchen']).toBe('gxp');
    expect(seen[0].headers.authorization).toBe('Bearer person');
    conn.close();
    await expect(conn.approvals()).rejects.toThrow('closed');
  });
});

describe('decisions', () => {
  it('sends the comment in the field the server names, and refuses a path outside the API', async () => {
    pausedRun();
    const run = await bot().run('go');
    expect(run.paused).toBe(true);
    await run.reject('too much');
    expect(sent('POST', RESUME)[0].body).toEqual({ approved: false, note: 'too much' });
    expect(run.output).toBe('done');

    const evil = approval();
    evil.decide.path = 'https://elsewhere.example/steal';
    on('GET', '/api/v1/approvals/pending', [200, { approvals: [evil] }]);
    const [a] = await connect(url).approvals();
    await expect(a.approve()).rejects.toThrow('how this approval is decided');
  });

  it('lets only Approve, Reject or nothing decide', async () => {
    for (const answer of [true, false, 'yes', 1, { comment: 'x' }]) {
      pausedRun();
      await expect(bot({ onApproval: () => answer as never }).run('go')).rejects.toThrow(TypeError);
    }
    expect(sent('POST', RESUME)).toHaveLength(0);
    pausedRun();
    expect((await bot({ onApproval: async () => undefined }).run('go')).paused).toBe(true);
    expect(sent('POST', RESUME)).toHaveLength(0);
  });

  it('treats a budget pause as a pause and a budget stop as an error', async () => {
    on('POST', '/api/v1/agents/bot/invoke', [402, { error: 'run_budget_exhausted', status: 'paused', trace_id: 'r1' }]);
    on('GET', '/api/v1/approvals/pending?run_id=r1', [200, { approvals: [approval('budget_extension')] }]);
    on('POST', RESUME, [200, { status: 'completed', response: 'ok' }]);
    const run = await bot().run('go');
    await run.pending[0].approve('more', { extend: { add_cost_usd: 2 } });
    expect(sent('POST', RESUME)[0].body).toEqual({ approved: true, note: 'more', extend: { add_cost_usd: 2 } });
    on('POST', '/api/v1/agents/bot/invoke', [402, { error: 'run_budget_exhausted', status: 'stopped' }]);
    await expect(bot().run('go')).rejects.toBeInstanceOf(BudgetExceededError);
    on('POST', '/api/v1/agents/bot/invoke', [404, { error: 'session x not found' }]);
    await expect(bot().run('go', { sessionId: 'x' })).rejects.toBeInstanceOf(AgentOvenAPIError);
  });
});

describe('signatures', () => {
  const signed = (reauth: string) => {
    pausedRun(approval('tool_approval', true));
    on('POST', '/api/v1/signatures/challenge', [200, { reauth, subject: { digest: 'd1', title: 'Decide', display: {} } }]);
  };
  const device = () => on('POST', '/api/v1/signatures/device', [201, { device_code: 'dc', user_code: 'WXYZ', verification_url_complete: 'https://x/sign/k/WXYZ', interval: 0.01, expires_in: 30 }]);

  it('signs with a password over what the decision carries', async () => {
    signed('password');
    on('POST', '/api/v1/signatures/token', [200, { signing_token: 'tok-1' }]);
    const run = await bot({ onSign: () => 'pw' }).run('go');
    await run.approve('because');
    expect(sent('POST', '/api/v1/signatures/challenge')[0].body).toEqual({ gate: 'tool_approval', record_id: 'r1', meaning: 'approved', payload: { note: 'because' } });
    expect(sent('POST', RESUME)[0].headers['x-signing-token']).toBe('tok-1');
  });

  it.each([['oidc', false], ['saml', false], ['password', true]])('signs in the browser for %s (signInBrowser %s)', async (reauth, inBrowser) => {
    signed(reauth);
    device();
    on('POST', '/api/v1/signatures/device/token', [400, { error: 'authorization_pending' }], [200, { signing_token: 'tok-sso' }]);
    const prompts: SignPrompt[] = [];
    const run = await bot({ signInBrowser: inBrowser as boolean, onSign: (p) => { prompts.push(p); } }).run('go');
    await run.approve();
    expect(prompts.map((p) => [p.method, p.userCode])).toEqual([['device', 'WXYZ']]);
    expect(sent('POST', '/api/v1/signatures/token')).toHaveLength(0);
    expect(sent('POST', RESUME)[0].headers['x-signing-token']).toBe('tok-sso');
  });

  it('decides nothing when the signature is refused, expires, cannot be captured or is declined', async () => {
    for (const code of ['access_denied', 'expired_token']) {
      signed('oidc');
      device();
      on('POST', '/api/v1/signatures/device/token', [400, { error: code }]);
      await expect((await bot({ onSign: () => {} }).run('go')).approve()).rejects.toBeInstanceOf(SignatureRequired);
    }
    routes = new Map();
    signed('oidc');
    await expect((await bot({ onSign: () => {} }).run('go')).approve()).rejects.toThrow('dashboard');
    signed('password');
    await expect((await bot().run('go')).approve()).rejects.toThrow('onSign');
    await expect((await bot({ onSign: () => undefined }).run('go')).approve()).rejects.toThrow('no password');
    expect(sent('POST', RESUME)).toHaveLength(0);
  });
});

describe('streams', () => {
  const sse = (...frames: unknown[]) => frames.map((f) => `data: ${JSON.stringify(f)}\n\n`).join('');
  const STREAM = '/api/v1/agents/bot/invoke/stream';

  it('reads the control plane loop and a hosted process alike', async () => {
    on('POST', STREAM, [200, sse({ type: 'turn_start' }, { type: 'tool_call', name: 'refund', args: { amount: 4 } },
      { type: 'tool_result', name: 'refund', result: 'issued' }, { type: 'token', content: 'All ' }, { type: 'token', content: 'done' },
      { type: 'done', usage: { total_tokens: 3 } })]);
    const stream = bot().stream('go');
    const events = [];
    for await (const e of stream) events.push(e);
    expect(events.map((e) => e.type)).toEqual(['turn_start', 'tool_call_start', 'tool_call_end', 'token', 'token', 'done']);
    expect(events[1].toolCall).toEqual({ name: 'refund', arguments: { amount: 4 } });
    expect([stream.run.status, stream.run.output, stream.run.usage]).toEqual(['completed', 'All done', { total_tokens: 3 }]);
    await expect(stream[Symbol.asyncIterator]().next()).rejects.toThrow('once');
  });

  it('never reports a stream that stops early as finished', async () => {
    on('POST', STREAM, [200, sse({ type: 'token', content: 'half an ans' })]);
    const stream = bot().stream('go');
    await expect((async () => { for await (const _ of stream) { /* read */ } })()).rejects.toBeInstanceOf(StreamInterrupted);
    expect(stream.run.completed).toBe(false);
  });

  it('announces a pause with its approvals and puts it to the handler', async () => {
    pausedRun();
    on('POST', STREAM, [200, sse({ type: 'turn_start' }, { type: 'paused', trace: { trace_id: 'r1', session_id: 's1' } })]);
    const stream = bot({ onApproval: () => new Approve() }).stream('go');
    const kinds = [];
    for await (const e of stream) kinds.push(e.type);
    expect(kinds).toEqual(['turn_start', 'approval_needed', 'done']);
    expect(stream.run.completed).toBe(true);
  });
});

describe('a hosted call held while the request is open', () => {
  function hosted() {
    let release!: (approved: boolean) => void;
    const decided = new Promise<boolean>((resolve) => { release = resolve; });
    let open = true;
    on('POST', '/api/v1/agents/bot/invoke', async () => { const ok = await decided; return [200, { response: `tool ${ok ? 'ran' : 'refused'}`, trace_id: 'outer' }]; });
    on('GET', '/api/v1/approvals/pending?session_id=conv-1', () => [200, { approvals: open ? [approval('tool_approval', false, 'held')] : [] }]);
    on('GET', '/api/v1/runs/held', [200, { id: 'held', status: 'running', pending: [] }]);
    on('POST', '/api/v1/agents/bot/runs/held/resume', (req) => { open = false; release(req.body.approved); return [200, { status: 'decision_recorded' }]; });
  }

  it('comes back as a paused run that finishes once approved', async () => {
    hosted();
    const run = await bot().run('refund', { sessionId: 'conv-1' });
    expect([run.status, run.pending[0].runId]).toEqual(['paused', 'held']);
    await expect(run.wait({ timeoutMs: 100 })).rejects.toThrow('still waiting');
    await run.approve('ok');
    expect([run.status, run.output, run.id]).toEqual(['completed', 'tool ran', 'outer']);
  });

  it('is put to the handler', async () => {
    hosted();
    const run = await bot({ onApproval: () => new Reject('no') }).run('refund', { sessionId: 'conv-1' });
    expect(run.output).toBe('tool refused');
    expect(sent('POST', '/api/v1/agents/bot/runs/held/resume')[0].body).toEqual({ approved: false, note: 'no' });
  });
});

// A hosted agent's relayed stream may stay open after it says the run ended. The client must still come back,
// whether it reads to the end or leaves the loop early.
describe('a stream the server leaves open', () => {
  async function openEnded(frames: unknown[]) {
    const open = createServer((req, res) => {
      req.resume();
      req.on('end', () => {
        if (req.method === 'GET') {
          res.writeHead(200, { 'Content-Type': 'application/json' });
          res.end('{"approvals":[]}');
          return;
        }
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        for (const f of frames) res.write(`data: ${JSON.stringify(f)}\n\n`); // and never ends
      });
    });
    await new Promise<void>((resolve) => open.listen(0, '127.0.0.1', resolve));
    return { url: `http://127.0.0.1:${(open.address() as { port: number }).port}`, close: () => { open.closeAllConnections(); open.close(); } };
  }

  it('does not hold the caller after done', async () => {
    const s = await openEnded([{ type: 'token', content: 'hi' }, { type: 'done' }]);
    const stream = connect(s.url, { token: 't', pollIntervalMs: 50 }).agent('bot').stream('go');
    const kinds: string[] = [];
    for await (const e of stream) kinds.push(e.type);
    expect([kinds, stream.run.output]).toEqual([['token', 'done'], 'hi']);
    s.close();
  }, 10_000);

  it('does not hold a caller that leaves the loop early', async () => {
    const s = await openEnded([{ type: 'token', content: 'first' }]);
    let seen = '';
    for await (const e of connect(s.url, { token: 't', pollIntervalMs: 50 }).agent('bot').stream('go')) {
      seen = e.content;
      break;
    }
    expect(seen).toBe('first');
    s.close();
  }, 10_000);
});
