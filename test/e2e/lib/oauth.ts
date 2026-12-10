// Helpers for the OAuth authorization server and remote MCP specs
// (docs/specs/oauth.md, docs/specs/remote_mcp.md).
//
// Everything here talks to the stack the way a real client would: the browser
// drives the consent page, and the token, revoke, register and /mcp endpoints
// are called over HTTP through the same origin (nginx in the e2e stack).

import { createHash, randomBytes, randomUUID } from 'crypto';
import type { APIRequestContext, APIResponse, Page, Route } from '@playwright/test';
import * as api from './api';
import { getAdminToken } from './fixtures';

export const BASE_URL = process.env.BASE_URL || 'http://localhost:5173';

/**
 * The issuer is the API's canonical BASE_URL: lowercase scheme and host, the
 * default port dropped, no trailing slash. `URL.origin` canonicalises the same
 * way, so `http://web:80` (the e2e stack) becomes `http://web`.
 */
export const ISSUER = new URL(BASE_URL).origin;
export const API_RESOURCE = `${ISSUER}/api`;
export const MCP_RESOURCE = `${ISSUER}/mcp`;

export const FIRST_PARTY_CLIENT_ID = 'taskwondo-mcp';
export const REMOTE_MCP_CLIENT_ID = 'taskwondo-mcp-remote';
/** The fixed test-only secret docker-compose.e2e.yml gives both the API and the mcp service. */
export const REMOTE_MCP_CLIENT_SECRET = 'e2e-remote-mcp-client-secret-0123456789abcdef';

export const TOKEN_EXCHANGE_GRANT = 'urn:ietf:params:oauth:grant-type:token-exchange';
export const ACCESS_TOKEN_TYPE = 'urn:ietf:params:oauth:token-type:access_token';

export const ACCESS_TOKEN_RE = /^twko_[0-9a-f]{64}$/;
export const REFRESH_TOKEN_RE = /^twkor_[0-9a-f]{64}$/;
export const DYNAMIC_CLIENT_ID_RE = /^tc_[0-9a-f]{32}$/;

const TEST_PASSWORD = 'TestPass123!';

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

export interface OAuthTestUser {
  id: string;
  email: string;
  displayName: string;
  password: string;
  /** A web-session JWT, the only credential that may consent. */
  token: string;
}

/**
 * Creates an isolated user the way the `testUser` fixture does, for specs that
 * share one user across a serial describe block (each user costs three
 * `/auth/login` calls of the rate-limit budget).
 */
export async function createOAuthTestUser(request: APIRequestContext, label = 'oauth'): Promise<OAuthTestUser> {
  const adminToken = getAdminToken();
  const uniqueId = randomUUID().slice(0, 8);
  const email = `e2e-${label}-${uniqueId}@test.local`;
  const displayName = `E2E ${label} ${uniqueId}`;
  const created = await api.createUser(request, adminToken, email, displayName);
  const tempLogin = await api.login(request, email, created.temporary_password);
  await api.changePassword(request, tempLogin.token, created.temporary_password, TEST_PASSWORD);
  const finalLogin = await api.login(request, email, TEST_PASSWORD);
  await api.setPreference(request, finalLogin.token, 'welcome_dismissed', true);
  return { id: finalLogin.user.id, email, displayName, password: TEST_PASSWORD, token: finalLogin.token };
}

export async function deactivateOAuthTestUser(request: APIRequestContext, user: OAuthTestUser | undefined): Promise<void> {
  if (!user) return;
  await api.deactivateUser(request, getAdminToken(), user.id).catch(() => {});
}

/** Signs the page in as `token` the way the web app stores its session. */
export async function signInPage(page: Page, token: string): Promise<void> {
  await page.addInitScript((value) => {
    window.localStorage.setItem('taskwondo_token', value);
  }, token);
}

/** Creates a `write` user API key (`twk_…`) with the user's web session. */
export async function createUserAPIKey(request: APIRequestContext, jwt: string, name = 'E2E OAuth key'): Promise<string> {
  const res = await request.post(`${BASE_URL}/api/v1/user/api-keys`, {
    headers: { Authorization: `Bearer ${jwt}` },
    data: { name, permissions: ['read', 'write'] },
  });
  if (!res.ok()) throw new Error(`Create API key failed (${res.status()}): ${await res.text()}`);
  const body = await res.json();
  return body.data.key as string;
}

// ---------------------------------------------------------------------------
// PKCE, state, authorize URLs
// ---------------------------------------------------------------------------

export function base64url(buf: Buffer): string {
  return buf.toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

export interface PKCEPair {
  verifier: string;
  challenge: string;
}

/** RFC 7636: a 43-character verifier and its S256 challenge. */
export function pkcePair(): PKCEPair {
  const verifier = base64url(randomBytes(32));
  const challenge = base64url(createHash('sha256').update(verifier).digest());
  return { verifier, challenge };
}

export function randomState(): string {
  return base64url(randomBytes(16));
}

/** A free-looking loopback port; nothing listens on it, the page route captures the redirect. */
export function loopbackRedirectUri(port = 40000 + Math.floor(Math.random() * 20000)): string {
  return `http://127.0.0.1:${port}/callback`;
}

export interface AuthorizeRequest {
  clientId: string;
  redirectUri: string;
  state: string;
  pkce: PKCEPair;
  scope?: string;
  resource?: string;
  responseType?: string;
  /** Overrides or additions, e.g. a duplicated parameter. Appended verbatim. */
  extra?: [string, string][];
}

/** A fresh request for `clientId` with a new PKCE pair and state. */
export function newAuthorizeRequest(
  clientId: string,
  redirectUri: string,
  opts: Partial<Omit<AuthorizeRequest, 'clientId' | 'redirectUri'>> = {},
): AuthorizeRequest {
  return { clientId, redirectUri, state: randomState(), pkce: pkcePair(), ...opts };
}

/** The consent page URL (path only; the page's baseURL supplies the origin). */
export function authorizeUrl(req: AuthorizeRequest): string {
  const params = new URLSearchParams();
  params.set('response_type', req.responseType ?? 'code');
  params.set('client_id', req.clientId);
  params.set('redirect_uri', req.redirectUri);
  params.set('state', req.state);
  params.set('code_challenge', req.pkce.challenge);
  params.set('code_challenge_method', 'S256');
  if (req.scope !== undefined) params.set('scope', req.scope);
  if (req.resource !== undefined) params.set('resource', req.resource);
  for (const [k, v] of req.extra ?? []) params.append(k, v);
  return `/oauth/authorize?${params.toString()}`;
}

// ---------------------------------------------------------------------------
// Driving the consent page
// ---------------------------------------------------------------------------

export interface AuthorizeResult {
  /** The full URL the browser was sent to. */
  url: URL;
  code: string | null;
  state: string | null;
  iss: string | null;
  error: string | null;
}

function toResult(url: URL): AuthorizeResult {
  return {
    url,
    code: url.searchParams.get('code'),
    state: url.searchParams.get('state'),
    iss: url.searchParams.get('iss'),
    error: url.searchParams.get('error'),
  };
}

/**
 * Runs `action` and captures the browser's navigation to `redirectUri`
 * (same origin and path, any query) with `page.route`, answering it with a
 * stub page so nothing has to listen on the loopback port or resolve the
 * connector's host.
 */
export async function captureRedirect(
  page: Page,
  redirectUri: string,
  action: () => Promise<unknown>,
  timeout = 15_000,
): Promise<AuthorizeResult> {
  const target = new URL(redirectUri);
  let resolve!: (url: URL) => void;
  const captured = new Promise<URL>((r) => {
    resolve = r;
  });
  const matcher = (url: URL) => url.origin === target.origin && url.pathname === target.pathname;
  const handler = async (route: Route) => {
    resolve(new URL(route.request().url()));
    await route.fulfill({
      status: 200,
      contentType: 'text/html',
      body: '<!doctype html><title>Callback</title><p>Callback received.</p>',
    });
  };
  await page.route(matcher, handler);
  let timer: NodeJS.Timeout | undefined;
  try {
    await action();
    const timedOut = new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(new Error(`No redirect to ${redirectUri} within ${timeout} ms`)), timeout);
    });
    return toResult(await Promise.race([captured, timedOut]));
  } finally {
    if (timer) clearTimeout(timer);
    await page.unroute(matcher, handler);
  }
}

export const CONSENT_HEADING = 'Allow access to your account?';

/**
 * Opens the consent page for `req`, waits for it to render, clicks Allow or
 * Deny, and returns what the app's redirect URI received.
 */
export async function driveConsent(page: Page, req: AuthorizeRequest, decision: 'allow' | 'deny'): Promise<AuthorizeResult> {
  await page.goto(authorizeUrl(req));
  await page.getByRole('heading', { name: CONSENT_HEADING }).waitFor({ state: 'visible', timeout: 15_000 });
  const button = page.getByRole('button', { name: decision === 'allow' ? 'Allow' : 'Deny', exact: true });
  return captureRedirect(page, req.redirectUri, () => button.click());
}

// ---------------------------------------------------------------------------
// Token, revoke, register
// ---------------------------------------------------------------------------

export interface TokenSuccess {
  access_token: string;
  token_type: string;
  expires_in: number;
  refresh_token?: string;
  scope: string;
  issued_token_type?: string;
}

export interface OAuthErrorBody {
  error: string;
  error_description?: string;
}

export interface ProtocolResponse<T> {
  status: number;
  headers: Record<string, string>;
  body: T;
}

async function protocolResponse<T>(res: APIResponse): Promise<ProtocolResponse<T>> {
  const text = await res.text();
  let body: unknown;
  try {
    body = text ? JSON.parse(text) : undefined;
  } catch {
    body = text;
  }
  return { status: res.status(), headers: res.headers(), body: body as T };
}

export type TokenResponse = ProtocolResponse<TokenSuccess & OAuthErrorBody>;

/** A form post to the token endpoint, optionally with extra headers (User-Agent, Authorization). */
export async function postToken(
  request: APIRequestContext,
  form: Record<string, string>,
  headers: Record<string, string> = {},
): Promise<TokenResponse> {
  const res = await request.post(`${BASE_URL}/api/v1/oauth/token`, { form, headers });
  return protocolResponse(res);
}

export async function redeemCode(
  request: APIRequestContext,
  args: { code: string; clientId: string; redirectUri: string; verifier: string; resource?: string; userAgent?: string },
): Promise<TokenResponse> {
  const form: Record<string, string> = {
    grant_type: 'authorization_code',
    code: args.code,
    client_id: args.clientId,
    redirect_uri: args.redirectUri,
    code_verifier: args.verifier,
  };
  if (args.resource !== undefined) form.resource = args.resource;
  return postToken(request, form, args.userAgent ? { 'User-Agent': args.userAgent } : {});
}

export async function refresh(
  request: APIRequestContext,
  args: { refreshToken: string; clientId: string; userAgent?: string },
): Promise<TokenResponse> {
  return postToken(
    request,
    { grant_type: 'refresh_token', refresh_token: args.refreshToken, client_id: args.clientId },
    args.userAgent ? { 'User-Agent': args.userAgent } : {},
  );
}

export async function revoke(
  request: APIRequestContext,
  args: { token: string; clientId?: string; tokenTypeHint?: 'access_token' | 'refresh_token' },
): Promise<ProtocolResponse<unknown>> {
  const form: Record<string, string> = { token: args.token };
  if (args.clientId) form.client_id = args.clientId;
  if (args.tokenTypeHint) form.token_type_hint = args.tokenTypeHint;
  const res = await request.post(`${BASE_URL}/api/v1/oauth/revoke`, { form });
  return protocolResponse(res);
}

/** `client_secret_basic` (RFC 6749 section 2.3.1): both halves form-urlencoded, then base64. */
export function basicAuth(clientId: string, secret: string): string {
  const enc = (s: string) => encodeURIComponent(s).replace(/%20/g, '+');
  return `Basic ${Buffer.from(`${enc(clientId)}:${enc(secret)}`).toString('base64')}`;
}

/** RFC 8693 exchange as the remote MCP container performs it. */
export async function exchange(
  request: APIRequestContext,
  subjectToken: string,
  opts: { secret?: string; extra?: Record<string, string> } = {},
): Promise<TokenResponse> {
  return postToken(
    request,
    {
      grant_type: TOKEN_EXCHANGE_GRANT,
      subject_token: subjectToken,
      subject_token_type: ACCESS_TOKEN_TYPE,
      ...(opts.extra ?? {}),
    },
    { Authorization: basicAuth(REMOTE_MCP_CLIENT_ID, opts.secret ?? REMOTE_MCP_CLIENT_SECRET) },
  );
}

export interface RegisteredClient {
  client_id: string;
  client_id_issued_at: number;
  client_name: string;
  redirect_uris: string[];
  grant_types: string[];
  response_types: string[];
  token_endpoint_auth_method: string;
}

/** RFC 7591 dynamic registration; returns the raw answer so refusals can be asserted. */
export async function registerClient(
  request: APIRequestContext,
  body: Record<string, unknown>,
): Promise<ProtocolResponse<RegisteredClient & OAuthErrorBody>> {
  const res = await request.post(`${BASE_URL}/api/v1/oauth/register`, { data: body });
  return protocolResponse(res);
}

/** Registers a connector and fails the test when registration does not answer 201. */
export async function registerConnector(
  request: APIRequestContext,
  clientName: string,
  redirectUri: string,
): Promise<RegisteredClient> {
  const res = await registerClient(request, { client_name: clientName, redirect_uris: [redirectUri] });
  if (res.status !== 201) throw new Error(`Register failed (${res.status}): ${JSON.stringify(res.body)}`);
  return res.body;
}

/** A connector redirect on a placeholder host; the page route answers it, nothing resolves it. */
export function connectorRedirectUri(): string {
  return `https://connector-${randomUUID().slice(0, 8)}.example.com/oauth/callback`;
}

/**
 * The whole browser sign-in for `clientId`: consent with Allow, then redeem
 * the code. Fails the test on anything but success.
 */
export async function signInWithBrowser(
  page: Page,
  request: APIRequestContext,
  args: { clientId: string; redirectUri: string; scope?: string; resource?: string; userAgent?: string },
): Promise<TokenSuccess> {
  const req = newAuthorizeRequest(args.clientId, args.redirectUri, { scope: args.scope, resource: args.resource });
  const result = await driveConsent(page, req, 'allow');
  if (!result.code) throw new Error(`Consent did not return a code: ${result.url}`);
  const tokens = await redeemCode(request, {
    code: result.code,
    clientId: args.clientId,
    redirectUri: args.redirectUri,
    verifier: req.pkce.verifier,
    userAgent: args.userAgent,
  });
  if (tokens.status !== 200) throw new Error(`Redeem failed (${tokens.status}): ${JSON.stringify(tokens.body)}`);
  return tokens.body;
}

// ---------------------------------------------------------------------------
// Connected apps (REST)
// ---------------------------------------------------------------------------

export interface GrantSession {
  id: string;
  created_at: string;
  last_used_at: string | null;
  user_agent: string;
}

export interface Grant {
  id: string;
  client_id: string;
  client_name: string;
  first_party: boolean;
  redirect_host: string;
  scope: string;
  created_at: string;
  last_used_at: string | null;
  sessions: GrantSession[];
}

export async function listGrants(request: APIRequestContext, jwt: string): Promise<Grant[]> {
  const res = await request.get(`${BASE_URL}/api/v1/oauth/grants`, {
    headers: { Authorization: `Bearer ${jwt}` },
  });
  if (!res.ok()) throw new Error(`List grants failed (${res.status()}): ${await res.text()}`);
  const body = await res.json();
  return (body.data ?? []) as Grant[];
}

/** Revokes every live grant of the user, so a test starts with a clean Connected apps list. */
export async function revokeAllGrants(request: APIRequestContext, jwt: string): Promise<void> {
  for (const grant of await listGrants(request, jwt)) {
    const res = await request.delete(`${BASE_URL}/api/v1/oauth/grants/${grant.id}`, {
      headers: { Authorization: `Bearer ${jwt}` },
    });
    if (res.status() !== 204 && res.status() !== 404) {
      throw new Error(`Revoke grant failed (${res.status()}): ${await res.text()}`);
    }
  }
}

/** Revokes the user's live grants for the given clients only. */
export async function revokeGrantsFor(request: APIRequestContext, jwt: string, clientIds: string[]): Promise<void> {
  for (const grant of await listGrants(request, jwt)) {
    if (!clientIds.includes(grant.client_id)) continue;
    const res = await request.delete(`${BASE_URL}/api/v1/oauth/grants/${grant.id}`, {
      headers: { Authorization: `Bearer ${jwt}` },
    });
    if (res.status() !== 204 && res.status() !== 404) {
      throw new Error(`Revoke grant failed (${res.status()}): ${await res.text()}`);
    }
  }
}

export const CONNECTED_APPS_PATH = '/preferences/authentication?tab=connected-apps';

// ---------------------------------------------------------------------------
// Envelope helpers
// ---------------------------------------------------------------------------

/** GET/POST/… with a bearer; returns status, headers and the parsed body. */
export async function call(
  request: APIRequestContext,
  method: 'GET' | 'POST' | 'PATCH' | 'DELETE',
  path: string,
  token: string | null,
  data?: unknown,
): Promise<ProtocolResponse<any>> {
  const headers: Record<string, string> = {};
  if (token !== null) headers.Authorization = `Bearer ${token}`;
  const res = await request.fetch(`${BASE_URL}${path}`, {
    method,
    headers,
    ...(data !== undefined ? { data } : {}),
  });
  return protocolResponse(res);
}

/** The `error_key` of an API envelope error, if any. */
export function errorKey(body: any): string | undefined {
  return body?.error?.error_key;
}

// ---------------------------------------------------------------------------
// A tiny MCP Streamable HTTP client (JSON-RPC over POST /mcp)
// ---------------------------------------------------------------------------

export const MCP_URL = `${BASE_URL}/mcp`;
const MCP_PROTOCOL_VERSION = '2025-06-18';

export interface JsonRpcResponse {
  jsonrpc: '2.0';
  id?: number | string;
  result?: any;
  error?: { code: number; message: string; data?: unknown };
}

export interface McpReply {
  status: number;
  headers: Record<string, string>;
  /** The JSON-RPC reply, when the HTTP status carried one. */
  rpc?: JsonRpcResponse;
  /** The raw body, for error envelopes and debugging. */
  text: string;
}

/** Parses one JSON-RPC reply from a JSON body or a single-response SSE stream. */
function parseRpc(contentType: string, text: string): JsonRpcResponse | undefined {
  if (!text) return undefined;
  try {
    if (contentType.includes('text/event-stream')) {
      const data = text
        .split(/\r?\n/)
        .filter((line) => line.startsWith('data:'))
        .map((line) => line.slice(5).trim())
        .filter(Boolean);
      for (let i = data.length - 1; i >= 0; i--) {
        const msg = JSON.parse(data[i]);
        if (msg && (msg.result !== undefined || msg.error !== undefined)) return msg;
      }
      return undefined;
    }
    const msg = JSON.parse(text);
    return msg && msg.jsonrpc === '2.0' ? msg : undefined;
  } catch {
    return undefined;
  }
}

export class McpClient {
  private nextId = 1;
  private protocolVersion: string | null = null;

  constructor(
    private readonly request: APIRequestContext,
    private readonly bearer: string | null,
    /** Sent on every request, e.g. an `Origin` to see the CORS headers a browser client gets. */
    private readonly defaultHeaders: Record<string, string> = {},
  ) {}

  async post(body: unknown, extraHeaders: Record<string, string> = {}): Promise<McpReply> {
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
      Accept: 'application/json, text/event-stream',
      ...this.defaultHeaders,
      ...extraHeaders,
    };
    if (this.bearer !== null) headers.Authorization = `Bearer ${this.bearer}`;
    if (this.protocolVersion) headers['MCP-Protocol-Version'] = this.protocolVersion;
    const res = await this.request.post(MCP_URL, { headers, data: body });
    const text = await res.text();
    const respHeaders = res.headers();
    return {
      status: res.status(),
      headers: respHeaders,
      rpc: parseRpc(respHeaders['content-type'] ?? '', text),
      text,
    };
  }

  async rpc(method: string, params?: unknown): Promise<McpReply> {
    const id = this.nextId++;
    return this.post({ jsonrpc: '2.0', id, method, ...(params !== undefined ? { params } : {}) });
  }

  async initialize(): Promise<McpReply> {
    const reply = await this.rpc('initialize', {
      protocolVersion: MCP_PROTOCOL_VERSION,
      capabilities: {},
      clientInfo: { name: 'taskwondo-e2e', version: '1.0.0' },
    });
    const negotiated = reply.rpc?.result?.protocolVersion;
    if (typeof negotiated === 'string') this.protocolVersion = negotiated;
    return reply;
  }

  async listTools(): Promise<McpReply> {
    return this.rpc('tools/list', {});
  }

  async callTool(name: string, args: Record<string, unknown> = {}): Promise<McpReply> {
    return this.rpc('tools/call', { name, arguments: args });
  }
}

/** All text a tool result carries: text items, embedded text resources, and decoded blobs. */
export function toolResultText(result: any): string {
  const parts: string[] = [];
  for (const item of result?.content ?? []) {
    if (item?.type === 'text' && typeof item.text === 'string') parts.push(item.text);
    const res = item?.resource;
    if (res) {
      if (typeof res.text === 'string') parts.push(res.text);
      if (typeof res.blob === 'string') parts.push(Buffer.from(res.blob, 'base64').toString('utf-8'));
    }
  }
  if (result?.structuredContent !== undefined) parts.push(JSON.stringify(result.structuredContent));
  return parts.join('\n');
}

/** Parses a `WWW-Authenticate: Bearer k="v", …` challenge into its parameters. */
export function parseBearerChallenge(header: string | undefined): { scheme: string; params: Record<string, string> } | null {
  if (!header) return null;
  const match = header.match(/^\s*(\S+)\s*(.*)$/);
  if (!match) return null;
  const params: Record<string, string> = {};
  const re = /([A-Za-z_]+)\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^\s,]+))/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(match[2])) !== null) {
    params[m[1]] = m[2] !== undefined ? m[2].replace(/\\(.)/g, '$1') : m[3];
  }
  return { scheme: match[1], params };
}
