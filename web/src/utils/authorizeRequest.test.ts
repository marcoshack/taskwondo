import { describe, it, expect } from 'vitest'
import { followsErrorRedirectAutomatically, isIncompleteRequest, readAuthorizeRequest } from './authorizeRequest'

describe('readAuthorizeRequest', () => {
  it('keeps the known parameters verbatim and drops the rest', () => {
    const search = new URLSearchParams(
      'response_type=code&client_id=taskwondo-mcp&redirect_uri=http%3A%2F%2F127.0.0.1%3A5000%2Fcallback' +
        '&state=%3Cscript%3E&code_challenge=abc&code_challenge_method=S256&scope=taskwondo' +
        '&resource=https%3A%2F%2Ftaskwondo.example.com%2Fapi&theme=dark&next=%2F%2Fevil.example',
    )
    expect(readAuthorizeRequest(search)).toEqual({
      params: {
        response_type: 'code',
        client_id: 'taskwondo-mcp',
        redirect_uri: 'http://127.0.0.1:5000/callback',
        state: '<script>',
        code_challenge: 'abc',
        code_challenge_method: 'S256',
        scope: 'taskwondo',
        resource: 'https://taskwondo.example.com/api',
      },
      duplicated: [],
    })
  })

  it('omits absent parameters but keeps empty ones', () => {
    const { params } = readAuthorizeRequest(new URLSearchParams('client_id=a&state='))
    expect(params).toEqual({ client_id: 'a', state: '' })
  })

  it('reports duplicated parameters', () => {
    const { duplicated } = readAuthorizeRequest(
      new URLSearchParams('client_id=a&redirect_uri=x&redirect_uri=y&state=1&state=2'),
    )
    expect(duplicated).toEqual(['redirect_uri', 'state'])
  })
})

describe('isIncompleteRequest', () => {
  it('needs a client and a redirect', () => {
    expect(isIncompleteRequest({})).toBe(true)
    expect(isIncompleteRequest({ client_id: 'a' })).toBe(true)
    expect(isIncompleteRequest({ redirect_uri: 'b' })).toBe(true)
    expect(isIncompleteRequest({ client_id: 'a', redirect_uri: '' })).toBe(true)
    expect(isIncompleteRequest({ client_id: 'a', redirect_uri: 'b' })).toBe(false)
  })
})

describe('followsErrorRedirectAutomatically', () => {
  it('follows for first-party apps and loopback redirects', () => {
    expect(followsErrorRedirectAutomatically({ first_party: true, loopback: false })).toBe(true)
    expect(followsErrorRedirectAutomatically({ first_party: false, loopback: true })).toBe(true)
    expect(followsErrorRedirectAutomatically({ first_party: true, loopback: true })).toBe(true)
  })

  it('asks first for a connector redirecting off-site', () => {
    expect(followsErrorRedirectAutomatically({ first_party: false, loopback: false })).toBe(false)
  })

  it('asks first when the server does not say', () => {
    expect(followsErrorRedirectAutomatically({})).toBe(false)
  })
})
