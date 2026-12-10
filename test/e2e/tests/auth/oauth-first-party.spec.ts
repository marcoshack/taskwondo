// The OAuth authorization server with its first-party client, `taskwondo-mcp`
// (docs/specs/oauth.md, "Testing" → Playwright, and "Hardening added at
// implementation").
//
// One user is shared by the whole file (serial) because each user costs login
// budget; tests that count sessions revoke the user's grants first, so they do
// not depend on what earlier tests left behind. The plain `@playwright/test`
// `test` is used on purpose: the shared fixtures would create a user per test.

import { randomUUID } from 'crypto';
import { test, expect } from '@playwright/test';
import type { APIRequestContext } from '@playwright/test';
import * as api from '../../lib/api';
import { getAdminToken } from '../../lib/fixtures';
import {
  ACCESS_TOKEN_RE,
  API_RESOURCE,
  BASE_URL,
  CONNECTED_APPS_PATH,
  CONSENT_HEADING,
  FIRST_PARTY_CLIENT_ID,
  ISSUER,
  type OAuthTestUser,
  REFRESH_TOKEN_RE,
  TOKEN_EXCHANGE_GRANT,
  authorizeUrl,
  call,
  captureRedirect,
  createOAuthTestUser,
  createUserAPIKey,
  deactivateOAuthTestUser,
  driveConsent,
  errorKey,
  listGrants,
  loopbackRedirectUri,
  newAuthorizeRequest,
  parseBearerChallenge,
  redeemCode,
  refresh,
  revoke,
  revokeAllGrants,
  signInPage,
  signInWithBrowser,
} from '../../lib/oauth';

const API_PRM_URL = `${ISSUER}/.well-known/oauth-protected-resource/api`;
const NIL_UUID = '00000000-0000-4000-8000-000000000000';

test.describe.configure({ mode: 'serial' });

let user: OAuthTestUser;
let apiRequest: APIRequestContext;

test.beforeAll(async ({ playwright }) => {
  apiRequest = await playwright.request.newContext();
  user = await createOAuthTestUser(apiRequest, 'oauth1p');
});

test.afterAll(async () => {
  await deactivateOAuthTestUser(apiRequest, user);
  await apiRequest?.dispose();
});

async function meStatus(request: APIRequestContext, token: string): Promise<number> {
  return (await call(request, 'GET', '/api/v1/auth/me', token)).status;
}

test.describe('OAuth first-party sign-in', () => {
  test('metadata documents describe the server', async ({ request }) => {
    const as = await request.get(`${BASE_URL}/.well-known/oauth-authorization-server`);
    expect(as.status()).toBe(200);
    expect(as.headers()['content-type']).toContain('application/json');
    const meta = await as.json();
    expect(meta.issuer).toBe(ISSUER);
    expect(meta.authorization_endpoint).toBe(`${ISSUER}/oauth/authorize`);
    expect(meta.token_endpoint).toBe(`${ISSUER}/api/v1/oauth/token`);
    expect(meta.revocation_endpoint).toBe(`${ISSUER}/api/v1/oauth/revoke`);
    expect(meta.response_types_supported).toEqual(['code']);
    expect(meta.grant_types_supported).toEqual(expect.arrayContaining(['authorization_code', 'refresh_token']));
    expect(meta.code_challenge_methods_supported).toEqual(['S256']);
    expect(meta.token_endpoint_auth_methods_supported).toContain('none');
    expect(meta.revocation_endpoint_auth_methods_supported).toEqual(['none']);
    expect(meta.scopes_supported).toEqual(['taskwondo']);
    expect(meta.authorization_response_iss_parameter_supported).toBe(true);
    // The e2e stack runs with remote MCP on, which adds these (remote_mcp.md).
    expect(meta.registration_endpoint).toBe(`${ISSUER}/api/v1/oauth/register`);
    expect(meta.grant_types_supported).toContain(TOKEN_EXCHANGE_GRANT);
    expect(meta.token_endpoint_auth_methods_supported).toContain('client_secret_basic');

    const prm = await request.get(`${BASE_URL}/.well-known/oauth-protected-resource/api`);
    expect(prm.status()).toBe(200);
    expect(await prm.json()).toEqual({
      resource: API_RESOURCE,
      authorization_servers: [ISSUER],
      scopes_supported: ['taskwondo'],
      bearer_methods_supported: ['header'],
      resource_name: 'Taskwondo API',
    });
  });

  test('a 401 from the API carries the WWW-Authenticate challenge', async ({ request }) => {
    // No bearer: the challenge names the metadata, without error=.
    const anon = await call(request, 'GET', '/api/v1/auth/me', null);
    expect(anon.status).toBe(401);
    const anonChallenge = parseBearerChallenge(anon.headers['www-authenticate']);
    expect(anonChallenge?.scheme).toBe('Bearer');
    expect(anonChallenge?.params.resource_metadata).toBe(API_PRM_URL);
    expect(anonChallenge?.params.error).toBeUndefined();
    // The JSON envelope is unchanged.
    expect(anon.body?.error?.code).toBeTruthy();

    // A well-shaped token nobody issued: same challenge plus invalid_token.
    const bogus = `twko_${'0'.repeat(64)}`;
    const bad = await call(request, 'GET', '/api/v1/auth/me', bogus);
    expect(bad.status).toBe(401);
    const badChallenge = parseBearerChallenge(bad.headers['www-authenticate']);
    expect(badChallenge?.scheme).toBe('Bearer');
    expect(badChallenge?.params.resource_metadata).toBe(API_PRM_URL);
    expect(badChallenge?.params.error).toBe('invalid_token');
  });

  test('the consent page labels the first-party app and shows the loopback hint', async ({ page }) => {
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    await page.goto(authorizeUrl(req));

    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByTestId('oauth-consent-client-name')).toHaveText('Taskwondo MCP');
    await expect(page.getByText('Taskwondo app', { exact: true })).toBeVisible();
    await expect(page.getByTestId('oauth-consent-loopback-hint')).toBeVisible();
    await expect(page.getByTestId('oauth-consent-connector-warning')).toHaveCount(0);
    await expect(page.getByText(`Signed in as ${user.displayName} (${user.email})`)).toBeVisible();
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Deny', exact: true })).toBeVisible();
  });

  test('the consent page cannot be framed', async ({ request }) => {
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const res = await request.get(`${BASE_URL}${authorizeUrl(req)}`);
    expect(res.status()).toBe(200);
    const headers = res.headers();
    expect(headers['x-frame-options']?.toUpperCase()).toBe('DENY');
    // Both nginx and the API serving the SPA send a CSP that forbids framing.
    expect(headers['content-security-policy']).toContain("frame-ancestors 'none'");
  });

  test('an unknown client or a duplicated parameter is shown, never redirected', async ({ page }) => {
    await signInPage(page, user.token);
    const redirectUri = loopbackRedirectUri();
    let redirected = false;
    await page.route(
      (url) => url.origin === new URL(redirectUri).origin,
      async (route) => {
        redirected = true;
        await route.fulfill({ status: 200, body: 'unexpected' });
      },
    );

    // Step-1 error: unknown client.
    await page.goto(authorizeUrl(newAuthorizeRequest('no-such-client', redirectUri)));
    await expect(page.getByRole('heading', { name: "Can't continue signing in" })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByRole('alert')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);

    // A registered client with an unregistered redirect path (exact-path match).
    const wrongPath = redirectUri.replace('/callback', '/elsewhere');
    await page.goto(authorizeUrl(newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, wrongPath)));
    await expect(page.getByRole('heading', { name: "Can't continue signing in" })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);

    // `redirect_uri` given twice: refused outright by the page.
    await page.goto(
      authorizeUrl(
        newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, redirectUri, {
          extra: [['redirect_uri', loopbackRedirectUri()]],
        }),
      ),
    );
    await expect(page.getByRole('heading', { name: "Can't continue signing in" })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);

    expect(redirected).toBe(false);
  });

  test('a step-2 error redirects back with error, state and iss without showing Allow', async ({ page }) => {
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri(), { scope: 'admin' });
    const result = await captureRedirect(page, req.redirectUri, () => page.goto(authorizeUrl(req), { waitUntil: 'commit' }));
    expect(result.error).toBe('invalid_scope');
    expect(result.state).toBe(req.state);
    expect(result.iss).toBe(ISSUER);
    expect(result.code).toBeNull();
  });

  test('signed out, the consent page round-trips through /login?next=', async ({ page }) => {
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const path = authorizeUrl(req);
    await page.goto(path);

    await expect(page).toHaveURL(/\/login\?next=/, { timeout: 15_000 });
    const next = new URL(page.url()).searchParams.get('next');
    expect(next).toBe(path);

    await page.getByLabel('Email').fill(user.email);
    await page.getByLabel('Password').fill(user.password);
    await page.getByRole('button', { name: 'Sign in', exact: true }).click();

    await expect(page).toHaveURL(/\/oauth\/authorize\?/, { timeout: 15_000 });
    const back = new URL(page.url());
    expect(back.searchParams.get('client_id')).toBe(FIRST_PARTY_CLIENT_ID);
    expect(back.searchParams.get('state')).toBe(req.state);
    expect(back.searchParams.get('code_challenge')).toBe(req.pkce.challenge);
    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByTestId('oauth-consent-client-name')).toHaveText('Taskwondo MCP');
  });

  test('Deny returns access_denied with state and iss', async ({ page }) => {
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const result = await driveConsent(page, req, 'deny');
    expect(result.error).toBe('access_denied');
    expect(result.state).toBe(req.state);
    expect(result.iss).toBe(ISSUER);
    expect(result.code).toBeNull();
    await expect(page.getByText('Callback received.')).toBeVisible();
  });

  test('full flow: allow, redeem, /auth/me, refresh, replay inside and after the grace window', async ({ page, request }) => {
    test.setTimeout(90_000);
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());

    const result = await driveConsent(page, req, 'allow');
    expect(result.error).toBeNull();
    expect(result.code).toMatch(/^[0-9a-f]{64}$/);
    expect(result.state).toBe(req.state);
    expect(result.iss).toBe(ISSUER);

    const first = await redeemCode(request, {
      code: result.code!,
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: req.redirectUri,
      verifier: req.pkce.verifier,
    });
    expect(first.status).toBe(200);
    expect(first.headers['cache-control']).toContain('no-store');
    expect(first.body.access_token).toMatch(ACCESS_TOKEN_RE);
    expect(first.body.refresh_token).toMatch(REFRESH_TOKEN_RE);
    expect(first.body.token_type).toBe('Bearer');
    expect(first.body.expires_in).toBe(3600);
    expect(first.body.scope).toBe('taskwondo');

    // The token is an API credential for this user, and says which app it is.
    const me = await call(request, 'GET', '/api/v1/auth/me', first.body.access_token);
    expect(me.status).toBe(200);
    expect(me.body.data.email).toBe(user.email);
    expect(me.body.data.oauth_client?.client_id).toBe(FIRST_PARTY_CLIENT_ID);
    expect(me.body.data.oauth_client?.client_name).toBe('Taskwondo MCP');

    // And it reaches ordinary routes under the user's RBAC.
    const projects = await call(request, 'GET', '/api/v1/default/projects', first.body.access_token);
    expect(projects.status).toBe(200);

    // Refresh rotates the pair inside the same session.
    const second = await refresh(request, { refreshToken: first.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(second.status).toBe(200);
    expect(second.body.access_token).toMatch(ACCESS_TOKEN_RE);
    expect(second.body.refresh_token).toMatch(REFRESH_TOKEN_RE);
    expect(second.body.refresh_token).not.toBe(first.body.refresh_token);
    expect(await meStatus(request, second.body.access_token)).toBe(200);

    // Replay inside the 10 s grace window: refused, but the session survives.
    const early = await refresh(request, { refreshToken: first.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(early.status).toBe(400);
    expect(early.body.error).toBe('invalid_grant');
    expect(await meStatus(request, second.body.access_token)).toBe(200);

    // Replay after the window: theft. The session dies, both pairs with it.
    await new Promise((r) => setTimeout(r, 11_500));
    const late = await refresh(request, { refreshToken: first.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(late.status).toBe(400);
    expect(late.body.error).toBe('invalid_grant');
    expect(await meStatus(request, second.body.access_token)).toBe(401);
    const afterDeath = await refresh(request, { refreshToken: second.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(afterDeath.status).toBe(400);
    expect(afterDeath.body.error).toBe('invalid_grant');
  });

  test('PKCE: a wrong verifier is invalid_grant and burns the code without revoking anything', async ({ page, request }) => {
    await signInPage(page, user.token);
    // A live session of the same grant that must survive the burned code.
    const other = await signInWithBrowser(page, request, {
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: loopbackRedirectUri(),
    });

    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const result = await driveConsent(page, req, 'allow');
    expect(result.code).toBeTruthy();

    const wrong = await redeemCode(request, {
      code: result.code!,
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: req.redirectUri,
      verifier: `${req.pkce.verifier.slice(0, -1)}${req.pkce.verifier.endsWith('A') ? 'B' : 'A'}`,
    });
    expect(wrong.status).toBe(400);
    expect(wrong.body.error).toBe('invalid_grant');
    expect(wrong.headers['cache-control']).toContain('no-store');

    // The code is burned: the right verifier no longer works…
    const retry = await redeemCode(request, {
      code: result.code!,
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: req.redirectUri,
      verifier: req.pkce.verifier,
    });
    expect(retry.status).toBe(400);
    expect(retry.body.error).toBe('invalid_grant');

    // …and reusing a burned code revoked nothing.
    expect(await meStatus(request, other.access_token)).toBe(200);
  });

  test('code reuse is invalid_grant and revokes the session the first redemption created', async ({ page, request }) => {
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const result = await driveConsent(page, req, 'allow');
    const redeem = () =>
      redeemCode(request, {
        code: result.code!,
        clientId: FIRST_PARTY_CLIENT_ID,
        redirectUri: req.redirectUri,
        verifier: req.pkce.verifier,
      });

    const first = await redeem();
    expect(first.status).toBe(200);
    expect(await meStatus(request, first.body.access_token)).toBe(200);

    const again = await redeem();
    expect(again.status).toBe(400);
    expect(again.body.error).toBe('invalid_grant');

    expect(await meStatus(request, first.body.access_token)).toBe(401);
    const rotated = await refresh(request, { refreshToken: first.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(rotated.body.error).toBe('invalid_grant');
  });

  test('a code is bound to its redirect URI, and a public client presenting a secret is invalid_client', async ({
    page,
    request,
  }) => {
    await signInPage(page, user.token);
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const result = await driveConsent(page, req, 'allow');

    const otherPort = loopbackRedirectUri();
    const wrongRedirect = await redeemCode(request, {
      code: result.code!,
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: otherPort,
      verifier: req.pkce.verifier,
    });
    expect(wrongRedirect.status).toBe(400);
    expect(wrongRedirect.body.error).toBe('invalid_grant');

    // The mismatch burned the code: the right redirect no longer redeems it.
    const retry = await redeemCode(request, {
      code: result.code!,
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: req.redirectUri,
      verifier: req.pkce.verifier,
    });
    expect(retry.status).toBe(400);
    expect(retry.body.error).toBe('invalid_grant');

    // A public client presenting a secret is invalid_client.
    const withBasic = await request.post(`${BASE_URL}/api/v1/oauth/token`, {
      form: { grant_type: 'refresh_token', refresh_token: `twkor_${'0'.repeat(64)}`, client_id: FIRST_PARTY_CLIENT_ID },
      headers: { Authorization: `Basic ${Buffer.from(`${FIRST_PARTY_CLIENT_ID}:not-a-secret`).toString('base64')}` },
    });
    expect(withBasic.status()).toBe(401);
    expect((await withBasic.json()).error).toBe('invalid_client');
  });

  test('an OAuth token is barred from the deny-listed routes; a refresh token is not a bearer', async ({ page, request }) => {
    await signInPage(page, user.token);
    const tokens = await signInWithBrowser(page, request, {
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: loopbackRedirectUri(),
    });
    const bearer = tokens.access_token;
    const keyIds = async () =>
      ((await call(request, 'GET', '/api/v1/user/api-keys', user.token)).body.data as Array<{ id: string }>)
        .map((k) => k.id)
        .sort();
    const keysBefore = await keyIds();

    const barred: Array<{ method: 'GET' | 'POST' | 'PATCH' | 'DELETE'; path: string; data?: unknown; keys?: string[] }> = [
      { method: 'POST', path: '/api/v1/user/api-keys', data: { name: 'from oauth', permissions: ['write'] } },
      { method: 'PATCH', path: `/api/v1/user/api-keys/${NIL_UUID}`, data: { name: 'renamed' } },
      { method: 'DELETE', path: `/api/v1/user/api-keys/${NIL_UUID}` },
      // A wrong old password, so a missing bar fails this test without changing the shared user's password.
      { method: 'POST', path: '/api/v1/auth/change-password', data: { old_password: 'not-the-password', new_password: 'Another123!' } },
      { method: 'POST', path: '/api/v1/auth/refresh' },
      // Consent and Connected-apps writes: the contract accepts either 403 here.
      {
        method: 'GET',
        path: `/api/v1/oauth/authorize/client?client_id=${FIRST_PARTY_CLIENT_ID}&redirect_uri=${encodeURIComponent(loopbackRedirectUri())}`,
        keys: ['oauth_route_barred', 'oauth_requires_web_session'],
      },
      {
        method: 'POST',
        path: '/api/v1/oauth/authorize',
        data: { client_id: FIRST_PARTY_CLIENT_ID, redirect_uri: loopbackRedirectUri(), decision: 'allow', user_id: user.id },
        keys: ['oauth_route_barred', 'oauth_requires_web_session'],
      },
      { method: 'DELETE', path: `/api/v1/oauth/grants/${NIL_UUID}`, keys: ['oauth_route_barred', 'oauth_requires_web_session'] },
      {
        method: 'DELETE',
        path: `/api/v1/oauth/grants/${NIL_UUID}/sessions/${NIL_UUID}`,
        keys: ['oauth_route_barred', 'oauth_requires_web_session'],
      },
      { method: 'DELETE', path: `/api/v1/user/connected-accounts/${NIL_UUID}` },
      { method: 'GET', path: '/api/v1/admin/users' },
      { method: 'POST', path: '/api/v1/admin/users', data: { email: 'x@test.local', display_name: 'x' } },
      { method: 'GET', path: '/metrics' },
    ];

    for (const row of barred) {
      const res = await call(request, row.method, row.path, bearer, row.data);
      expect.soft(res.status, `${row.method} ${row.path}`).toBe(403);
      expect.soft(res.body?.error?.code, `${row.method} ${row.path}`).toBe('FORBIDDEN');
      expect.soft(row.keys ?? ['oauth_route_barred'], `${row.method} ${row.path}`).toContain(errorKey(res.body));
    }

    // A percent-encoded barred path is never served.
    const encoded = await call(request, 'POST', '/api/v1/user/api%2Dkeys', bearer, { name: 'encoded', permissions: ['write'] });
    expect([403, 404, 405]).toContain(encoded.status);

    // Reads outside the deny-list keep working.
    expect((await call(request, 'GET', '/api/v1/user/api-keys', bearer)).status).toBe(200);
    expect((await call(request, 'GET', '/api/v1/default/projects', bearer)).status).toBe(200);

    // Nothing above minted a key, under either name.
    const keys = await call(request, 'GET', '/api/v1/user/api-keys', user.token);
    const names = (keys.body.data as Array<{ name: string }>).map((k) => k.name);
    expect(names).not.toContain('from oauth');
    expect(names).not.toContain('encoded');
    expect(await keyIds()).toEqual(keysBefore);

    // The refresh token is never a bearer.
    const asBearer = await call(request, 'GET', '/api/v1/auth/me', tokens.refresh_token!);
    expect(asBearer.status).toBe(401);
  });

  test('revoking a token over RFC 7009', async ({ page, request }) => {
    await signInPage(page, user.token);
    const a = await signInWithBrowser(page, request, { clientId: FIRST_PARTY_CLIENT_ID, redirectUri: loopbackRedirectUri() });

    // An unknown token is still 200.
    const unknown = await revoke(request, { token: `twko_${'f'.repeat(64)}`, clientId: FIRST_PARTY_CLIENT_ID });
    expect(unknown.status).toBe(200);

    // An access token revokes only itself: the refresh token still works.
    expect((await revoke(request, { token: a.access_token, clientId: FIRST_PARTY_CLIENT_ID })).status).toBe(200);
    expect(await meStatus(request, a.access_token)).toBe(401);
    const b = await refresh(request, { refreshToken: a.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID });
    expect(b.status).toBe(200);

    // A refresh token revokes its session.
    expect((await revoke(request, { token: b.body.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID })).status).toBe(200);
    expect(await meStatus(request, b.body.access_token)).toBe(401);
  });

  test('Connected apps: two sessions, sign one out, then revoke the grant', async ({ page, request }) => {
    test.setTimeout(90_000);
    await revokeAllGrants(request, user.token);
    await signInPage(page, user.token);

    const deviceA = 'e2e-device-A/1.0';
    const deviceB = 'e2e-device-B/1.0';
    const a = await signInWithBrowser(page, request, {
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: loopbackRedirectUri(),
      userAgent: deviceA,
    });
    const b = await signInWithBrowser(page, request, {
      clientId: FIRST_PARTY_CLIENT_ID,
      redirectUri: loopbackRedirectUri(),
      userAgent: deviceB,
    });

    // Both sessions sit under one grant.
    const grants = (await listGrants(request, user.token)).filter((g) => g.client_id === FIRST_PARTY_CLIENT_ID);
    expect(grants).toHaveLength(1);
    expect(grants[0].first_party).toBe(true);
    expect(grants[0].scope).toBe('taskwondo');
    expect(grants[0].sessions.map((s) => s.user_agent).sort()).toEqual([deviceA, deviceB].sort());

    await page.goto(CONNECTED_APPS_PATH);
    await expect(page.getByRole('button', { name: 'Connected Apps' })).toBeVisible({ timeout: 15_000 });
    const list = page.getByRole('list', { name: 'Connected Apps' });
    const grant = list.getByTestId('oauth-grant').filter({ hasText: 'Taskwondo MCP' });
    await expect(grant).toHaveCount(1);
    await expect(grant.getByText('Taskwondo app', { exact: true })).toBeVisible();
    await expect(grant.getByTestId('oauth-grant-redirect-host')).toHaveCount(0);
    const sessions = grant.getByRole('list', { name: 'Devices' }).getByTestId('oauth-session');
    await expect(sessions).toHaveCount(2);

    // Sign device B out.
    await sessions.filter({ hasText: deviceB }).getByRole('button', { name: 'Sign out' }).click();
    const signOutDialog = page.getByRole('dialog');
    await expect(signOutDialog.getByRole('heading', { name: 'Sign Out Device' })).toBeVisible();
    await signOutDialog.getByRole('button', { name: 'Sign out', exact: true }).click();
    await expect(page.getByLabel('Device signed out')).toBeVisible();
    await expect(signOutDialog).toHaveCount(0);
    await expect(sessions).toHaveCount(1);
    await expect(sessions.first()).toContainText(deviceA);
    // With one device left, only Revoke remains.
    await expect(grant.getByRole('button', { name: 'Sign out' })).toHaveCount(0);

    expect(await meStatus(request, b.access_token)).toBe(401);
    expect((await refresh(request, { refreshToken: b.refresh_token!, clientId: FIRST_PARTY_CLIENT_ID })).body.error).toBe(
      'invalid_grant',
    );
    expect(await meStatus(request, a.access_token)).toBe(200);

    // Revoke the whole app.
    await grant.getByRole('button', { name: 'Revoke' }).click();
    const revokeDialog = page.getByRole('dialog');
    await expect(revokeDialog.getByRole('heading', { name: 'Revoke App Access' })).toBeVisible();
    await revokeDialog.getByRole('button', { name: 'Revoke', exact: true }).click();
    await expect(page.getByLabel('App access revoked')).toBeVisible();
    await expect(page.getByTestId('oauth-grant').filter({ hasText: 'Taskwondo MCP' })).toHaveCount(0);
    await expect(page.getByText(/^No apps are signed in\./)).toBeVisible();

    expect(await meStatus(request, a.access_token)).toBe(401);
    expect((await listGrants(request, user.token)).filter((g) => g.client_id === FIRST_PARTY_CLIENT_ID)).toHaveLength(0);
  });
});

test.describe('Keys and web sessions (hardening)', () => {
  test('a twk_ key cannot become a browser session or consent', async ({ request }) => {
    const key = await createUserAPIKey(request, user.token);
    expect(key).toMatch(/^twk_/);

    const refreshed = await call(request, 'POST', '/api/v1/auth/refresh', key);
    expect(refreshed.status).toBe(403);
    expect(errorKey(refreshed.body)).toBe('requires_web_session');

    const changed = await call(request, 'POST', '/api/v1/auth/change-password', key, {
      old_password: user.password,
      new_password: 'Changed123!',
    });
    expect(changed.status).toBe(403);
    expect(errorKey(changed.body)).toBe('requires_web_session');

    const consent = await call(
      request,
      'GET',
      `/api/v1/oauth/authorize/client?${new URLSearchParams({
        client_id: FIRST_PARTY_CLIENT_ID,
        redirect_uri: loopbackRedirectUri(),
        response_type: 'code',
        state: 'abc',
        code_challenge: 'E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM',
        code_challenge_method: 'S256',
      })}`,
      key,
    );
    expect(consent.status).toBe(403);
    expect(errorKey(consent.body)).toBe('oauth_requires_web_session');

    // Listing Connected apps is allowed with a key; revoking is not.
    expect((await call(request, 'GET', '/api/v1/oauth/grants', key)).status).toBe(200);
    const del = await call(request, 'DELETE', `/api/v1/oauth/grants/${NIL_UUID}`, key);
    expect(del.status).toBe(403);
    expect(errorKey(del.body)).toBe('oauth_requires_web_session');

    // The password did not change: the user still signs in with the old one.
    const login = await api.login(request, user.email, user.password);
    expect(login.token).toBeTruthy();
  });

  test('a user who must change their password cannot consent', async ({ page, request }) => {
    const adminToken = getAdminToken();
    const email = `e2e-oauth-forced-${randomUUID().slice(0, 8)}@test.local`;
    const created = await api.createUser(request, adminToken, email, 'E2E Forced Change');
    try {
      const temp = await api.login(request, email, created.temporary_password);
      expect(temp.force_password_change).toBe(true);

      const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
      const params = new URLSearchParams({
        client_id: req.clientId,
        redirect_uri: req.redirectUri,
        response_type: 'code',
        state: req.state,
        code_challenge: req.pkce.challenge,
        code_challenge_method: 'S256',
      });
      const info = await call(request, 'GET', `/api/v1/oauth/authorize/client?${params}`, temp.token);
      expect(info.status).toBe(403);
      expect(errorKey(info.body)).toBe('oauth_password_change_required');

      const decide = await call(request, 'POST', '/api/v1/oauth/authorize', temp.token, {
        ...Object.fromEntries(params),
        decision: 'allow',
        user_id: created.user.id,
      });
      expect(decide.status).toBe(403);
      expect(errorKey(decide.body)).toBe('oauth_password_change_required');

      // The page sends the user to change it first, keeping the request as `next`.
      await signInPage(page, temp.token);
      await page.goto(authorizeUrl(req));
      await expect(page).toHaveURL(/\/change-password\?next=/, { timeout: 15_000 });
      expect(new URL(page.url()).searchParams.get('next')).toBe(authorizeUrl(req));
      await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);
    } finally {
      await api.deactivateUser(request, adminToken, created.user.id).catch(() => {});
    }
  });

  test('a decision for another account than the one shown is refused', async ({ page, request }) => {
    const req = newAuthorizeRequest(FIRST_PARTY_CLIENT_ID, loopbackRedirectUri());
    const params = {
      client_id: req.clientId,
      redirect_uri: req.redirectUri,
      response_type: 'code',
      state: req.state,
      code_challenge: req.pkce.challenge,
      code_challenge_method: 'S256',
      decision: 'allow',
    };

    // Over HTTP: the id is required, and must be the caller's.
    const missing = await call(request, 'POST', '/api/v1/oauth/authorize', user.token, params);
    expect(missing.status).toBe(400);
    const other = await call(request, 'POST', '/api/v1/oauth/authorize', user.token, { ...params, user_id: NIL_UUID });
    expect(other.status).toBe(409);
    expect(errorKey(other.body)).toBe('oauth_account_changed');

    // In the browser: the page shows this user, then another tab signs in as
    // someone else (the session lives in localStorage, shared by every tab).
    let redirected = false;
    const target = new URL(req.redirectUri);
    await page.route(
      (url) => url.origin === target.origin,
      async (route) => {
        redirected = true;
        await route.fulfill({ status: 200, body: 'unexpected' });
      },
    );
    await signInPage(page, user.token);
    await page.goto(authorizeUrl(req));
    await expect(page.getByRole('heading', { name: CONSENT_HEADING })).toBeVisible({ timeout: 15_000 });
    await expect(page.getByText(`Signed in as ${user.displayName} (${user.email})`)).toBeVisible();
    await page.evaluate((token) => window.localStorage.setItem('taskwondo_token', token), getAdminToken());

    await page.getByRole('button', { name: 'Allow', exact: true }).click();
    await expect(page.getByRole('alert')).toHaveText(
      'You signed in as a different account in another tab. Reload this page to continue.',
    );
    await expect(page.getByRole('button', { name: 'Reload page' })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Allow', exact: true })).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Deny', exact: true })).toHaveCount(0);
    expect(redirected).toBe(false);
  });

  for (const evil of ['//evil.example.com/steal', '/\\evil.example.com/steal']) {
    test(`login ignores an off-site next (${JSON.stringify(evil)})`, async ({ page }) => {
      await page.goto(`/login?next=${encodeURIComponent(evil)}`);
      await page.getByLabel('Email').fill(user.email);
      await page.getByLabel('Password').fill(user.password);
      await page.getByRole('button', { name: 'Sign in', exact: true }).click();

      await expect(page).toHaveURL(/\/d\/projects/, { timeout: 15_000 });
      expect(new URL(page.url()).origin).toBe(new URL(BASE_URL).origin);
    });
  }
});
