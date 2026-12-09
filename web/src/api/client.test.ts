import { afterEach, describe, expect, it, vi } from 'vitest'
import { changeSession, detailPath, readAPI, withQuery } from './client'

afterEach(() => vi.unstubAllGlobals())

describe('controller requests', () => {
  it('keeps query filters and opaque cursors intact', () => {
    const url = withQuery(detailPath('servers', 'build#1'), { object: 'server/build#1', before: 'opaque+&/', unused: '' })
    expect(url).toBe('/servers/build%231?object=server%2Fbuild%231&before=opaque%2B%26%2F')
  })

  it('does not put controller error bodies into client exceptions', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('raw backend trace', { status: 401 })))
    await expect(readAPI('/overview', new AbortController().signal)).rejects.toMatchObject({
      status: 401, message: 'Request failed (401)',
    })
  })

  it('uses the same-origin session cookie and JSON on both session methods', async () => {
    const send = vi.fn(async () => new Response(undefined, { status: 204 }))
    vi.stubGlobal('fetch', send)
    await changeSession('POST', 'demo')
    await changeSession('DELETE')
    expect(send).toHaveBeenNthCalledWith(1, '/api/v1/session', expect.objectContaining({
      method: 'POST', credentials: 'same-origin', body: '{"password":"demo"}',
      headers: expect.objectContaining({ 'Content-Type': 'application/json' }),
    }))
    expect(send).toHaveBeenNthCalledWith(2, '/api/v1/session', expect.objectContaining({
      method: 'DELETE', credentials: 'same-origin', body: undefined,
      headers: expect.objectContaining({ 'Content-Type': 'application/json' }),
    }))
  })
})
