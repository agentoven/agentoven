import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { AgentOvenAPIError, ProClient, ProFeatureRequired } from '../src/pro-client.js';
import { FakeControlPlane } from './fake-server.js';

// A Pro-only call against a community server says so and how to reach us, instead of a bare 404.
describe('ProFeatureRequired', () => {
  const api = new FakeControlPlane();
  let client: ProClient;
  beforeAll(async () => {
    await api.start();
    client = new ProClient({ url: api.url, kitchen: 'default' });
  });
  afterAll(() => api.stop());
  beforeEach(() => {
    api.reset();
    api.requests = [];
  });

  it('names Pro and the contact when the community server has no such route', async () => {
    api.replyRaw('GET', '/api/v1/scenarios', '404 page not found\n', {}, 404);
    api.reply('GET', '/api/v1/info', { edition: 'community' });
    const err = await (client as any).get('/api/v1/scenarios').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ProFeatureRequired);
    expect(err).toBeInstanceOf(AgentOvenAPIError);
    expect(err.statusCode).toBe(404);
    expect(err.message).toContain('GET /api/v1/scenarios is an AgentOven Pro feature');
    expect(err.message).toContain('agentoven@techdwarfs.com');
  });

  it('leaves a route miss on a Pro server as a plain 404', async () => {
    api.replyRaw('GET', '/api/v1/zz', '404 page not found\n', {}, 404);
    api.reply('GET', '/api/v1/info', { edition: 'enterprise' });
    const err = await (client as any).get('/api/v1/zz').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(AgentOvenAPIError);
    expect(err).not.toBeInstanceOf(ProFeatureRequired);
  });

  it('does not treat a missing entity as a Pro feature, and makes no extra call', async () => {
    api.reply('GET', '/api/v1/agents/nope', { error: 'agent not found: nope' }, 404);
    const err = await (client as any).get('/api/v1/agents/nope').catch((e: unknown) => e);
    expect(err).not.toBeInstanceOf(ProFeatureRequired);
    expect(api.requests.some((r) => r.path === '/api/v1/info')).toBe(false);
  });
});
