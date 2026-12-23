import { beforeEach, expect, test, vi } from 'vitest'
import { ApiError, call, Cancelled, hooks, readLines, setTeam } from './api.ts'

const json = (status: number, body: unknown) => new Response(status === 204 ? null : JSON.stringify(body), { status })
const answers = (...rs: Response[]) => {
  const f = vi.fn(async (..._: Parameters<typeof fetch>) => rs.shift()!)
  vi.stubGlobal('fetch', f)
  return f
}

beforeEach(() => { setTeam('tm_a'); hooks.signedOut = vi.fn(); hooks.reauth = vi.fn(async () => true) })

test('sends the team and never a token', async () => {
  const f = answers(json(200, []))
  await call('GET', '/projects')
  const headers = f.mock.calls[0]![1]!.headers as Record<string, string>
  expect(headers).toEqual({ 'X-Hanrel-Team': 'tm_a' })
})

test('asks for a re-auth once, then repeats the request', async () => {
  const f = answers(json(403, { error: 'confirm it is you first', code: 'reauth' }), json(200, { value: 'x' }))
  expect(await call('POST', '/reveal')).toEqual({ value: 'x' })
  expect(hooks.reauth).toHaveBeenCalledTimes(1)
  expect(f).toHaveBeenCalledTimes(2)
})

test('a request refused again after a re-auth does not loop', async () => {
  answers(json(403, { error: 'no', code: 'reauth' }), json(403, { error: 'no', code: 'reauth' }))
  await expect(call('POST', '/reveal')).rejects.toBeInstanceOf(ApiError)
  expect(hooks.reauth).toHaveBeenCalledTimes(1)
})

test('closing the re-auth dialog cancels', async () => {
  hooks.reauth = async () => false
  const f = answers(json(403, { error: 'no', code: 'reauth' }))
  await expect(call('POST', '/reveal')).rejects.toBeInstanceOf(Cancelled)
  expect(f).toHaveBeenCalledTimes(1)
})

test('two requests share one re-auth dialog', async () => {
  answers(json(403, { code: 'reauth' }), json(403, { code: 'reauth' }), json(200, 1), json(200, 2))
  await Promise.all([call('POST', '/a'), call('POST', '/b')])
  expect(hooks.reauth).toHaveBeenCalledTimes(1)
})

test('a 401 is retried once, since a re-auth may just have moved the session', async () => {
  answers(json(401, { error: 'not signed in', code: 'session' }), json(200, 'ok'))
  expect(await call('GET', '/projects')).toBe('ok')
  expect(hooks.signedOut).not.toHaveBeenCalled()
  answers(json(401, { error: 'not signed in', code: 'session' }), json(401, { error: 'not signed in', code: 'session' }))
  await expect(call('GET', '/projects')).rejects.toThrow('You are signed out.')
  expect(hooks.signedOut).toHaveBeenCalledTimes(1)
})

test('a wrong password is an answer, not a lost session', async () => {
  const f = answers(json(401, { error: 'wrong email or password' }))
  await expect(call('POST', '/auth/login', {})).rejects.toThrow('Wrong email or password.')
  expect(f).toHaveBeenCalledTimes(1)
  expect(hooks.signedOut).not.toHaveBeenCalled()
})

test('log events survive being split across chunks and characters', async () => {
  const bytes = new TextEncoder().encode('data: one\n\ndata: twö\n\ndata: \n\nevent: error\ndata: ended badly\n\n')
  const chunks = [bytes.slice(0, 4), bytes.slice(4, 20), bytes.slice(20)] // 20 falls inside the ö
  expect(bytes[19]).toBe(0xc3)
  vi.stubGlobal('fetch', async () => new Response(new ReadableStream({ start(c) { chunks.forEach((x) => c.enqueue(x)); c.close() } })))
  const lines: string[] = []
  // The error event is an error, not a line of the log.
  await expect(readLines('/logs', new AbortController().signal, (l) => lines.push(...l))).rejects.toThrow('Ended badly.')
  expect(lines).toEqual(['one', 'twö', ''])
})
