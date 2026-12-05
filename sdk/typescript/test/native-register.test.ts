import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { createRequire } from 'node:module';
import { FakeControlPlane } from './fake-server.js';

// The native (napi-rs) client is a build artifact: `npm run build` produces it.
// Without it this file has nothing to test, so it skips rather than fails.
type Native = typeof import('../index.js');
let native: Native | undefined;
try {
  native = createRequire(import.meta.url)('../index.js') as Native;
} catch {
  native = undefined;
}

const api = new FakeControlPlane();
beforeAll(async () => {
  await api.start();
});
afterAll(async () => {
  await api.stop();
});
beforeEach(() => {
  api.requests = [];
});

const stored = {
  id: 'a1',
  name: 'refund-bot',
  version: '1.0.0',
  description: 'Pays refunds',
  framework: 'custom',
  status: 'draft',
  created_at: '2026-11-01T00:00:00Z',
  updated_at: '2026-11-01T00:00:00Z',
};
const calls = () => api.requests.map((r) => `${r.method} ${r.path}`);

describe.skipIf(!native)('native registerAgent', () => {
  const client = () => new native!.AgentOvenClient(api.url, 'ao_key', 'acme');
  const agent = () => native!.createAgent('refund-bot', 'Pays refunds', null, '1.0.0');

  it('creates with POST when the agent does not exist', async () => {
    api.reply('GET', '/api/v1/agents/refund-bot', { error: 'not found' }, 404);
    api.reply('POST', '/api/v1/agents', stored, 201);
    const out = await client().registerAgent(agent());
    expect(out).toContain("'refund-bot' registered");
    expect(calls()).toEqual(['GET /api/v1/agents/refund-bot', 'POST /api/v1/agents']);
    expect(api.last.body).toMatchObject({ name: 'refund-bot', description: 'Pays refunds', version: '1.0.0' });
    expect(api.last.headers['authorization']).toBe('Bearer ao_key');
    expect(api.last.headers['x-kitchen']).toBe('acme');
  });

  it('updates with PUT when the agent exists', async () => {
    api.reply('GET', '/api/v1/agents/refund-bot', stored);
    api.reply('PUT', '/api/v1/agents/refund-bot', stored);
    await client().registerAgent(agent());
    expect(calls()).toEqual(['GET /api/v1/agents/refund-bot', 'PUT /api/v1/agents/refund-bot']);
  });

  it('rejects, and changes nothing, when the lookup fails', async () => {
    api.reply('GET', '/api/v1/agents/refund-bot', { error: 'boom' }, 500);
    await expect(client().registerAgent(agent())).rejects.toThrow(/look up agent 'refund-bot'|500/);
    expect(calls()).toEqual(['GET /api/v1/agents/refund-bot']);
  });
});

// What goes out is what the control plane takes: no `system_prompt` field (the prompt is the agent's prompt
// ingredient), ingredients as `id`/`name`/`kind`/`config`/`required` (it refuses `provider` and `role` at the
// top level), one model ingredient (a second one marked `fallback` is the backup model).
describe.skipIf(!native)('native registerAgent sends the agent in the shape the server takes', () => {
  const client = () => new native!.AgentOvenClient(api.url, 'ao_key', 'acme');

  it('sends the model, the prompt as an ingredient, the fallback as the backup and provider inside config', async () => {
    api.reply('GET', '/api/v1/agents/research-agent', { error: 'not found' }, 404);
    api.reply('POST', '/api/v1/agents', { ...stored, name: 'research-agent' }, 201);
    const agent = {
      ...native!.createAgent('research-agent', 'Researches', 'LangChain'),
      modelProvider: 'my-openai',
      modelName: 'gpt-4o',
      systemPrompt: 'You research carefully.',
      ingredients: [
        { name: 'gpt-4o', kind: native!.IngredientKind.Model, required: true, provider: 'my-openai' },
        { name: 'claude-sonnet', kind: native!.IngredientKind.Model, required: true, provider: 'anthropic', role: 'fallback' },
        { name: 'document-reader', kind: native!.IngredientKind.Tool, required: true, config: { tool_name: 'reader' } },
      ],
    };
    await client().registerAgent(agent);
    const body = api.last.body as Record<string, any>;
    expect(body).toMatchObject({ framework: 'langchain', model_provider: 'my-openai', model_name: 'gpt-4o',
      backup_provider: 'anthropic', backup_model: 'claude-sonnet' });
    expect(body.system_prompt).toBeUndefined();
    for (const ing of body.ingredients) expect(Object.keys(ing).every((k) => ['id', 'name', 'kind', 'config', 'required'].includes(k))).toBe(true);
    expect(body.ingredients).toEqual([
      { name: 'gpt-4o', kind: 'model', required: true, config: { provider: 'my-openai', model: 'gpt-4o' } },
      { name: 'document-reader', kind: 'tool', required: true, config: { tool_name: 'reader' } },
      { name: 'system-prompt', kind: 'prompt', required: true, config: { text: 'You research carefully.' } },
    ]);
  });

  it('bake asks the control plane to bake, and cool to cool', async () => {
    api.reply('GET', '/api/v1/agents/refund-bot', stored);
    api.reply('POST', '/api/v1/agents/refund-bot/bake', { name: 'refund-bot', version: '1.0.0', environment: 'staging', status: 'baking' }, 202);
    api.reply('POST', '/api/v1/agents/refund-bot/cool', { name: 'refund-bot', status: 'cooled' });
    expect(await client().bake('refund-bot', 'staging')).toContain('status: baking');
    expect(calls()).toContain('POST /api/v1/agents/refund-bot/bake');
    expect(api.requests.find((r) => r.path === '/api/v1/agents/refund-bot/bake')!.body).toMatchObject({ environment: 'staging' });
    expect(await client().cool('refund-bot')).toContain('status: cooled');
    expect(calls()).toContain('POST /api/v1/agents/refund-bot/cool');
  });

  it('bake rejects for an agent the kitchen does not have', async () => {
    api.reply('GET', '/api/v1/agents/ghost', { error: 'not found' }, 404);
    await expect(client().bake('ghost')).rejects.toThrow(/404/);
  });
});
