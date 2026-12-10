/**
 * Post-sign-in redirects (`?next=`) and the browser navigations the OAuth
 * consent page performs.
 *
 * A `next` value arrives in a URL anyone can craft, so it is only ever used as
 * a path inside this app: never a full URL, never protocol-relative, never
 * anything a browser would normalise into another origin. Everything here is
 * pure and free of `@/api/client`, so Vitest can import it without a DOM.
 */

/** Any origin works as the base: only whether the result stays on it matters. */
const PROBE_ORIGIN = 'https://next.invalid'

/**
 * Returns `raw`, normalised, when it is a same-origin path (`/foo?bar#baz`),
 * else null.
 *
 * Refused: absolute URLs (`https://…`, `javascript:…`), protocol-relative
 * `//host`, the backslash forms browsers treat as slashes (`/\host`, `\\host`),
 * and any control character or whitespace, since the URL parser strips tabs and
 * newlines (`/\t/host` becomes `//host`). Whatever is left is parsed against a
 * probe origin and must still resolve to it.
 */
export function safeNextPath(raw: string | null | undefined): string | null {
  if (!raw || raw.length > 8192) return null
  if (!raw.startsWith('/') || raw.startsWith('//')) return null
  // Backslashes and every C0/C1 control or whitespace character.
  // eslint-disable-next-line no-control-regex
  if (/[\\\u0000- \u007f-\u009f]/.test(raw)) return null
  let url: URL
  try {
    url = new URL(raw, PROBE_ORIGIN)
  } catch {
    return null
  }
  if (url.origin !== PROBE_ORIGIN) return null
  // Dot segments can collapse into a protocol-relative path (`/..//host`).
  if (url.pathname.startsWith('//')) return null
  return url.pathname + url.search + url.hash
}

/** `path?next=<next>` when `next` is safe, else just `path`. */
export function withNext(path: string, next: string | null | undefined): string {
  const safe = safeNextPath(next)
  if (!safe) return path
  const sep = path.includes('?') ? '&' : '?'
  return `${path}${sep}next=${encodeURIComponent(safe)}`
}

/**
 * True when `target` is an absolute `http:` or `https:` URL. The consent page
 * navigates only to the server's `redirect_to`, and checks this first so that
 * a misbehaving server can never send the browser to `javascript:` or `data:`.
 */
export function isHttpUrl(target: unknown): target is string {
  if (typeof target !== 'string' || target === '') return false
  try {
    const url = new URL(target)
    return url.protocol === 'http:' || url.protocol === 'https:'
  } catch {
    return false
  }
}

/** The minimal Storage surface the pending-next helpers use. */
export type KeyValueStore = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>

/**
 * Where a `next` waits while the user is away verifying their email address.
 * The verification link opens in a new tab, which does not share
 * sessionStorage, so this one lives in localStorage with an expiry.
 */
export const PENDING_NEXT_KEY = 'taskwondo_pending_next'

/** How long a pending `next` survives: long enough to read an email. */
export const PENDING_NEXT_TTL_MS = 60 * 60 * 1000

/** Remember a safe `next` for after email verification; clear it otherwise. */
export function rememberPendingNext(store: KeyValueStore, next: string | null | undefined, now = Date.now()): void {
  try {
    const safe = safeNextPath(next)
    if (safe) {
      store.setItem(PENDING_NEXT_KEY, JSON.stringify({ next: safe, at: now }))
    } else {
      store.removeItem(PENDING_NEXT_KEY)
    }
  } catch {
    // Storage can be unavailable (private mode, quota); the round trip then
    // simply ends on the default page.
  }
}

/** Read and clear the pending `next`; null when absent, expired or unsafe. */
export function takePendingNext(store: KeyValueStore, now = Date.now()): string | null {
  try {
    const raw = store.getItem(PENDING_NEXT_KEY)
    store.removeItem(PENDING_NEXT_KEY)
    if (!raw) return null
    const parsed: unknown = JSON.parse(raw)
    if (typeof parsed !== 'object' || parsed === null) return null
    const { next, at } = parsed as { next?: unknown; at?: unknown }
    if (typeof next !== 'string' || typeof at !== 'number') return null
    if (now - at > PENDING_NEXT_TTL_MS || at > now + 60_000) return null
    return safeNextPath(next)
  } catch {
    return null
  }
}
