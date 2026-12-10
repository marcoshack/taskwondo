import { api } from './client'
import type { AuthorizeParams } from '@/utils/authorizeRequest'

// The browser side of Taskwondo's OAuth authorization server: the consent page
// and Connected apps. The token endpoints are for apps, not for this client.

export type AuthorizeDecision = 'allow' | 'deny'

/** What the consent page renders. */
export interface ConsentInfo {
  client_id: string
  client_name: string
  first_party: boolean
  scopes: string[]
  resource: string
  /** Host (and port, if any) of the redirect URI: the part a client can't fake. */
  redirect_host: string
  loopback: boolean
}

/** A request the server can only answer by sending the browser back with an error. */
export interface ConsentRedirect {
  redirect_error: string
  redirect_to: string
  /** Whether the client is one of Taskwondo's own apps. */
  first_party?: boolean
  /** Whether `redirect_to` points at the user's own machine. */
  loopback?: boolean
  /** Host (and port, if any) of `redirect_to`, as the server parsed it. */
  redirect_host?: string
}

export type ConsentInfoResponse = ConsentInfo | ConsentRedirect

export function isConsentRedirect(info: ConsentInfoResponse): info is ConsentRedirect {
  return typeof (info as ConsentRedirect).redirect_error === 'string'
}

export async function getConsentInfo(params: AuthorizeParams): Promise<ConsentInfoResponse> {
  const res = await api.get<{ data: ConsentInfoResponse }>('/oauth/authorize/client', { params })
  return res.data.data
}

/**
 * Records the user's decision; returns the URL to send the browser to.
 *
 * `userId` is the account the page showed. If this tab's session now belongs
 * to someone else (a sign-in in another tab), the server refuses with
 * `oauth_account_changed` rather than granting the other account.
 */
export async function submitConsent(
  params: AuthorizeParams,
  decision: AuthorizeDecision,
  userId: string,
): Promise<string> {
  const res = await api.post<{ data: { redirect_to: string } }>('/oauth/authorize', {
    ...params,
    decision,
    user_id: userId,
  })
  return res.data.data.redirect_to
}

// Connected apps

export interface OAuthSession {
  id: string
  created_at: string
  last_used_at: string | null
  user_agent: string
}

export interface OAuthGrant {
  id: string
  client_id: string
  client_name: string
  first_party: boolean
  /** Where a connector sends its users back to; empty for first-party apps. */
  redirect_host: string
  scope: string
  created_at: string
  last_used_at: string | null
  sessions: OAuthSession[]
}

export async function listOAuthGrants(): Promise<OAuthGrant[]> {
  const res = await api.get<{ data: OAuthGrant[] }>('/oauth/grants')
  return res.data.data ?? []
}

export async function revokeOAuthGrant(grantId: string): Promise<void> {
  await api.delete(`/oauth/grants/${encodeURIComponent(grantId)}`)
}

export async function revokeOAuthSession(grantId: string, sessionId: string): Promise<void> {
  await api.delete(`/oauth/grants/${encodeURIComponent(grantId)}/sessions/${encodeURIComponent(sessionId)}`)
}
