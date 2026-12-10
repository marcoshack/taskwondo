// Dynamically registered connectors (`tc_…` clients) on the consent page and
// in Connected apps (docs/specs/remote_mcp.md, "Dynamic client registration"
// and "The consent page for connectors"; review hardening items 3, 4, 9, 14).
//
// One user shared by the file (serial), per AGENTS.md's login budget note.

import { test, expect } from '@playwright/test';
import type { APIRequestContext, Route } from '@playwright/test';
import {
  CONNECTED_APPS_PATH,
  CONSENT_HEADING,
  DYNAMIC_CLIENT_ID_RE,
  ISSUER,
  API_RESOURCE,
  BASE_URL,
  type OAuthTestUser,
  authorizeUrl,
  captureRedirect,
  connectorRedirectUri,
  createOAuthTestUser,
  deactivateOAuthTestUser,
  driveConsent,
  listGrants,
  newAuthorizeRequest,
  redeemCode,
  registerClient,
  registerConnector,
  signInPage,
} from '../../lib/oauth';

test.describe.configure({ mode: 'serial' });

let user: OAuthTestUser;
let apiRequest: APIRequestContext;

test.beforeAll(async ({ playwright }) => {
  apiRequest = await playwright.request.newContext();
  user = await createOAuthTestUser(apiRequest, 'oauthtc');
});

test.afterAll(async () => {
  await deactivateOAuthTestUser(apiRequest, user);
  await apiRequest?.dispose();
});

function uniqueName(prefix: string): string {
  return `${prefix} ${Math.random().toString(36).slice(2, 8)}`;
}

test.describe('Connector registration', () => {
  test('registers a public client limited to code and refresh', async ({ request }) => {
    const redirectUri = connectorRedirectUri();
    const name = uniqueName('E2E Connector');
    const res = await registerClient(request, {
      client_name: name,
      redirect_uris: [redirectUri],
      // Asked for, and substituted: every dynamic client is `none`.
      token_endpoint_auth_method: 'client_secret_post',
      scope: 'taskwondo offline_access',
    });
    expect(res.status).toBe(201);
    expect(res.body.client_id).toMatch(DYNAMIC_CLIENT_ID_RE);
    expect(res.body.client_name).toBe(name);
    expect(res.body.redirect_uris).toEqual([redirectUri]);
    expect(res.body.grant_types).toEqual(['authorization_code', 'refresh_token']);
    expect(res.body.response_types).toEqual(['code']);
    expect(res.body.token_endpoint_auth_method).toBe('none');
    expect(typeof res.body.client_id_issued_at).toBe('number');
  });

  test('a name posing as a Taskwondo app is registered as "MCP client"', async ({ request }) => {
    const posing = [
      'Taskwondo MCP',
      'taskwondo-mcp',
      'taskwondo-mcp-remote',
      'Official TASKWONDO helper',
      // Bidi override inside the word: stripped first, then matched.
      'Task\u202ewondo Sync',
      // Zero-width joiner (a format character) inside the word.
      'Taskw\u200dondo',
    ];
    for (const name of posing) {
      const res = await registerClient(request, { client_name: name, redirect_uris: [connectorRedirectUri()] });
      expect.soft(res.status, name).toBe(201);
      expect.soft(res.body.client_name, JSON.stringify(name)).toBe('MCP client');
    }

    // No name at all defaults to the same.
    const unnamed = await registerClient(request, { redirect_uris: [connectorRedirectUri()] });
    expect(unnamed.status).toBe(201);
    expect(unnamed.body.client_name).toBe('MCP client');

    // Control characters are removed from an ordinary name, and it is cut to 100.
    const long = await registerClient(request, {
      client_name: `Long\u0007 ${'x'.repeat(200)}`,
      redirect_uris: [connectorRedirectUri()],
    });
    expect(long.status).toBe(201);
    expect(long.body.client_name).not.toContain('\u0007');
    expect([...long.body.client_name].length).toBeLessThanOrEqual(100);
  });

  test('redirect URIs that could mislead the consent page are refused', async ({ request }) => {
    const refused = [
      // Cyrillic "\u0430" in place of the Latin "a": a homograph.
      'https://ex\u0430mple.com/callback',
      // A zero-width space in the host.
      'https://exa\u200bmple.com/callback',
      // Userinfo can make the visible host lie.
      'https://connector.example@evil.example.com/callback',
      // A fragment.
      'https://connector.example.com/callback#frag',
      // A trailing dot.
      'https://connector.example.com./callback',
      // Plain http on a non-loopback host.
      'http://connector.example.com/callback',
      // Not absolute.
      '/callback',
      // Too long.
      `https://connector.example.com/${'a'.repeat(2100)}`,
    ];
    for (const uri of refused) {
      const res = await registerClient(request, { client_name: 'E2E Bad Redirect', redirect_uris: [uri] });
      expect.soft(res.status, JSON.stringify(uri)).toBe(400);
      expect.soft(res.body.error, JSON.stringify(uri)).toBe('invalid_redirect_uri');
    }

    // Punycode is how an IDN is registered.
    const punycode = await registerClient(request, {
      client_name: 'E2E Punycode',
      redirect_uris: ['https://xn--exmple-4nf.com/callback'],
    });
    expect(punycode.status).toBe(201);

    // A loopback http redirect is allowed.
    const loopback = await registerClient(request, {
      client_name: 'E2E Loopback',
      redirect_uris: ['http://127.0.0.1:33418/callback'],
    });
    expect(loopback.status).toBe(201);

    // No redirect URI at all.
    const none = await registerClient(request, { client_name: 'E2E None', redirect_uris: [] });
    expect(none.status).toBe(400);
    expect(none.body.error).toBe('invalid_redirect_uri');

    // An unparseable body.
    const garbled = await request.post(`${BASE_URL}/api/v1/oauth/register`, {
      headers: { 'Content-Type': 'application/json' },
      data: '{"client_name": ',
    });
    expect(garbled.status()).toBe(400);
    expect((await garbled.json()).error).toBe('invalid_client_metadata');
  });
});

test.describe('Connector consent', () => {
  test('the consent page shows the redirect-host warning, not the Taskwondo label', async ({ page, request }) => {
    const redirectUri = connectorRedirectUri();
    const host = new URL(redirectUri).host;
    const name = uniqueName('E2E Connector');
    const client = await registerConnector(request, name, redirectUri);

    await signInPage(page, user.token);
    await page.goto(authorizeUrl(newAuthorizeRequest(client.client_id, redirectUri)));
    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });

    await expect(page.getByTestId('oauth-consent-client-name')).toHaveText(name);
    await expect(page.getByText('Taskwondo app', { exact: true })).toHaveCount(0);
    const warning = page.getByTestId('oauth-consent-connector-warning');
    await expect(warning).toBeVisible();
    await expect(warning).toContainText(`${name} registered itself with this server.`);
    await expect(warning).toContainText(`connecting it from ${host} right now`);
    await expect(page.getByTestId('oauth-consent-redirect-host')).toHaveText(host);
    await expect(page.getByTestId('oauth-consent-loopback-hint')).toHaveCount(0);
    await expect(page.getByText('Use Taskwondo\'s tools on your behalf', { exact: false })).toBeVisible();
  });

  test('an impersonating name shows as "MCP client" on the consent page', async ({ page, request }) => {
    const redirectUri = connectorRedirectUri();
    const client = await registerConnector(request, 'Taskwondo MCP', redirectUri);
    expect(client.client_name).toBe('MCP client');

    await signInPage(page, user.token);
    await page.goto(authorizeUrl(newAuthorizeRequest(client.client_id, redirectUri)));
    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByTestId('oauth-consent-client-name')).toHaveText('MCP client');
    await expect(page.getByText('Taskwondo app', { exact: true })).toHaveCount(0);
    await expect(page.getByTestId('oauth-consent-connector-warning')).toBeVisible();
  });

  test('a connector asking for the API resource gets invalid_target only after a click', async ({ page, request }) => {
    const redirectUri = connectorRedirectUri();
    const host = new URL(redirectUri).host;
    const client = await registerConnector(request, uniqueName('E2E Connector'), redirectUri);

    await signInPage(page, user.token);
    // Any navigation to the connector before the click is a failure: an
    // off-site redirect nobody asked for (RFC 9700, section 4.11.2).
    let navigatedEarly = false;
    const early = (url: URL) => url.origin === new URL(redirectUri).origin;
    const earlyHandler = async (route: Route) => {
      navigatedEarly = true;
      await route.fulfill({ status: 200, contentType: 'text/html', body: 'too early' });
    };
    await page.route(early, earlyHandler);

    const req = newAuthorizeRequest(client.client_id, redirectUri, { resource: API_RESOURCE });
    await page.goto(authorizeUrl(req));
    await expect(page.getByRole('heading', { name: "Can't continue signing in" })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByTestId('oauth-consent-redirect-error')).toContainText(host);
    await expect(page.getByText('Error code: invalid_target')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);
    const back = page.getByRole('button', { name: `Return to ${host}` });
    await expect(back).toBeVisible();
    // Give a stray automatic redirect the time it would need.
    await page.waitForTimeout(1_000);
    expect(navigatedEarly).toBe(false);
    expect(new URL(page.url()).pathname).toBe('/oauth/authorize');
    await page.unroute(early, earlyHandler);

    const result = await captureRedirect(page, redirectUri, () => back.click());
    expect(result.error).toBe('invalid_target');
    expect(result.state).toBe(req.state);
    expect(result.iss).toBe(ISSUER);
    expect(result.code).toBeNull();
  });

  test('allowing a connector lists its grant in Connected apps with its host', async ({ page, request }) => {
    const redirectUri = connectorRedirectUri();
    const host = new URL(redirectUri).host;
    const name = uniqueName('E2E Connector');
    const client = await registerConnector(request, name, redirectUri);

    await signInPage(page, user.token);
    // Extra scopes a connector saw elsewhere are filtered, never refused.
    const req = newAuthorizeRequest(client.client_id, redirectUri, { scope: 'taskwondo offline_access' });
    const result = await driveConsent(page, req, 'allow');
    expect(result.error).toBeNull();
    expect(result.code).toBeTruthy();
    expect(result.state).toBe(req.state);
    expect(result.iss).toBe(ISSUER);

    // An absent resource defaults to the MCP resource; the token says so by
    // being refused at the API (see remote-mcp.spec.ts), and by its scope here.
    const tokens = await redeemCode(request, {
      code: result.code!,
      clientId: client.client_id,
      redirectUri,
      verifier: req.pkce.verifier,
      userAgent: 'e2e-connector-platform/1.0',
    });
    expect(tokens.status).toBe(200);
    expect(tokens.body.scope).toBe('taskwondo');

    const grant = (await listGrants(request, user.token)).find((g) => g.client_id === client.client_id);
    expect(grant).toBeDefined();
    expect(grant!.first_party).toBe(false);
    expect(grant!.client_name).toBe(name);
    expect(grant!.redirect_host).toBe(host);
    expect(grant!.scope).toBe('taskwondo');
    expect(grant!.sessions).toHaveLength(1);

    await page.goto(CONNECTED_APPS_PATH);
    await expect(page.getByRole('button', { name: 'Connected Apps' })).toBeVisible({ timeout: 15_000 });
    const item = page.getByRole('list', { name: 'Connected Apps' }).getByTestId('oauth-grant').filter({ hasText: name });
    await expect(item).toHaveCount(1);
    await expect(item.getByTestId('oauth-grant-redirect-host')).toHaveText(host);
    await expect(item.getByText('Taskwondo app', { exact: true })).toHaveCount(0);
    await expect(item.getByTestId('oauth-session')).toHaveCount(1);
    await expect(item.getByTestId('oauth-session')).toContainText('e2e-connector-platform/1.0');
  });

  test('a consented connector is still asked again (no silent consent)', async ({ page, request }) => {
    const redirectUri = connectorRedirectUri();
    const client = await registerConnector(request, uniqueName('E2E Connector'), redirectUri);
    await signInPage(page, user.token);

    const first = await driveConsent(page, newAuthorizeRequest(client.client_id, redirectUri), 'allow');
    expect(first.code).toBeTruthy();

    // The second request renders the consent page again instead of redirecting.
    await page.goto(authorizeUrl(newAuthorizeRequest(client.client_id, redirectUri)));
    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toBeVisible();
  });
});
