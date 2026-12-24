import { reached, waitsForUpdate } from './reach.ts'

export class ApiError extends Error {
  constructor(public status: number, message: string, public code = '') {
    super(message)
  }
}

/** The user closed the "confirm it is you" dialog. Not worth an error message. */
export class Cancelled extends Error {}

let team = ''
export const currentTeam = () => team
export function setTeam(id: string) {
  team = id
  localStorage.setItem('team', id)
}

// The app fills these in: how to ask for a re-auth, and what to do when the
// session is gone.
export const hooks = {
  reauth: async (): Promise<boolean> => false,
  signedOut: () => {},
}

let asking: Promise<boolean> | null = null
/** Requests that need a re-auth at the same time share one dialog. */
function askReauth() {
  asking ??= hooks.reauth().finally(() => { asking = null })
  return asking
}

type Options = { body?: unknown; signal?: AbortSignal }

export async function request(method: string, path: string, { body, signal }: Options = {}, tries = { auth: true, reauth: true }): Promise<Response> {
  const headers: Record<string, string> = {}
  if (team) headers['X-Hanrel-Team'] = team
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  let r: Response
  try {
    r = await fetch('/api' + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body), signal, credentials: 'same-origin' })
  } catch (e) {
    if (signal?.aborted) throw e
    reached(false)
    throw new ApiError(0, 'Cannot reach hanrel. Check your connection and try again.')
  }
  // A proxy in front answers these when hanrel itself does not.
  reached(![502, 503, 504].includes(r.status) || !!r.headers.get('Content-Type')?.includes('json'))
  if (r.ok) return r
  const err = await r.json().catch(() => ({})) as { error?: string; code?: string }
  // code "session" means there is no session, not a wrong password. A re-auth
  // may just have moved it to a new id: try once more.
  if (err.code === 'session') {
    if (tries.auth) return request(method, path, { body, signal }, { ...tries, auth: false })
    hooks.signedOut()
    throw new ApiError(401, 'You are signed out.', err.code)
  }
  // The first minute after an update. hanrel did nothing yet, so the same
  // request again is safe, and the page says what it waits for (Updating).
  if (err.code === 'updating') {
    waitsForUpdate(1)
    try { await pause(updateRetry.ms, signal) } finally { waitsForUpdate(-1) }
    return request(method, path, { body, signal }, tries)
  }
  if (err.code === 'reauth' && tries.reauth) {
    if (!await askReauth()) throw new Cancelled()
    return request(method, path, { body, signal }, { ...tries, reauth: false })
  }
  throw new ApiError(r.status, sentence(err.error ?? `hanrel answered ${r.status}`), err.code)
}

export const updateRetry = { ms: 2_000 }
const pause = (ms: number, signal?: AbortSignal) => new Promise<void>((done, fail) => {
  const t = setTimeout(done, ms)
  signal?.addEventListener('abort', () => { clearTimeout(t); fail(signal.reason) }, { once: true })
})

function sentence(s: string) {
  return s.charAt(0).toUpperCase() + s.slice(1) + (/[.!?]$/.test(s) ? '' : '.')
}

export async function call<T = void>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const r = await request(method, path, { body, signal })
  const text = await r.text() // empty with a 204, and with a 202 for work that goes on
  return (text ? JSON.parse(text) : undefined) as T
}

export const get = <T>(path: string) => ({ signal }: { signal: AbortSignal }) => call<T>('GET', path, undefined, signal)

/** Reads a server-sent event stream, handing over lines in batches. */
export async function readLines(path: string, signal: AbortSignal, onLines: (lines: string[]) => void, onOpen = () => {}) {
  const r = await request('GET', path, { signal })
  onOpen()
  const reader = r.body!.pipeThrough(new TextDecoderStream()).getReader()
  let rest = ''
  for (;;) {
    const { done, value } = await reader.read()
    if (done) return
    const events = (rest + value).split('\n\n')
    rest = events.pop() ?? ''
    const failed = events.findIndex((e) => e.startsWith('event: error'))
    const lines = failed < 0 ? events : events.slice(0, failed)
    if (lines.length) onLines(lines.map(eventText))
    if (failed >= 0) throw new ApiError(0, sentence(eventText(events[failed]!)))
  }
}

function eventText(event: string) {
  return event.split('\n').filter((l) => l.startsWith('data: ') || l === 'data:').map((l) => l.slice(6)).join('\n')
}

export const enc = encodeURIComponent
