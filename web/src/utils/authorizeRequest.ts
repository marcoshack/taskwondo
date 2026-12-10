/**
 * Reading an OAuth authorization request off the consent page's query string.
 *
 * Every value here is attacker-controlled: whoever built the link chose it.
 * The page forwards the values to the API verbatim, renders none of them, and
 * never builds a URL from them; the API validates everything and answers with
 * the only URL the page will ever navigate to.
 *
 * Pure and free of `@/api/client`, so Vitest can import it without a DOM.
 */

/** The authorization request parameters the consent page forwards. */
export const AUTHORIZE_PARAM_NAMES = [
  'response_type',
  'client_id',
  'redirect_uri',
  'state',
  'code_challenge',
  'code_challenge_method',
  'scope',
  'resource',
] as const

export type AuthorizeParamName = (typeof AUTHORIZE_PARAM_NAMES)[number]

/** The parameters present on the authorize URL; absent ones are omitted. */
export type AuthorizeParams = Partial<Record<AuthorizeParamName, string>>

export interface AuthorizeRequest {
  params: AuthorizeParams
  /**
   * Parameters given more than once. RFC 6749 section 3.1 forbids it, and the
   * page refuses such a request outright rather than guess which copy the
   * client meant (or let the API see a different one than the page did).
   */
  duplicated: AuthorizeParamName[]
}

export function readAuthorizeRequest(search: URLSearchParams): AuthorizeRequest {
  const params: AuthorizeParams = {}
  const duplicated: AuthorizeParamName[] = []
  for (const name of AUTHORIZE_PARAM_NAMES) {
    const values = search.getAll(name)
    if (values.length > 1) duplicated.push(name)
    if (values.length > 0) params[name] = values[0]
  }
  return { params, duplicated }
}

/** True when the request names no client or no redirect at all. */
export function isIncompleteRequest(params: AuthorizeParams): boolean {
  return !params.client_id || !params.redirect_uri
}

/** What the server says about the client behind a step-2 error redirect. */
export interface ErrorRedirectClient {
  first_party?: boolean
  loopback?: boolean
}

/**
 * Whether the page may follow a step-2 error redirect without asking.
 *
 * A first-party app, or any app listening on the user's own machine, gets the
 * error back automatically: the user just started signing in there. A
 * self-registered connector's redirect is an arbitrary site, so sending the
 * browser there unprompted would let anyone who registers a client use this
 * server as an open redirector (RFC 9700, section 4.11.2). The user clicks to
 * go back instead. Missing fields (an older server) count as "no".
 */
export function followsErrorRedirectAutomatically(client: ErrorRedirectClient): boolean {
  return client.first_party === true || client.loopback === true
}
