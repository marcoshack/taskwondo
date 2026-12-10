import { describe, it, expect } from 'vitest'
import {
  PENDING_NEXT_KEY,
  PENDING_NEXT_TTL_MS,
  isHttpUrl,
  rememberPendingNext,
  safeNextPath,
  takePendingNext,
  withNext,
} from './safeNext'
import type { KeyValueStore } from './safeNext'

function memoryStore(): KeyValueStore & { data: Map<string, string> } {
  const data = new Map<string, string>()
  return {
    data,
    getItem: (k) => data.get(k) ?? null,
    setItem: (k, v) => void data.set(k, v),
    removeItem: (k) => void data.delete(k),
  }
}

const AUTHORIZE =
  '/oauth/authorize?response_type=code&client_id=taskwondo-mcp' +
  '&redirect_uri=http%3A%2F%2F127.0.0.1%3A53682%2Fcallback&state=xyz' +
  '&code_challenge=abc&code_challenge_method=S256'

describe('safeNextPath', () => {
  it('keeps an in-app path with its query and hash', () => {
    expect(safeNextPath('/d/projects/TF?tab=items#top')).toBe('/d/projects/TF?tab=items#top')
  })

  it('keeps the authorize URL byte for byte', () => {
    expect(safeNextPath(AUTHORIZE)).toBe(AUTHORIZE)
  })

  it.each([
    ['empty', ''],
    ['null', null],
    ['undefined', undefined],
    ['relative', 'd/projects'],
    ['absolute https', 'https://evil.example/'],
    ['javascript', 'javascript:alert(1)'],
    ['data', 'data:text/html,hi'],
    ['protocol-relative', '//evil.example'],
    ['slash backslash', '/\\evil.example'],
    ['backslash slash', '\\/evil.example'],
    ['backslash in path', '/foo\\bar'],
    ['tab between slashes', '/\t/evil.example'],
    ['newline between slashes', '/\n/evil.example'],
    ['carriage return', '/\r/evil.example'],
    ['leading space', ' /d/projects'],
    ['NUL', '/\u0000/evil.example'],
    ['C1 control', '/\u0085/evil.example'],
    ['dot segments collapsing to //', '/..//evil.example'],
    ['encoded dot segments collapsing to //', '/%2e%2e//evil.example'],
    ['too long', '/' + 'a'.repeat(9000)],
  ])('refuses %s', (_name, raw) => {
    expect(safeNextPath(raw as string | null | undefined)).toBeNull()
  })

  it('keeps percent-encoded slashes, which stay one path segment', () => {
    expect(safeNextPath('/%2F%2Fevil.example')).toBe('/%2F%2Fevil.example')
  })
})

describe('withNext', () => {
  it('appends an encoded next', () => {
    expect(withNext('/login', '/a?b=c&d=e')).toBe('/login?next=%2Fa%3Fb%3Dc%26d%3De')
  })

  it('uses & when the path already has a query', () => {
    expect(withNext('/change-password?x=1', '/a')).toBe('/change-password?x=1&next=%2Fa')
  })

  it('drops an unsafe next', () => {
    expect(withNext('/login', '//evil.example')).toBe('/login')
    expect(withNext('/login', null)).toBe('/login')
  })

  it('round-trips through URLSearchParams', () => {
    const url = new URL(withNext('/login', AUTHORIZE), 'https://taskwondo.example.com')
    expect(url.searchParams.get('next')).toBe(AUTHORIZE)
  })
})

describe('isHttpUrl', () => {
  it.each([
    'http://127.0.0.1:53682/callback?code=abc&state=xyz',
    'https://connector.example/callback?error=access_denied',
  ])('accepts %s', (url) => {
    expect(isHttpUrl(url)).toBe(true)
  })

  it.each([
    'javascript:alert(1)',
    'data:text/html,hi',
    'vbscript:x',
    'file:///etc/passwd',
    'ftp://example.com/',
    '/relative/path',
    '//protocol-relative.example',
    '',
    'not a url',
  ])('refuses %s', (url) => {
    expect(isHttpUrl(url)).toBe(false)
  })

  it('refuses non-strings', () => {
    expect(isHttpUrl(undefined)).toBe(false)
    expect(isHttpUrl(null)).toBe(false)
    expect(isHttpUrl(42)).toBe(false)
  })
})

describe('pending next', () => {
  it('survives until taken, once', () => {
    const store = memoryStore()
    rememberPendingNext(store, AUTHORIZE, 1000)
    expect(takePendingNext(store, 2000)).toBe(AUTHORIZE)
    expect(takePendingNext(store, 2000)).toBeNull()
  })

  it('expires', () => {
    const store = memoryStore()
    rememberPendingNext(store, '/a', 0)
    expect(takePendingNext(store, PENDING_NEXT_TTL_MS + 1)).toBeNull()
    expect(store.data.has(PENDING_NEXT_KEY)).toBe(false)
  })

  it('refuses a timestamp from the future', () => {
    const store = memoryStore()
    rememberPendingNext(store, '/a', 10 * 60_000)
    expect(takePendingNext(store, 0)).toBeNull()
  })

  it('stores nothing for an unsafe next, and clears an older one', () => {
    const store = memoryStore()
    rememberPendingNext(store, '/a', 0)
    rememberPendingNext(store, '//evil.example', 0)
    expect(store.data.has(PENDING_NEXT_KEY)).toBe(false)
  })

  it('re-checks a tampered value on the way out', () => {
    const store = memoryStore()
    store.setItem(PENDING_NEXT_KEY, JSON.stringify({ next: '/\\evil.example', at: 0 }))
    expect(takePendingNext(store, 1)).toBeNull()
  })

  it('ignores garbage', () => {
    const store = memoryStore()
    store.setItem(PENDING_NEXT_KEY, '{not json')
    expect(takePendingNext(store, 0)).toBeNull()
    store.setItem(PENDING_NEXT_KEY, '"just a string"')
    expect(takePendingNext(store, 0)).toBeNull()
  })

  it('swallows storage errors', () => {
    const broken: KeyValueStore = {
      getItem: () => {
        throw new Error('denied')
      },
      setItem: () => {
        throw new Error('denied')
      },
      removeItem: () => {
        throw new Error('denied')
      },
    }
    expect(() => rememberPendingNext(broken, '/a')).not.toThrow()
    expect(takePendingNext(broken)).toBeNull()
  })
})
