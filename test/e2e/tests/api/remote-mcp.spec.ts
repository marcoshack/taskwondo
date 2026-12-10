// The remote MCP server end to end (docs/specs/remote_mcp.md, "Testing" →
// Playwright): a connector registers, the user consents in the browser, the
// connector redeems its code and talks to POST /mcp, which exchanges its token
// for an API token behind the scenes.
//
// Not covered here: the API request-log line carrying `actor`. Playwright
// cannot read the API container's logs; the API handler tests cover it.
//
// One user, one project and one connector are shared by the file (serial).
// The revocation test runs last because it ends the connector's grant.

import { test, expect } from '@playwright/test';
import type { APIRequestContext } from '@playwright/test';
import { randomUUID } from 'crypto';
import * as api from '../../lib/api';
import { getAdminToken } from '../../lib/fixtures';
import {
  ACCESS_TOKEN_RE,
  ACCESS_TOKEN_TYPE,
  BASE_URL,
  CONNECTED_APPS_PATH,
  FIRST_PARTY_CLIENT_ID,
  ISSUER,
  MCP_RESOURCE,
  MCP_URL,
  McpClient,
  type OAuthTestUser,
  REFRESH_TOKEN_RE,
  type RegisteredClient,
  type TokenSuccess,
  call,
  connectorRedirectUri,
  createOAuthTestUser,
  createUserAPIKey,
  deactivateOAuthTestUser,
  exchange,
  loopbackRedirectUri,
  parseBearerChallenge,
  registerConnector,
  revokeGrantsFor,
  signInPage,
  signInWithBrowser,
} from '../../lib/oauth';

const MCP_PRM_URL = `${ISSUER}/.well-known/oauth-protected-resource/mcp`;
/** A browser-based client's origin, so CORS headers are on every answer. */
const BROWSER_ORIGIN = { Origin: 'https://connector.example.com' };

test.describe.configure({ mode: 'serial' });

let user: OAuthTestUser;
let apiRequest: APIRequestContext;
let project: { id: string; key: string; name: string };
let item: { item_number: number; display_id: string };
let connector: RegisteredClient;
let connectorName: string;
let redirectUri: string;
let tokens: TokenSuccess;

test.beforeAll(async ({ playwright }) => {
  apiRequest = await playwright.request.newContext();
  user = await createOAuthTestUser(apiRequest, 'rmcp');
  for (let attempt = 0; attempt < 3; attempt++) {
    const key = `M${randomUUID().slice(0, 4).toUpperCase()}`;
    try {
      project = await api.createProject(apiRequest, user.token, key, `E2E Remote MCP ${key}`);
      break;
    } catch (err: any) {
      if (attempt === 2 || !err.message?.includes('already in use')) throw err;
    }
  }
  const created = await api.createWorkItem(apiRequest, user.token, project.key, {
    title: 'Remote MCP attachment target',
    type: 'task',
  });
  item = { item_number: created.item_number, display_id: created.display_id || `${project.key}-${created.item_number}` };
});

test.afterAll(async () => {
  await deactivateOAuthTestUser(apiRequest, user);
  await apiRequest?.dispose();
});

/** Asserts the /mcp challenge, with or without `error="invalid_token"`. */
function expectChallenge(header: string | undefined, invalidToken: boolean) {
  const challenge = parseBearerChallenge(header);
  expect(challenge?.scheme).toBe('Bearer');
  expect(challenge?.params.resource_metadata).toBe(MCP_PRM_URL);
  expect(challenge?.params.scope).toBe('taskwondo');
  if (invalidToken) expect(challenge?.params.error).toBe('invalid_token');
  else expect(challenge?.params.error).toBeUndefined();
}

test.describe('Remote MCP server', () => {
  test('protected-resource metadata is served at both well-known paths', async ({ request }) => {
    for (const path of ['/.well-known/oauth-protected-resource/mcp', '/.well-known/oauth-protected-resource']) {
      const res = await request.get(`${BASE_URL}${path}`);
      expect(res.status(), path).toBe(200);
      expect(res.headers()['content-type'], path).toContain('application/json');
      expect(res.headers()['access-control-allow-origin'], path).toBe('*');
      expect(res.headers()['cache-control'], path).toContain('no-store');
      expect(await res.json(), path).toEqual({
        resource: MCP_RESOURCE,
        authorization_servers: [ISSUER],
        scopes_supported: ['taskwondo'],
        bearer_methods_supported: ['header'],
        resource_name: 'Taskwondo',
      });
    }
  });

  test('a connector registers, the user consents, and the code is redeemed', async ({ page, request }) => {
    redirectUri = connectorRedirectUri();
    connectorName = `E2E Remote Connector ${randomUUID().slice(0, 6)}`;
    connector = await registerConnector(request, connectorName, redirectUri);

    await signInPage(page, user.token);
    tokens = await signInWithBrowser(page, request, {
      clientId: connector.client_id,
      redirectUri,
      userAgent: 'e2e-connector-platform/1.0',
    });
    expect(tokens.access_token).toMatch(ACCESS_TOKEN_RE);
    expect(tokens.refresh_token).toMatch(REFRESH_TOKEN_RE);
    expect(tokens.scope).toBe('taskwondo');
  });

  test('the connector token is refused by the API with the audience error', async ({ request }) => {
    const me = await call(request, 'GET', '/api/v1/auth/me', tokens.access_token);
    expect(me.status).toBe(401);
    const challenge = parseBearerChallenge(me.headers['www-authenticate']);
    expect(challenge?.params.error).toBe('invalid_token');
    expect(challenge?.params.error_description).toBe('token not issued for this resource');

    const projects = await call(request, 'GET', '/api/v1/default/projects', tokens.access_token);
    expect(projects.status).toBe(401);
  });

  test('initialize and tools/list over POST /mcp', async ({ request }) => {
    const mcp = new McpClient(request, tokens.access_token);

    const init = await mcp.initialize();
    expect(init.status, init.text).toBe(200);
    expect(init.rpc?.error).toBeUndefined();
    expect(typeof init.rpc?.result?.protocolVersion).toBe('string');
    expect(init.rpc?.result?.serverInfo?.name).toBeTruthy();
    expect(init.rpc?.result?.capabilities?.tools).toBeDefined();
    // Stateless: no session to carry between requests.
    expect(init.headers['mcp-session-id']).toBeUndefined();

    const list = await mcp.listTools();
    expect(list.status, list.text).toBe(200);
    const tools: Array<{ name: string; inputSchema?: { properties?: Record<string, unknown> } }> = list.rpc?.result?.tools ?? [];
    const names = tools.map((t) => t.name);
    expect(names).toEqual(expect.arrayContaining(['list_projects', 'whoami', 'upload_attachment', 'download_attachment']));
    for (const absent of ['login', 'logout', 'set_namespace']) {
      expect(names, `${absent} must not be registered`).not.toContain(absent);
    }
    for (const tool of tools) {
      expect(Object.keys(tool.inputSchema?.properties ?? {}), `${tool.name} must not take file_path`).not.toContain('file_path');
    }
    const upload = tools.find((t) => t.name === 'upload_attachment');
    expect(Object.keys(upload?.inputSchema?.properties ?? {})).toEqual(
      expect.arrayContaining(['filename', 'content_base64']),
    );
  });

  test('a real tool call: list_projects sees the user\'s project', async ({ request }) => {
    const mcp = new McpClient(request, tokens.access_token);
    await mcp.initialize();
    const reply = await mcp.callTool('list_projects');
    expect(reply.status, reply.text).toBe(200);
    expect(reply.rpc?.error).toBeUndefined();
    expect(reply.rpc?.result?.isError ?? false).toBe(false);
    expect(JSON.stringify(reply.rpc?.result?.content ?? [])).toContain(project.key);
  });

  test('whoami reports the OAuth connection', async ({ request }) => {
    const mcp = new McpClient(request, tokens.access_token);
    await mcp.initialize();
    const reply = await mcp.callTool('whoami');
    expect(reply.status, reply.text).toBe(200);
    const text = JSON.stringify(reply.rpc?.result?.content ?? []);
    expect(text).toContain(user.email);
    expect(text).toContain(`OAuth connection (${connectorName})`);
  });

  test('upload and download an attachment through /mcp', async ({ request }) => {
    const mcp = new McpClient(request, tokens.access_token);
    await mcp.initialize();
    const marker = `remote-mcp-e2e-${randomUUID()}`;
    const filename = `remote-mcp-${randomUUID().slice(0, 6)}.txt`;

    const upload = await mcp.callTool('upload_attachment', {
      display_id: item.display_id,
      filename,
      content_base64: Buffer.from(`${marker}\n`).toString('base64'),
      content_type: 'text/plain',
      comment: 'uploaded through the remote MCP server',
    });
    expect(upload.status, upload.text).toBe(200);
    expect(upload.rpc?.result?.isError ?? false, upload.text).toBe(false);

    // The file landed on the work item, as the user.
    const attachments = await api.listAttachments(request, user.token, project.key, item.item_number);
    const attachment = attachments.find((a) => a.filename === filename);
    expect(attachment, `attachment ${filename} on ${item.display_id}`).toBeDefined();

    const download = await mcp.callTool('download_attachment', {
      display_id: item.display_id,
      attachment_id: attachment!.id,
    });
    expect(download.status, download.text).toBe(200);
    expect(download.rpc?.result?.isError ?? false, download.text).toBe(false);
    // A text file comes back inline as text (or, if the server chose a
    // resource, as its text or base64 blob).
    const content: any[] = download.rpc?.result?.content ?? [];
    const inline = content
      .map((c) => {
        if (c?.type === 'text') return c.text as string;
        if (c?.resource?.text) return c.resource.text as string;
        if (c?.resource?.blob) return Buffer.from(c.resource.blob, 'base64').toString('utf-8');
        return '';
      })
      .join('\n');
    expect(inline).toContain(marker);
  });

  test('malformed, foreign and unknown bearers are 401 at /mcp with the invalid_token challenge', async ({ request }) => {
    // No Authorization at all: the challenge without error=.
    const anon = await new McpClient(request, null, BROWSER_ORIGIN).initialize();
    expect(anon.status).toBe(401);
    expectChallenge(anon.headers['www-authenticate'], false);
    expect(anon.headers['access-control-allow-origin']).toBe('*');

    const key = await createUserAPIKey(request, user.token, 'E2E remote MCP key');
    const malformed = [
      'not-a-token',
      `twko_${'A'.repeat(64)}`, // upper-case hex is not the shape
      `twko_${'0'.repeat(63)}`, // truncated
      key, // a real twk_ key: never accepted here
      user.token, // a web-session JWT
      tokens.refresh_token!, // a refresh token
    ];
    for (const bearer of malformed) {
      const reply = await new McpClient(request, bearer).initialize();
      expect.soft(reply.status, bearer.slice(0, 12)).toBe(401);
      expect.soft(reply.rpc, bearer.slice(0, 12)).toBeUndefined();
      expectChallenge(reply.headers['www-authenticate'], true);
    }

    // A well-shaped token nobody issued: the exchange refuses it, so 401 too.
    const unknown = await new McpClient(request, `twko_${'0'.repeat(64)}`).initialize();
    expect(unknown.status).toBe(401);
    expectChallenge(unknown.headers['www-authenticate'], true);

    // Another scheme.
    const basic = await request.post(MCP_URL, {
      headers: { Authorization: 'Basic dXNlcjpwYXNz', 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' },
      data: { jsonrpc: '2.0', id: 1, method: 'tools/list' },
    });
    expect(basic.status()).toBe(401);
    expectChallenge(basic.headers()['www-authenticate'], false);
  });

  test('GET and DELETE /mcp are 405 (stateless, no streaming)', async ({ request }) => {
    const headers = { Authorization: `Bearer ${tokens.access_token}`, Accept: 'text/event-stream' };
    expect((await request.get(MCP_URL, { headers })).status()).toBe(405);
    expect((await request.delete(MCP_URL, { headers })).status()).toBe(405);
  });

  test('the token exchange the container performs yields an API token for the connector', async ({ request }) => {
    const exchanged = await exchange(request, tokens.access_token);
    expect(exchanged.status, JSON.stringify(exchanged.body)).toBe(200);
    expect(exchanged.headers['cache-control']).toContain('no-store');
    expect(exchanged.body.access_token).toMatch(ACCESS_TOKEN_RE);
    expect(exchanged.body.issued_token_type).toBe(ACCESS_TOKEN_TYPE);
    expect(exchanged.body.token_type).toBe('Bearer');
    expect(exchanged.body.expires_in).toBeGreaterThan(0);
    expect(exchanged.body.expires_in).toBeLessThanOrEqual(300);
    expect(exchanged.body.refresh_token).toBeUndefined();

    const me = await call(request, 'GET', '/api/v1/auth/me', exchanged.body.access_token);
    expect(me.status).toBe(200);
    expect(me.body.data.email).toBe(user.email);
    expect(me.body.data.oauth_client?.client_id).toBe(connector.client_id);

    // The deny-list applies to exchanged tokens unchanged.
    const mint = await call(request, 'POST', '/api/v1/user/api-keys', exchanged.body.access_token, {
      name: 'via exchange',
      permissions: ['write'],
    });
    expect(mint.status).toBe(403);
    expect(mint.body?.error?.error_key).toBe('oauth_route_barred');

    // An exchanged token is not a subject.
    const chained = await exchange(request, exchanged.body.access_token);
    expect(chained.status).toBe(400);
    expect(chained.body).toEqual({ error: 'invalid_request', error_description: 'subject_token invalid' });

    // A wrong secret is invalid_client with the Basic challenge.
    const wrongSecret = await exchange(request, tokens.access_token, { secret: 'not-the-secret-0123456789abcdef-xyz' });
    expect(wrongSecret.status).toBe(401);
    expect(wrongSecret.body.error).toBe('invalid_client');
    expect(wrongSecret.headers['www-authenticate']).toMatch(/^Basic realm="taskwondo"/);

    // A refresh token as the subject is refused the same opaque way.
    const refreshSubject = await exchange(request, tokens.refresh_token!);
    expect(refreshSubject.status).toBe(400);
    expect(refreshSubject.body).toEqual({ error: 'invalid_request', error_description: 'subject_token invalid' });
  });

  test('revoking the connector in Connected apps makes the next tool call 401', async ({ page, request }) => {
    const mcp = new McpClient(request, tokens.access_token, BROWSER_ORIGIN);
    await mcp.initialize();
    // Warm the container's exchange cache, so the revocation has to reach the
    // cached exchanged token through the API, not just the next exchange.
    const before = await mcp.callTool('list_projects');
    expect(before.status, before.text).toBe(200);

    await signInPage(page, user.token);
    await page.goto(CONNECTED_APPS_PATH);
    const grant = page.getByRole('list', { name: 'Connected Apps' }).getByTestId('oauth-grant').filter({ hasText: connectorName });
    await expect(grant).toHaveCount(1, { timeout: 15_000 });
    await expect(grant.getByTestId('oauth-grant-redirect-host')).toHaveText(new URL(redirectUri).host);
    await grant.getByRole('button', { name: 'Revoke' }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByRole('heading', { name: 'Revoke App Access' })).toBeVisible();
    await dialog.getByRole('button', { name: 'Revoke', exact: true }).click();
    await expect(page.getByLabel('App access revoked')).toBeVisible();
    await expect(page.getByTestId('oauth-grant').filter({ hasText: connectorName })).toHaveCount(0);

    const after = await mcp.callTool('list_projects');
    expect(after.status, after.text).toBe(401);
    expect(after.rpc).toBeUndefined();
    expectChallenge(after.headers['www-authenticate'], true);
    expect(after.headers['access-control-allow-origin']).toBe('*');
    expect((after.headers['access-control-expose-headers'] ?? '').toLowerCase()).toContain('www-authenticate');

    // The connector's refresh token died with the grant.
    const refreshed = await request.post(`${BASE_URL}/api/v1/oauth/token`, {
      form: { grant_type: 'refresh_token', refresh_token: tokens.refresh_token!, client_id: connector.client_id },
    });
    expect(refreshed.status()).toBe(400);
    expect((await refreshed.json()).error).toBe('invalid_grant');
  });
});

// An instance admin's power stays in the web app: a token a connector holds
// (and every token exchanged from one) acts with a regular user's role, so the
// admin bypass of project membership does not apply. Taskwondo's own app keeps
// the admin's role, as a `twk_` key does.
test.describe('Remote MCP and instance admins', () => {
  test("an admin's connector cannot read a project the admin is not a member of", async ({ page, request }) => {
    const adminToken = getAdminToken();
    // The file's project belongs to `user`; the admin is not a member.
    const projectPath = `/api/v1/default/projects/${project.key}`;

    // The admin's web session reads it through the admin bypass.
    const viaWeb = await call(request, 'GET', projectPath, adminToken);
    expect(viaWeb.status).toBe(200);

    await signInPage(page, adminToken);
    const adminRedirect = connectorRedirectUri();
    const adminConnector = await registerConnector(request, `E2E Admin Connector ${randomUUID().slice(0, 6)}`, adminRedirect);
    try {
      const connectorTokens = await signInWithBrowser(page, request, {
        clientId: adminConnector.client_id,
        redirectUri: adminRedirect,
      });

      // Through /mcp, the way the connector really uses it.
      const mcp = new McpClient(request, connectorTokens.access_token);
      await mcp.initialize();
      const listed = await mcp.callTool('list_projects');
      expect(listed.status, listed.text).toBe(200);
      expect(listed.rpc?.result?.isError ?? false, listed.text).toBe(false);
      expect(JSON.stringify(listed.rpc?.result?.content ?? [])).not.toContain(project.key);

      // And with the API token the container exchanges it for.
      const exchanged = await exchange(request, connectorTokens.access_token);
      expect(exchanged.status, JSON.stringify(exchanged.body)).toBe(200);
      const viaConnector = await call(request, 'GET', projectPath, exchanged.body.access_token);
      expect([403, 404]).toContain(viaConnector.status);

      // Taskwondo's own app keeps the admin's role.
      const firstParty = await signInWithBrowser(page, request, {
        clientId: FIRST_PARTY_CLIENT_ID,
        redirectUri: loopbackRedirectUri(),
      });
      const viaFirstParty = await call(request, 'GET', projectPath, firstParty.access_token);
      expect(viaFirstParty.status).toBe(200);
    } finally {
      await revokeGrantsFor(request, adminToken, [adminConnector.client_id, FIRST_PARTY_CLIENT_ID]);
    }
  });
});
