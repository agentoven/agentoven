/**
 * Talk to agents the way an application talks to a database.
 *
 * ```ts
 * import { connect, Approve } from '@agentoven/sdk';
 *
 * const conn = connect('https://agents.example.com', { kitchen: 'finance', apiKey });
 * const s = conn.agent('billing').session();
 * const run = await s.send('Refund order 7');     // resolves when the run finishes, or pauses for a person
 * if (run.paused) {
 *   for (const a of await run.approvals()) console.log(a.title, a.toolCalls);
 *   await run.approve('ok');
 * }
 * console.log(run.output);
 * ```
 *
 * Streaming, the run's id, the two places a run can wait for a person and (where the server asks for one) the
 * electronic signature are handled here. Set `onApproval` to answer pauses as they happen, and `onSign` to
 * capture a signature. Everything else the control plane does is on `conn.client`, a `ProClient`.
 */
import { AgentOvenAPIError, ProClient, SIGNING_TOKEN_HEADER } from './pro-client.js';
import { parseSse, type BudgetExtension } from './tasks.js';

/** Statuses after which a run does not move again. */
const FINISHED = ['completed', 'failed', 'cancelled', 'stalled', 'stopped'];
const PAUSE_EVENTS = ['paused', 'budget_paused', 'stall_paused'];
/** A hosted agent's tool call waits for a person for up to about four minutes with the run's request open. */
const RUN_TIMEOUT_MS = 300_000;
/** A handler that keeps approving a run that keeps pausing is stopped after this many decisions in one call. */
const MAX_DECISIONS = 50;
/** How long a stream is given to close by itself after it says the run ended. */
const CLOSE_GRACE_MS = 2_000;
/** A hosted agent process names its tool frames differently from the control plane's own loop. */
const HOSTED_FRAMES: Record<string, string> = { tool_call: 'tool_call_start', tool_result: 'tool_call_end' };

const seg = (s: string) => encodeURIComponent(s);
type Json = Record<string, any>;

/** Let the run go on. `comment` is recorded; `extend` is what a budget pause is raised by. */
export class Approve {
  constructor(public readonly comment?: string, public readonly extend?: BudgetExtension) {}
}

/** Refuse. For a tool call, `reason` is what the model is told. */
export class Reject {
  constructor(public readonly reason?: string) {}
}

/** What `onApproval` returns: `null` or nothing leaves the approval for somebody else. */
export type Decision = Approve | Reject | null | undefined | void;

/**
 * What `onSign` is asked for. For `password`, return the password of the signer's local account (nothing to
 * decline). For `device`, show `verificationUrl` and `userCode` to the person: they sign in their browser, and
 * the return value is ignored. `title` and `display` are what is being signed, as the server describes it.
 */
export interface SignPrompt {
  method: 'password' | 'device';
  meaning: 'approved' | 'rejected';
  title: string;
  display: Json;
  approval: Approval;
  verificationUrl?: string;
  userCode?: string;
  expiresIn?: number;
}

/** The server applies this decision only with a signature, and none could be captured. */
export class SignatureRequired extends AgentOvenAPIError {
  constructor(statusCode: number, detail: unknown) {
    super(statusCode, detail);
    this.name = 'SignatureRequired';
    const d = detail as Json | null;
    this.message = String(d?.message ?? d?.error ?? this.message);
  }
}

/**
 * The event stream ended before the run said how it ended. `run` has the run's id when the stream named it;
 * `run.refresh()` says where it stands. A run is never reported finished on a guess.
 */
export class StreamInterrupted extends Error {
  constructor(message: string, public readonly run: Run) {
    super(message);
    this.name = 'StreamInterrupted';
  }
}

export interface ConnectOptions {
  kitchen?: string;
  /** A service's key. A machine credential can run agents and see what is waiting, and cannot sign. */
  apiKey?: string;
  /** A signed-in person's token. Only a person can sign. */
  token?: string;
  timeoutMs?: number;
  onApproval?: (approval: Approval) => Decision | Promise<Decision>;
  onSign?: (prompt: SignPrompt) => string | undefined | void | Promise<string | undefined | void>;
  /** Have every signature made on the server's own page, so this program never handles a password. */
  signInBrowser?: boolean;
  pollIntervalMs?: number;
}

/**
 * Open a connection to a control plane. `url` may carry the kitchen (`https://host?kitchen=finance`) and never a
 * credential: URLs end up in logs. What is left out is read from `AGENTOVEN_URL`, `AGENTOVEN_KITCHEN` and
 * `AGENTOVEN_API_KEY`.
 */
export function connect(url?: string, options: ConnectOptions = {}): Connection {
  const env: Record<string, string | undefined> = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? {};
  const raw = url || env.AGENTOVEN_URL || 'http://localhost:8080';
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error(`the server URL must start with http:// or https://, not ${JSON.stringify(raw)}`);
  }
  if (!['http:', 'https:'].includes(parsed.protocol) || !parsed.host) throw new Error(`the server URL must start with http:// or https://, not ${JSON.stringify(raw)}`);
  if (parsed.username || parsed.password) throw new Error('put the credential in apiKey or token, not in the URL');
  const unknown = [...parsed.searchParams.keys()].filter((k) => k !== 'kitchen');
  if (unknown.length) throw new Error(`a connection URL takes only ?kitchen=, not ${unknown.join(', ')}: credentials go in apiKey or token`);
  const fromUrl = parsed.searchParams.get('kitchen') ?? undefined;
  if (options.kitchen && fromUrl && options.kitchen !== fromUrl) throw new Error('the URL and the kitchen option name different kitchens');
  if (options.apiKey && options.token) throw new Error('pass apiKey or token, not both');
  const client = new ProClient({
    url: parsed.origin + parsed.pathname.replace(/\/+$/, ''),
    apiKey: options.token ?? options.apiKey ?? env.AGENTOVEN_API_KEY,
    kitchen: options.kitchen ?? fromUrl ?? env.AGENTOVEN_KITCHEN ?? 'default',
    timeoutMs: options.timeoutMs,
  });
  return new Connection(client, options);
}

export interface ApprovalFilter {
  run?: string;
  session?: string;
  agent?: string;
  gate?: 'tool_approval' | 'budget_extension' | 'resume_guidance' | 'recipe_gate';
  limit?: number;
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

/** Resolves with `true` if `promise` settles within `ms`, else `false`. Leaves no timer behind. */
async function settlesWithin(promise: Promise<unknown>, ms: number): Promise<boolean> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      promise.then(() => true, () => true),
      new Promise<boolean>((resolve) => { timer = setTimeout(() => resolve(false), Math.max(0, ms)); }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

/** A connection to one kitchen of one control plane. Use `connect`. */
export class Connection {
  readonly pollIntervalMs: number;
  private closed = false;

  constructor(public readonly client: ProClient, readonly options: ConnectOptions = {}) {
    this.pollIntervalMs = options.pollIntervalMs ?? 1_000;
    if (!(this.pollIntervalMs > 0)) throw new Error('pollIntervalMs must be a positive number');
  }

  /** Requests are one HTTP exchange each, so nothing is held open; a closed connection refuses further calls. */
  close(): void {
    this.closed = true;
  }

  /** @internal */
  checkOpen(): void {
    if (this.closed) throw new Error('this connection is closed');
  }

  /** @internal */
  request<T = Json>(method: string, path: string, body?: unknown, headers?: Record<string, string>, timeoutMs?: number): Promise<T> {
    this.checkOpen();
    return this.client.call<T>(method, path, body, headers, timeoutMs);
  }

  /** @internal */
  get runTimeoutMs(): number {
    return Math.max(this.client.requestTimeoutMs, RUN_TIMEOUT_MS);
  }

  /** The agent called `name`. Nothing is sent until you run it. */
  agent(name: string): AgentRef {
    if (!name) throw new Error('an agent needs a name');
    return new AgentRef(this, name);
  }

  /** A run started earlier, by its id (an agent run or a recipe run): where it stands now. */
  async run(runId: string): Promise<Run> {
    return new Run(this, runId).refresh();
  }

  /** What is waiting for a person, oldest first. A recipe run has no session, so `session` matches agent runs only. */
  async approvals(filter: ApprovalFilter = {}): Promise<Approval[]> {
    const q = new URLSearchParams();
    if (filter.run) q.set('run_id', filter.run);
    if (filter.session) q.set('session_id', filter.session);
    if (filter.agent) q.set('agent', filter.agent);
    if (filter.gate) q.set('gate', filter.gate);
    if (filter.limit) q.set('limit', String(filter.limit));
    const query = q.toString() ? `?${q}` : '';
    const reply = await this.request('GET', `/api/v1/approvals/pending${query}`);
    return ((reply.approvals as Json[]) ?? []).map((item) => new Approval(this, item));
  }

  /** Wait until something matching is waiting for a person. Resolves with `[]` after `timeoutMs`. */
  async waitForApprovals(filter: ApprovalFilter = {}, timeoutMs?: number): Promise<Approval[]> {
    const deadline = timeoutMs === undefined ? Infinity : Date.now() + timeoutMs;
    for (;;) {
      const found = await this.approvals(filter);
      if (found.length || Date.now() >= deadline) return found;
      await sleep(this.pollIntervalMs);
    }
  }

  /** Yield each approval once as it appears, until `timeoutMs` passes (for ever without it: break out of the loop). */
  async *watchApprovals(filter: ApprovalFilter = {}, timeoutMs?: number): AsyncGenerator<Approval> {
    let seen = new Set<string>();
    const deadline = timeoutMs === undefined ? Infinity : Date.now() + timeoutMs;
    for (;;) {
      const current = await this.approvals(filter);
      for (const a of current) if (!seen.has(a.key)) yield a;
      seen = new Set(current.map((a) => a.key));
      if (Date.now() >= deadline) return;
      await sleep(this.pollIntervalMs);
    }
  }

  /** @internal */
  async decide(approval: Approval, approved: boolean, comment?: string, extend?: BudgetExtension): Promise<Run> {
    if (extend !== undefined && (!approved || approval.gate !== 'budget_extension')) throw new Error('extend goes with approving a budget pause');
    const decide = (approval.raw.decide ?? {}) as Json;
    const path = String(decide.path ?? '');
    const noteField = String(decide.note_field || 'note');
    if (!path.startsWith('/api/v1/')) throw new Error('the server did not say how this approval is decided');
    const body: Json = { approved };
    if (comment) body[noteField] = comment;
    if (extend !== undefined) body.extend = { ...extend };
    // What is signed is what the decision carries. A recipe gate's signature covers the gate, not the comment.
    const payload: Json = {};
    if (approval.gate !== 'recipe_gate') {
      for (const k of ['note', 'extend']) if (k in body) payload[k] = body[k];
    }
    const headers: Record<string, string> = {};
    if (approval.signatureRequired) headers[SIGNING_TOKEN_HEADER] = await this.sign(approval, approved, payload);
    let reply: Json;
    const send = async (): Promise<Json> => {
      try {
        return await this.request('POST', path, body, headers, this.runTimeoutMs);
      } catch (err) {
        const paused = pausedReply(err);
        if (paused) return paused;
        throw err;
      }
    };
    try {
      reply = await send();
    } catch (err) {
      if (headers[SIGNING_TOKEN_HEADER] || errorCode(err) !== 'signature_required') throw err;
      headers[SIGNING_TOKEN_HEADER] = await this.sign(approval, approved, payload);
      reply = await send();
    }
    const run = new Run(this, approval.runId, { agent: approval.agent, sessionId: approval.sessionId, kind: approval.kind });
    if (reply.status === 'completed' && 'response' in reply) {
      run.finishFromReply(reply);
      return run;
    }
    await run.refresh();
    // The server may not have moved the run on yet. What was just decided is not waiting any more.
    run.pending = run.pending.filter((a) => a.key !== approval.key);
    return run;
  }

  private async sign(approval: Approval, approved: boolean, payload: Json): Promise<string> {
    const meaning = approved ? 'approved' : 'rejected';
    const onSign = this.options.onSign;
    if (!onSign) {
      throw new SignatureRequired(403, { error: 'signature_required', message: 'this server applies the decision only with a signature: set onSign on the connection' });
    }
    const challenge: Json = await this.client.signatureChallenge(approval.gate, approval.recordId, meaning, payload);
    const subject = (challenge.subject ?? {}) as Json;
    const prompt: SignPrompt = { method: 'password', meaning, title: String(subject.title ?? approval.title), display: subject.display ?? {}, approval };
    if (challenge.reauth === 'password' && !this.options.signInBrowser) {
      const password = await onSign(prompt);
      if (!password) throw new SignatureRequired(403, { error: 'signature_declined', message: 'onSign gave no password, so nothing was signed or decided' });
      const reply = await this.client.requestSigningToken(approval.gate, approval.recordId, meaning, subject.digest, password, payload);
      return reply.signing_token;
    }
    return this.signOnDevice(approval, meaning, payload, prompt);
  }

  /** The person signs in their browser, through their identity provider; this waits for the token. */
  private async signOnDevice(approval: Approval, meaning: 'approved' | 'rejected', payload: Json, prompt: SignPrompt): Promise<string> {
    let start: Json;
    try {
      start = await this.request('POST', '/api/v1/signatures/device', { gate: approval.gate, record_id: approval.recordId, meaning, payload });
    } catch (err) {
      if (err instanceof AgentOvenAPIError && (err.statusCode === 404 || err.statusCode === 405)) {
        throw new SignatureRequired(err.statusCode, { error: 'device_signing_unavailable', message: 'this account signs through its identity provider and this server cannot capture that outside the dashboard: sign there' });
      }
      throw err;
    }
    const expiresIn = Number(start.expires_in ?? 0);
    await this.options.onSign!({
      ...prompt, method: 'device', verificationUrl: String(start.verification_url_complete || start.verification_url || ''),
      userCode: String(start.user_code ?? ''), expiresIn,
    });
    let intervalMs = (typeof start.interval === 'number' ? start.interval : 2) * 1000 || this.pollIntervalMs;
    const deadline = Date.now() + (expiresIn || 600) * 1000;
    while (Date.now() < deadline) {
      await sleep(intervalMs);
      try {
        const reply = await this.request('POST', '/api/v1/signatures/device/token', { device_code: start.device_code });
        return String(reply.signing_token);
      } catch (err) {
        if (!(err instanceof AgentOvenAPIError)) throw err;
        const code = errorCode(err);
        if (code === 'authorization_pending') continue;
        if (code === 'slow_down') { intervalMs += 2000; continue; }
        throw new SignatureRequired(err.statusCode, err.detail);
      }
    }
    throw new SignatureRequired(403, { error: 'expired_token', message: 'nobody signed before the request expired' });
  }
}

export interface RunOptions {
  sessionId?: string;
  variables?: Record<string, string>;
  thinking?: boolean;
  /** Wait up to this long for somebody else to decide a pause that is left. */
  waitMs?: number;
}

function runBody(message: string, opts: RunOptions): Json {
  if (!message) throw new Error('a run needs a message');
  const body: Json = { message };
  if (opts.sessionId) body.session_id = opts.sessionId;
  if (opts.variables) body.variables = { ...opts.variables };
  if (opts.thinking) body.thinking_enabled = true;
  return body;
}

/** One agent of the connection's kitchen. */
export class AgentRef {
  constructor(public readonly connection: Connection, public readonly name: string) {}

  /**
   * Run the agent and resolve when it finishes or pauses for a person. With `onApproval` set on the connection,
   * pauses are put to it and the run carries on.
   */
  async run(message: string, opts: RunOptions = {}): Promise<Run> {
    const body = runBody(message, opts);
    // The conversation id is how this run's held tool calls are told apart from everybody else's.
    body.session_id ??= `run-${crypto.randomUUID().replace(/-/g, '')}`;
    const run = await new Flight(this, body).drive();
    if (!run.flight) await this.answer(run);
    if (opts.waitMs !== undefined && run.paused) await run.wait({ timeoutMs: opts.waitMs });
    return run;
  }

  /** Run the agent and iterate over what happens. `stream.run` holds the result once the loop ends. */
  stream(message: string, opts: RunOptions = {}): RunStream {
    return new RunStream(this, async () => runBody(message, opts), opts.sessionId);
  }

  /** A conversation with the agent: a new one, made when first used, or the one called `id`. */
  session(opts: { id?: string; maxTurns?: number } = {}): AgentSession {
    return new AgentSession(this, opts.id, opts.maxTurns);
  }

  /** What this agent's runs are waiting for. */
  pending(): Promise<Approval[]> {
    return this.connection.approvals({ agent: this.name });
  }

  /** @internal */
  async invokeOnce(body: Json): Promise<Run> {
    let reply: Json;
    try {
      reply = await this.connection.request('POST', `/api/v1/agents/${seg(this.name)}/invoke`, body, undefined, this.connection.runTimeoutMs);
    } catch (err) {
      const paused = pausedReply(err);
      if (!paused) throw err;
      reply = paused;
    }
    const run = new Run(this.connection, String(reply.trace_id ?? ''), { agent: this.name, sessionId: String(reply.session_id || body.session_id || '') });
    if (reply.status === 'paused') {
      run.status = 'paused';
      run.raw = reply;
      run.pending = await this.connection.approvals({ run: run.id });
    } else {
      run.finishFromReply(reply);
    }
    return run;
  }

  /** @internal Put what a paused run waits for to `onApproval`, until it ends or the handler leaves one. */
  async answer(run: Run): Promise<void> {
    const handler = this.connection.options.onApproval;
    for (let n = 0; handler && run.paused && run.pending.length && n < MAX_DECISIONS; n++) {
      const approval = run.pending[0];
      const decision = await handler(approval);
      if (decision === null || decision === undefined) return;
      await run.afterDecision(await approval.apply(decision));
    }
  }
}

/**
 * A run's request while it is open. It either returns (the run finished, or paused in a way the reply reports),
 * or a hosted agent's tool call is held for a person while it stays open. Then the caller gets a paused run that
 * keeps hold of the request: once someone decides, the same request returns with the answer.
 */
class Flight {
  readonly sessionId: string;
  private readonly handled = new Set<string>();
  private done = false;
  private result?: Run;
  private error?: unknown;
  private readonly request: Promise<void>;

  constructor(readonly agent: AgentRef, body: Json) {
    this.sessionId = String(body.session_id);
    this.request = agent.invokeOnce(body).then(
      (run) => { this.result = run; this.done = true; },
      (err) => { this.error = err; this.done = true; },
    );
  }

  get settled(): boolean {
    return this.done;
  }

  landed(): Run {
    if (this.error !== undefined) throw this.error;
    return this.result!;
  }

  private async held(): Promise<Approval[]> {
    let waiting: Approval[];
    try {
      waiting = await this.agent.connection.approvals({ session: this.sessionId });
    } catch (err) {
      if (err instanceof AgentOvenAPIError) return []; // looking is best effort
      throw err;
    }
    // A pause the request itself reports is answered from its reply, once.
    return this.done ? [] : waiting.filter((a) => !this.handled.has(a.key));
  }

  /** Wait until the request returns, or something is left waiting for somebody else. */
  async drive(deadline = Infinity): Promise<Run> {
    const conn = this.agent.connection;
    for (;;) {
      await settlesWithin(this.request, Math.min(conn.pollIntervalMs, deadline - Date.now()));
      if (this.done) return this.landed();
      for (const approval of await this.held()) {
        this.handled.add(approval.key);
        const decision = conn.options.onApproval ? await conn.options.onApproval(approval) : null;
        if (decision === null || decision === undefined) {
          const run = new Run(conn, approval.runId, { agent: this.agent.name, sessionId: this.sessionId });
          run.status = 'paused';
          run.pending = [approval];
          run.flight = this;
          return run;
        }
        await approval.apply(decision);
      }
      if (Date.now() >= deadline) throw new Error(`the run of ${this.agent.name} is still waiting`);
    }
  }
}

/** A conversation with one agent: every message is sent with what came before. */
export class AgentSession {
  private opening?: Promise<string>;

  constructor(public readonly agent: AgentRef, private readonly givenId?: string, private readonly maxTurns?: number) {
    if (givenId && maxTurns !== undefined) throw new Error('maxTurns is set when a session is made, not when one is continued');
  }

  /** The session's id, making the session on the server the first time. */
  id(): Promise<string> {
    if (this.givenId) return Promise.resolve(this.givenId);
    this.opening ??= this.agent.connection
      .request('POST', `/api/v1/agents/${seg(this.agent.name)}/sessions`, this.maxTurns === undefined ? {} : { max_turns: this.maxTurns })
      .then((s) => String(s.id))
      .catch((err) => { this.opening = undefined; throw err; });
    return this.opening;
  }

  /** Send a message; resolves when the run finishes or pauses. It runs the agent with its tools. */
  async send(message: string, opts: Omit<RunOptions, 'sessionId'> = {}): Promise<Run> {
    return this.agent.run(message, { ...opts, sessionId: await this.id() });
  }

  stream(message: string, opts: Omit<RunOptions, 'sessionId' | 'waitMs'> = {}): RunStream {
    return new RunStream(this.agent, async () => runBody(message, { ...opts, sessionId: await this.id() }));
  }

  /** What this conversation's runs are waiting for. */
  async approvals(): Promise<Approval[]> {
    return this.agent.connection.approvals({ session: await this.id() });
  }

  /** The session as the server keeps it: messages, turns, tokens and cost. */
  async history(): Promise<Json> {
    const id = await this.id();
    return this.agent.connection.request('GET', `/api/v1/agents/${seg(this.agent.name)}/sessions/${seg(id)}`);
  }

  async delete(): Promise<void> {
    const id = await this.id();
    await this.agent.connection.request('DELETE', `/api/v1/agents/${seg(this.agent.name)}/sessions/${seg(id)}`);
  }
}

/** One run of an agent or a recipe, as last seen. */
export class Run {
  agent = '';
  sessionId = '';
  kind = 'agent';
  status = 'running';
  /** The answer of a completed run: text for an agent, the output object for a recipe. */
  output: unknown;
  error = '';
  usage: Json = {};
  contentWithheld = false;
  resultBlocked = false;
  pending: Approval[] = [];
  raw: Json = {};
  /** @internal */
  flight?: Flight;

  constructor(readonly connection: Connection, public id: string, init: { agent?: string; sessionId?: string; kind?: string } = {}) {
    this.agent = init.agent ?? '';
    this.sessionId = init.sessionId ?? '';
    this.kind = init.kind ?? 'agent';
  }

  get paused(): boolean { return this.status === 'paused'; }
  get completed(): boolean { return this.status === 'completed'; }
  get finished(): boolean { return FINISHED.includes(this.status); }

  /** @internal */
  finishFromReply(reply: Json): void {
    this.status = 'completed';
    this.pending = [];
    this.raw = reply;
    this.output = reply.response;
    this.usage = reply.usage ?? {};
    this.sessionId = String(reply.session_id || this.sessionId || '');
    this.id = String(reply.trace_id || this.id);
  }

  /** Ask the server where the run stands. */
  async refresh(): Promise<Run> {
    if (this.flight) {
      if (this.flight.settled) this.land(this.flight.landed());
      else {
        this.pending = await this.connection.approvals({ session: this.sessionId });
        this.status = this.pending.length ? 'paused' : 'running';
      }
      return this;
    }
    if (!this.id) throw new Error('this run has no id');
    const view = await this.connection.request('GET', `/api/v1/runs/${seg(this.id)}`);
    this.raw = view;
    this.status = String(view.status || this.status);
    this.kind = String(view.kind || this.kind);
    this.agent = String(view.agent || this.agent || '');
    this.sessionId = String(view.session_id || this.sessionId || '');
    this.output = view.result;
    this.error = String(view.error ?? '');
    this.contentWithheld = Boolean(view.content_withheld);
    this.resultBlocked = Boolean(view.result_blocked);
    this.pending = ((view.pending as Json[]) ?? []).map((item) => new Approval(this.connection, item));
    return this;
  }

  private absorb(other: Run): void {
    this.status = other.status;
    this.output = other.output;
    this.error = other.error;
    this.usage = other.usage;
    this.contentWithheld = other.contentWithheld;
    this.resultBlocked = other.resultBlocked;
    this.pending = other.pending;
    this.raw = other.raw;
    this.sessionId = other.sessionId || this.sessionId;
    this.agent = other.agent || this.agent;
  }

  private land(result: Run): void {
    this.flight = undefined;
    this.id = result.id || this.id;
    this.absorb(result);
  }

  private follow(result: Run): void {
    if (!result.flight) this.land(result);
    else {
      this.id = result.id;
      this.status = result.status;
      this.pending = result.pending;
    }
  }

  /** @internal */
  async afterDecision(outcome: Run): Promise<void> {
    if (!this.flight) {
      this.absorb(outcome);
      return;
    }
    // The decision released the call the open request is waiting on: follow the request.
    const result = await this.flight.drive();
    this.follow(result);
    if (!this.flight) await this.connection.agent(this.agent).answer(this);
  }

  /** What this run is waiting for now (a recipe run's includes its sub-recipes'). */
  async approvals(): Promise<Approval[]> {
    this.pending = await this.connection.approvals(this.flight ? { session: this.sessionId } : { run: this.id });
    return [...this.pending];
  }

  private async onlyApproval(): Promise<Approval> {
    const waiting = this.pending.length ? this.pending : await this.approvals();
    if (waiting.length !== 1) {
      throw new Error(`run ${this.id} is waiting for ${waiting.length} approvals: ${waiting.length ? 'pick one from run.approvals() and decide it' : 'nothing to decide'}`);
    }
    return waiting[0];
  }

  /** Approve the one thing this run is waiting for. */
  async approve(comment?: string, opts: { extend?: BudgetExtension } = {}): Promise<Run> {
    await this.afterDecision(await (await this.onlyApproval()).approve(comment, opts));
    return this;
  }

  /** Refuse the one thing this run is waiting for. */
  async reject(reason?: string): Promise<Run> {
    await this.afterDecision(await (await this.onlyApproval()).reject(reason));
    return this;
  }

  /** Wait until the run finishes, or pauses on something that was not waiting when this was called. */
  async wait(opts: { timeoutMs?: number } = {}): Promise<Run> {
    const before = new Set(this.pending.map((a) => a.key));
    const deadline = opts.timeoutMs === undefined ? Infinity : Date.now() + opts.timeoutMs;
    if (this.flight) {
      this.follow(await this.flight.drive(deadline));
      return this;
    }
    for (;;) {
      await this.refresh();
      if (this.finished || this.status === 'interrupted') return this;
      if (this.paused && this.pending.some((a) => !before.has(a.key))) return this;
      if (Date.now() >= deadline) throw new Error(`run ${this.id} is still ${this.status} after ${opts.timeoutMs}ms`);
      await sleep(this.connection.pollIntervalMs);
    }
  }
}

/** One thing waiting for a person: `tool_approval`, `budget_extension`, `resume_guidance` or `recipe_gate`. */
export class Approval {
  readonly id: string;
  readonly recordId: string;
  readonly gate: string;
  readonly kind: string;
  readonly runId: string;
  readonly sessionId: string;
  readonly agent: string;
  readonly recipe: string;
  readonly step: string;
  readonly title: string;
  readonly requestedAt: string;
  readonly requestedBy: string;
  /** What is being asked. Empty when this reader may not see content (`contentWithheld`). */
  readonly details: Json;
  readonly contentWithheld: boolean;
  readonly signatureRequired: boolean;

  constructor(private readonly connection: Connection, readonly raw: Json) {
    const text = (v: unknown) => String(v ?? '');
    this.id = text(raw.id);
    this.recordId = text(raw.record_id || raw.id);
    this.gate = text(raw.gate);
    this.kind = text(raw.kind || 'agent');
    this.runId = text(raw.run_id);
    this.sessionId = text(raw.session_id);
    this.agent = text(raw.agent);
    this.recipe = text(raw.recipe);
    this.step = text(raw.step);
    this.title = text(raw.title || raw.gate);
    this.requestedAt = text(raw.requested_at);
    this.requestedBy = text(raw.requested_by);
    this.details = raw.details ?? {};
    this.contentWithheld = Boolean(raw.content_withheld);
    this.signatureRequired = Boolean(raw.signature_required);
  }

  /** The calls a tool approval is about: each has `name` and `arguments`. */
  get toolCalls(): Json[] {
    return [...((this.details.tool_calls as Json[]) ?? [])];
  }

  /** @internal The same run can pause again at the same gate on a later turn: the turn tells them apart. */
  get key(): string {
    return JSON.stringify([this.gate, this.recordId, this.details.turn ?? null, this.toolCalls.map((c) => c.id)]);
  }

  /** Approve it. Resolves with the run as it stands afterwards: finished, paused again, or still going. */
  approve(comment?: string, opts: { extend?: BudgetExtension } = {}): Promise<Run> {
    return this.connection.decide(this, true, comment, opts.extend);
  }

  /** Refuse it. */
  reject(reason?: string): Promise<Run> {
    return this.connection.decide(this, false, reason);
  }

  /** @internal */
  apply(decision: Decision): Promise<Run> {
    if (decision instanceof Approve) return this.approve(decision.comment, { extend: decision.extend });
    if (decision instanceof Reject) return this.reject(decision.reason);
    // Nothing else decides. A handler that returns true or a string by accident must not approve a call.
    throw new TypeError(`onApproval returns new Approve(), new Reject() or null, not ${typeof decision}`);
  }
}

/** One thing that happened in a streamed run. */
export interface StreamEvent {
  /**
   * `turn_start`, `token`, `thinking_token`, `tool_call_start`, `tool_call_end`, `turn_end`, `approval_needed`
   * (see `approvals`), `done` (`content` is the final answer), `error`, or a budget or context notice.
   */
  type: string;
  content: string;
  toolCall?: Json;
  toolResult?: Json;
  approvals: Approval[];
  raw: Json;
}

const event = (type: string, init: Partial<StreamEvent> = {}): StreamEvent => ({ type, content: '', approvals: [], raw: {}, ...init });

/** The events of one run. Iterate once; `run` is filled in as the run reports itself. */
export class RunStream implements AsyncIterable<StreamEvent> {
  readonly run: Run;
  private used = false;

  constructor(private readonly agent: AgentRef, private readonly body: () => Promise<Json>, sessionId = '') {
    this.run = new Run(agent.connection, '', { agent: agent.name, sessionId });
  }

  async *[Symbol.asyncIterator](): AsyncGenerator<StreamEvent> {
    if (this.used) throw new Error('a stream is read once');
    this.used = true;
    const conn = this.agent.connection;
    conn.checkOpen();
    const body = await this.body();
    body.session_id ??= `run-${crypto.randomUUID().replace(/-/g, '')}`;
    this.run.sessionId = String(body.session_id);
    const abort = new AbortController();
    try {
      let res: Response;
      try {
        res = await conn.client.openStream('POST', `/api/v1/agents/${seg(this.agent.name)}/invoke/stream`, body, abort, conn.runTimeoutMs);
      } catch (err) {
        const paused = pausedReply(err);
        if (!paused) throw err;
        yield* this.paused(paused);
        return;
      }
      if (!(res.headers.get('content-type') ?? '').includes('text/event-stream')) {
        // A pause found before anything was sent is answered as one JSON reply.
        const reply = JSON.parse((await res.text()) || '{}');
        if (reply.status !== 'paused') throw new StreamInterrupted('the server answered without a stream', this.run);
        yield* this.paused(reply);
        return;
      }
      yield* this.read(res, String(body.session_id));
    } finally {
      abort.abort();
    }
  }

  private async *read(res: Response, sessionId: string): AsyncGenerator<StreamEvent> {
    const conn = this.agent.connection;
    const frames = parseSse(textChunks(res))[Symbol.asyncIterator]();
    let next = frames.next();
    let pause: Json | undefined;
    let tokens: string[] = [];
    let endedAt: number | undefined;
    const held = new Set<string>();
    try {
      for (;;) {
        if (endedAt !== undefined && Date.now() - endedAt >= CLOSE_GRACE_MS) break;
        if (!(await settlesWithin(next, Math.min(conn.pollIntervalMs, CLOSE_GRACE_MS)))) {
          if (endedAt === undefined) yield* this.heldWhileOpen(sessionId, held);
          continue;
        }
        const step = await next;
        if (step.done) break;
        next = frames.next();
        if (endedAt !== undefined) continue;
        let data: Json;
        try {
          data = JSON.parse(step.value.data);
        } catch {
          continue;
        }
        if (!data || typeof data !== 'object') continue;
        let type = String(data.type || step.value.event || '');
        let toolCall: Json | undefined = data.tool_call;
        let toolResult: Json | undefined = data.tool_result;
        if (type === 'tool_call') toolCall = { name: data.name, arguments: data.args };
        else if (type === 'tool_result') toolResult = { name: data.name, content: data.result };
        type = HOSTED_FRAMES[type] ?? type;
        if (data.trace) {
          this.run.id = String(data.trace.trace_id || this.run.id);
          this.run.sessionId = String(data.trace.session_id || this.run.sessionId);
        }
        if (PAUSE_EVENTS.includes(type)) {
          pause = data;
          continue;
        }
        let content = String(data.content || data.err || data.error || '');
        if (type === 'turn_start') tokens = [];
        else if (type === 'token') tokens.push(content);
        else if (type === 'done') {
          content = content || tokens.join(''); // a hosted agent's done frame carries no answer
          this.run.status = 'completed';
          this.run.output = content;
          this.run.usage = data.trace?.usage ?? data.usage ?? {};
          endedAt = Date.now();
        } else if (type === 'error') {
          this.run.status = 'failed';
          this.run.error = content;
          endedAt = Date.now();
        }
        yield event(type, { content, toolCall, toolResult, raw: data });
      }
    } finally {
      // A read left behind (the loop ended, or the caller left it early) ends when the request is aborted.
      void next.catch(() => {});
    }
    if (pause) yield* this.paused(pause);
    else if (this.run.status !== 'completed' && this.run.status !== 'failed') {
      throw new StreamInterrupted('the stream ended before the run said how it ended', this.run);
    }
  }

  /** The stream is quiet: a hosted agent's tool call may be waiting for a person behind it. */
  private async *heldWhileOpen(sessionId: string, held: Set<string>): AsyncGenerator<StreamEvent> {
    const conn = this.agent.connection;
    let waiting: Approval[];
    try {
      waiting = await conn.approvals({ session: sessionId });
    } catch (err) {
      if (err instanceof AgentOvenAPIError) return;
      throw err;
    }
    let fresh = waiting.filter((a) => !held.has(a.key));
    fresh.forEach((a) => held.add(a.key));
    // A run the control plane executes says it paused on the stream itself.
    fresh = fresh.filter((a) => a.runId !== this.run.id);
    if (!fresh.length) return;
    yield event('approval_needed', { approvals: fresh });
    const handler = conn.options.onApproval;
    if (!handler) return;
    for (const approval of fresh) {
      const decision = await handler(approval);
      if (decision !== null && decision !== undefined) await approval.apply(decision);
    }
  }

  private async *paused(info: Json): AsyncGenerator<StreamEvent> {
    const run = this.run;
    run.id = String(info.trace_id || run.id);
    run.sessionId = String(info.session_id || run.sessionId);
    run.status = 'paused';
    run.raw = info;
    if (!run.id) throw new StreamInterrupted('the run paused and the server did not say which run it is: use session.approvals()', run);
    run.pending = await run.connection.approvals({ run: run.id });
    yield event('approval_needed', { approvals: [...run.pending], raw: info });
    await this.agent.answer(run);
    if (run.completed) yield event('done', { content: String(run.output ?? ''), raw: run.raw });
  }
}

async function* textChunks(res: Response): AsyncGenerator<string> {
  if (!res.body) return;
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) return;
      yield decoder.decode(value, { stream: true });
    }
  } finally {
    reader.releaseLock();
  }
}

function errorCode(err: unknown): string {
  if (!(err instanceof AgentOvenAPIError)) return '';
  const d = err.detail as Json | null;
  if (!d || typeof d !== 'object') return '';
  const code = typeof d.error === 'object' ? d.error?.code : d.error;
  return String(code || d.code || '');
}

/** A run that paused at its budget or for repeating itself is answered with 402 or 409: a pause, not a failure. */
function pausedReply(err: unknown): Json | undefined {
  if (!(err instanceof AgentOvenAPIError) || (err.statusCode !== 402 && err.statusCode !== 409)) return undefined;
  const d = err.detail as Json | null;
  return d && typeof d === 'object' && d.status === 'paused' && d.trace_id ? d : undefined;
}
