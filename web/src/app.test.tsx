import { QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import axe from 'axe-core'
import { beforeEach, expect, test, vi } from 'vitest'
import { setTeam, updateRetry } from './api.ts'
import { App } from './app.tsx'
import { makeClient } from './queries.ts'
import type { Backup, Database, Deploy, ServiceConfig } from './types.ts'
import { useNow } from './ui.tsx'

const user = { id: 'u_1', email: 'olive@acme.dev', name: 'Olive', totp: false, githubLogin: '' }
const me = { user, teams: [{ id: 'default', name: 'Acme', role: 'owner' }] }
const config: ServiceConfig = { port: 3000, healthPath: '', command: [], cpuMillis: 0, memoryMB: 0, pids: 0, rootDir: '', dockerfile: '', drainSeconds: 0, diskPath: '', schedule: '', timeoutSeconds: 0, publishPath: '', previews: false, sleep: '', previewSeed: [], nextCacheRedis: '' }
const deploy = (id: string, o: Partial<Deploy>): Deploy => ({ id, projectId: 'p', serviceId: 's', ref: 'main', commit: `${id}aaaaaaaaaa`, status: 'superseded', error: '', createdAt: '2026-12-23T10:00:00Z', builtAt: '2026-12-23T10:00:12Z', finishedAt: '2026-12-23T10:00:14Z', previewId: '', url: 'https://web.acme.dev', canRollback: true, config, ...o })
const live = deploy('d1', { status: 'live', canRollback: false })
const service = { id: 's', name: 'web', type: 'web', host: 'web', primary: true, managedBy: '', leftBlueprint: '', config, url: 'https://web.acme.dev', live, latest: live }
const api = { id: 's2', name: 'api', type: 'worker', host: '', primary: false, managedBy: 'blueprint', leftBlueprint: '', config: { ...config, port: 0, command: ['node', 'worker.js'], memoryMB: 512 }, url: '', live: null, latest: null }
const project = { services: [service], id: 'p', name: 'web', repoUrl: 'https://github.com/acme/web', branch: 'main', port: 3000, privateEgress: false, githubRepoId: 1, githubRepo: 'acme/web', forkPreviewEnv: false, createdAt: '2026-12-23T10:00:00Z', url: 'https://web.acme.dev', live, latest: live }

type Route = unknown | ((body: unknown) => unknown)
let routes: Record<string, Route>
let sent: string[]

beforeEach(() => {
  sent = []
  routes = {
    'GET /auth/state': { setup: false, github: true }, 'GET /me': me, 'GET /overview': [project], 'GET /me/passkeys': [],
    'GET /box': { baseDomain: 'acme.dev', previewDomain: 'acme.dev', boxOwner: true, githubPoll: false, dns: false, github: { slug: 'h', installUrl: 'https://github.com/apps/h/installations/new' } },
    'GET /projects/web/domains': [], 'GET /projects/web/databases': [], 'GET /projects/web/backups': [], 'GET /backups': [], 'GET /projects/web/preview-servers': [], 'GET /projects/web/databases/main/restores': [], 'GET /projects/web/databases/main/volumes': [], 'GET /projects/web/services/web/links': [], 'GET /projects/web/services/api/links': [], 'GET /projects/web/services/web/service-links': [], 'GET /projects/web/services/api/service-links': [],
    'GET /network': { mode: 'internal', tls: true, dnsProvider: 'cloudflare', github: 'poll', version: 'v1.2.3' },
    'GET /projects/web/deploys': [live, deploy('d2', {}), deploy('d3', { status: 'failed', error: 'build failed', builtAt: null, canRollback: false }), deploy('d4', { status: 'live', previewId: 'pv', ref: 'redesign', canRollback: false })],
    'GET /projects/web/services/web/env': [{ key: 'API_KEY', environment: 'production' }], 'GET /members': [{ ...user, role: 'owner', joinedAt: '2026-12-23T10:00:00Z' }], 'GET /invites': [],
    'GET /projects/web/previews': [{ id: 'pv', branch: 'redesign', url: 'https://web-git-redesign.acme.dev', state: 'active', pr: 0, openPrs: [12], fork: false, approved: false, headSha: 'abc', lastPushAt: '2026-12-23T10:00:00Z' }],
    'GET /tokens': [{ id: 't_1', name: 'CI', projectId: '', actions: ['deploys:create'], userName: 'Olive', createdAt: null, expiresAt: '2027-03-01T00:00:00Z' }],
    'GET /alerts/webhooks': [{ id: 'wh_1', name: 'Ops', format: 'discord', host: 'discord.com', kinds: ['app', 'deploy'], previews: false, createdAt: '2026-12-23T10:00:00Z', sentAt: null, failedAt: '2026-12-23T10:00:00Z', error: 'it answered 404 Not Found: Unknown Webhook' }],
    'GET /audit': [{ id: 1, actor: 'u_1', actorName: 'Olive', action: 'auth:login', target: 'password', ip: '127.0.0.1', at: '2026-12-23T10:00:00Z' }],
    'GET /github/repos': [{ repo: 'acme/docs', defaultBranch: 'main', private: true, project: '' }], 'GET /deploys/d3': deploy('d3', { status: 'failed', error: 'build failed', builtAt: null }),
  }
  vi.stubGlobal('fetch', async (url: string, init: RequestInit = {}) => {
    const name = `${init.method ?? 'GET'} ${url.replace('/api', '').split('?')[0]}`
    if (init.method !== 'GET') sent.push(name)
    if (name.endsWith('/logs')) return new Response('data: Type error in cart.tsx\n\n')
    if (!(name in routes)) return Response.json({ error: `no route ${name}` }, { status: 404 })
    const r = routes[name]
    const out = typeof r === 'function' ? r(init.body ? JSON.parse(init.body as string) : undefined) : r
    return out instanceof Response ? out : Response.json(out)
  })
})

function open(path: string) {
  history.replaceState(null, '', path)
  return render(<QueryClientProvider client={makeClient()}><App /></QueryClientProvider>)
}

/** Color contrast needs a real layout; it was checked in a browser. */
async function accessible() {
  const r = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false } } })
  expect(r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.html).join(' ')}`)).toEqual([])
}

test.each([
  ['/', 'web'], ['/new', 'acme/docs'], ['/projects/web', 'build failed'], ['/projects/web/previews', 'redesign'], ['/projects/web/variables', 'API_KEY'],
  ['/projects/web/settings', 'Production branch'], ['/projects/web/domains', 'Add a domain'], ['/projects/web/databases', 'No databases yet'], ['/projects/web/new-database', 'Hand its address to'], ['/projects/web/deploys/d3', 'The build failed'], ['/settings', 'olive@acme.dev'], ['/settings/tokens', 'CI'], ['/settings/audit', 'Signed in'], ['/settings/alerts', 'it answered 404 Not Found'],
  ['/settings/box', 'New team'], ['/account', 'Authenticator app'], ['/login', 'Sign in to hanrel'], ['/nowhere', 'Nothing at this address'],
])('%s renders and passes axe', async (path, text) => {
  open(path)
  expect((await screen.findAllByText(text, { exact: false })).length).toBeGreaterThan(0)
  await accessible()
})

test('signed out, any page leads to sign in and back', async () => {
  let signedIn = false
  routes['GET /me'] = () => (signedIn ? me : Response.json({ error: 'not signed in' }, { status: 401 }))
  routes['POST /auth/login'] = (b: unknown) => {
    if ((b as { password: string }).password !== 'right password!') return Response.json({ error: 'wrong email or password' }, { status: 401 })
    signedIn = true
    return me
  }
  open('/projects/web')
  await screen.findByRole('heading', { name: 'Sign in to hanrel' })
  await userEvent.type(screen.getByLabelText('Email'), 'olive@acme.dev')
  await userEvent.type(screen.getByLabelText('Password'), 'nope')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  expect(await screen.findByText('Wrong email or password.')).toBeTruthy()
  await userEvent.clear(screen.getByLabelText('Password'))
  await userEvent.type(screen.getByLabelText('Password'), 'right password!')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await screen.findByRole('heading', { name: 'web' })
  expect(location.pathname).toBe('/projects/web')
})

test('a password account with TOTP gets the code step', async () => {
  routes['POST /auth/login'] = { totp: true }
  routes['POST /auth/login/totp'] = me
  open('/login')
  await userEvent.type(await screen.findByLabelText('Email'), 'olive@acme.dev')
  await userEvent.type(screen.getByLabelText('Password'), 'right password!')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await userEvent.type(await screen.findByLabelText('Code from your authenticator app'), '123 456')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await screen.findByRole('heading', { name: 'Projects' })
})

test('a first run leads to setup', async () => {
  routes['GET /me'] = () => Response.json({ error: 'not signed in' }, { status: 401 })
  routes['GET /auth/state'] = { setup: true, github: false }
  open('/')
  await screen.findByRole('heading', { name: 'Set up this box' })
  await accessible()
})

test('revealing a variable asks for the password first, then shows it', async () => {
  let fresh = false
  routes['POST /auth/reauth'] = (b: unknown) => { fresh = (b as { password: string }).password === 'right password!'; return new Response(null, { status: 204 }) }
  routes['POST /projects/web/services/web/env/API_KEY/reveal'] = () => (fresh ? { value: 's3cret' } : Response.json({ error: 'confirm it is you first', code: 'reauth' }, { status: 403 }))
  open('/projects/web/variables')
  await userEvent.click(await screen.findByRole('button', { name: 'Reveal API_KEY for Production' }))
  const dialog = await screen.findByRole('dialog', { name: 'Confirm it is you' })
  expect(screen.queryByText('s3cret')).toBeNull()
  await userEvent.type(within(dialog).getByLabelText('Password'), 'right password!')
  await userEvent.click(within(dialog).getByRole('button', { name: 'Confirm' }))
  await screen.findByText('s3cret')
})

test('one click rolls back', async () => {
  routes['POST /deploys/d2/rollback'] = deploy('d9', { status: 'starting' })
  open('/projects/web')
  await userEvent.click(await screen.findByRole('button', { name: /Roll back to d2/ }))
  await waitFor(() => expect(sent).toContain('POST /deploys/d2/rollback'))
  await screen.findByText(/Rolling web back to d2/)
})

test('cached pages show at once on the way back', async () => {
  open('/')
  await userEvent.click(await screen.findByRole('link', { name: 'web' }))
  await screen.findByRole('heading', { name: 'Deploys' })
  await userEvent.click(screen.getByRole('link', { name: 'Projects' }))
  expect(screen.getByRole('heading', { name: 'Projects' })).toBeTruthy() // no await: nothing loads
  expect(screen.queryByRole('status', { name: 'Loading' })).toBeNull()
})

test('the palette opens a project from the keyboard', async () => {
  open('/')
  await screen.findByRole('link', { name: 'web' })
  await userEvent.keyboard('{Control>}k{/Control}')
  await userEvent.type(await screen.findByRole('combobox'), 'web var{Enter}')
  await waitFor(() => expect(location.pathname).toBe('/projects/web/variables'))
})

test('a member sees no owner controls', async () => {
  routes['GET /me'] = { user, teams: [{ id: 'default', name: 'Acme', role: 'member' }] }
  open('/settings')
  await screen.findByText('olive@acme.dev', { selector: 'p.muted' })
  expect(screen.queryByRole('button', { name: 'Invite Someone' })).toBeNull()
  expect(screen.queryByRole('link', { name: 'Audit log' })).toBeNull()
})

// GitHub's code is only ever used by the browser that asked for it. A crafted
// link must not connect the box to someone else's App.
test.each([
  ['no state at all', '?code=evil0', null], ['a state nobody asked for', '?code=evil1&state=x', null], ['the wrong state', '?code=evil2&state=x', 'mine'], ['an empty state', '?code=evil3&state=', ''],
])('connecting GitHub refuses %s', async (_, query, stored) => {
  if (stored !== null) sessionStorage.setItem('github-app', stored)
  open(`/settings/github${query}`)
  await screen.findByText(/does not belong to this browser/)
  expect(sent).toEqual([])
})

test('connecting GitHub finishes with the state it started with', async () => {
  routes['POST /github/app'] = { installUrl: 'https://github.com/apps/h/installations/new' }
  sessionStorage.setItem('github-app', 'mine')
  open('/settings/github?code=good&state=mine')
  await waitFor(() => expect(sent).toEqual(['POST /github/app']))
  await screen.findByText(/GitHub is connected/)
})

test('an invite works for a new person, and for one who signs in first', async () => {
  let signedIn = false
  routes['GET /me'] = () => (signedIn ? me : Response.json({ error: 'not signed in' }, { status: 401 }))
  routes['POST /auth/invite'] = { team: 'Design', email: 'olive@acme.dev', role: 'member' }
  routes['POST /auth/login'] = () => { signedIn = true; return me }
  const bodies: unknown[] = []
  routes['POST /auth/invite/accept'] = (b: unknown) => { bodies.push(b); return me }
  open('/invite#tok')
  await screen.findByLabelText('Your name')
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'I already have an account here' }))
  await userEvent.type(await screen.findByLabelText('Email'), 'olive@acme.dev')
  await userEvent.type(screen.getByLabelText('Password'), 'right password!')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await screen.findByRole('heading', { name: 'Join Design' })
  await waitFor(() => expect(screen.queryByLabelText('Your name')).toBeNull())
  await userEvent.click(screen.getByRole('button', { name: 'Join Design' }))
  await screen.findByRole('heading', { name: 'Projects' })
  expect(bodies).toEqual([{ token: 'tok', name: '', password: '' }])
  expect(sessionStorage.getItem('invite')).toBeNull()
})

test('a project with several services shows each, and keeps their variables apart', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  routes['GET /projects/web/services/api/env'] = [{ key: 'ONLY_API', environment: 'production' }]
  routes['POST /projects/web/services/api/deploys'] = deploy('d9', { status: 'building', serviceId: 's2' })
  routes['GET /deploys/d9'] = deploy('d9', { status: 'building', serviceId: 's2' })
  open('/projects/web')
  await screen.findByRole('heading', { name: 'Services' })
  expect(screen.getByText('No address')).toBeTruthy()
  await accessible()
  await userEvent.click(screen.getByRole('link', { name: 'Variables' }))
  await screen.findByText('API_KEY')
  await userEvent.selectOptions(screen.getByLabelText('Service'), 'api')
  await screen.findByText('ONLY_API')
  expect(screen.queryByText('API_KEY')).toBeNull()
  await accessible()
  await userEvent.click(screen.getByRole('link', { name: 'Overview' }))
  await userEvent.click(await screen.findByRole('button', { name: 'Deploy api' }))
  await waitFor(() => expect(sent).toContain('POST /projects/web/services/api/deploys'))
})

test('when a deploy goes live, the project overview refreshes with it', async () => {
  let status = 'building'
  let overviews = 0
  routes['GET /overview'] = () => { overviews++; return [project] }
  routes['GET /deploys/d7'] = () => deploy('d7', { status: status as Deploy['status'], builtAt: null, finishedAt: null })
  open('/projects/web/deploys/d7')
  await screen.findByText('Building the image')
  const before = overviews
  status = 'live'
  await screen.findByText('Live: traffic goes here', {}, { timeout: 3000 })
  await waitFor(() => expect(overviews).toBe(before + 1), { timeout: 500 })
})

// ---- review of #20 ----

const fork = { id: 'pv9', branch: 'fix-cart', url: 'https://web-git-pr-7.acme.dev', state: 'active', pr: 7, openPrs: [], fork: true, approved: false, headSha: 'a'.repeat(40), lastPushAt: '2026-12-23T10:00:00Z' }

test('approving a fork builds the commit that was shown, whatever is pushed meanwhile', async () => {
  let head = 'a'.repeat(40)
  const approved: unknown[] = []
  routes['GET /projects/web/previews'] = [fork]
  routes['GET /projects/web/previews/7'] = () => ({ pr: 7, sha: head, headRepo: 'sam/web', branch: 'fix-cart', user: 'sam', title: 'Fix cart', state: 'open' })
  routes['POST /projects/web/previews/7/approve'] = (b: unknown) => {
    approved.push((b as { sha: string }).sha)
    return (b as { sha: string }).sha === head ? {} : Response.json({ error: "sha: not the pull request's current head commit; a newer push needs its own review and approval" }, { status: 409 })
  }
  open('/projects/web/previews')
  await userEvent.click(await screen.findByRole('button', { name: 'Review and Approve' }))
  await screen.findByRole('button', { name: 'Build aaaaaaa' })
  expect(screen.getByRole('link', { name: /the changes up to this commit/ }).getAttribute('href')).toContain(`/pull/7/files/${'a'.repeat(40)}`)
  head = 'b'.repeat(40)
  await act(async () => { window.dispatchEvent(new Event('visibilitychange')); window.dispatchEvent(new Event('focus')); window.dispatchEvent(new Event('online')); await new Promise((r) => setTimeout(r, 50)) })
  expect(screen.queryByText('bbbbbbb')).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: 'Build aaaaaaa' }))
  await screen.findByText(/a newer push needs its own review/)
  await userEvent.click(screen.getByRole('button', { name: 'Show the Newest Commit' }))
  await userEvent.click(await screen.findByRole('button', { name: 'Build bbbbbbb' }))
  await waitFor(() => expect(approved).toEqual(['a'.repeat(40), 'b'.repeat(40)]))
})

async function pasteEnv(text: string) {
  open('/projects/web/variables')
  await userEvent.click(await screen.findByRole('button', { name: 'Add Variable' }))
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: text } })
}

test('a pasted .env keeps a key that spans lines, and refuses one without quotes', async () => {
  const put: unknown[] = []
  routes['PUT /projects/web/services/web/env/KEY'] = (b: unknown) => { put.push(b); return new Response(null, { status: 204 }) }
  const secret = [['-----BEGIN', 'KEY-----'].join(' '), 'bm90IGEga2V5=', ['-----END', 'KEY-----'].join(' ')].join('\n')
  await pasteEnv(`KEY=${secret}`)
  await screen.findByText(/Lines 1, 3 cannot be read as NAME=value, so nothing will be saved/)
  expect(screen.getByRole('button', { name: 'Save' })).toHaveProperty('disabled', true)
  expect(screen.queryByText(/found/)).toBeNull() // and no line of the key is shown as a name
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: `KEY="${secret}"` } })
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await screen.findByText('Saved 1 variable.')
  expect(put).toEqual([{ value: secret }])
})

test('a paste that fails halfway says how far it got', async () => {
  routes['PUT /projects/web/services/web/env/A'] = () => new Response(null, { status: 204 })
  routes['PUT /projects/web/services/web/env/B'] = () => Response.json({ error: 'internal error' }, { status: 500 })
  await pasteEnv('A=1\nB=2')
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await screen.findByText(/Saved 1 of 2, then B for Production failed/)
  expect(screen.queryByText('Saved 2 variables.')).toBeNull()
})

test('only a click that starts and ends on the backdrop closes a dialog, and never one with a secret', async () => {
  routes['POST /tokens'] = { token: 'one-time-token' }
  open('/settings/tokens')
  await userEvent.click(await screen.findByRole('button', { name: 'Create Token' }))
  const dialog = await screen.findByRole('dialog', { name: 'Create an API token' })
  const name = within(dialog).getByRole('textbox', { name: 'Name' })
  fireEvent.pointerDown(name) // a selection dragged out of the dialog
  fireEvent.click(dialog)
  expect(dialog).toHaveProperty('open', true)
  fireEvent.pointerDown(dialog)
  fireEvent.click(dialog)
  await waitFor(() => expect(dialog).toHaveProperty('open', false))

  await userEvent.click(screen.getByRole('button', { name: 'Create Token' }))
  await userEvent.type(within(dialog).getByRole('textbox', { name: 'Name' }), 'CI 2')
  await userEvent.click(within(dialog).getByRole('button', { name: 'Create Token' }))
  await screen.findByText('one-time-token')
  fireEvent.pointerDown(dialog)
  fireEvent.click(dialog)
  expect(fireEvent(dialog, new Event('cancel', { cancelable: true }))).toBe(false) // Escape
  expect(screen.getByText('one-time-token')).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: 'Done' }))
  await waitFor(() => expect(screen.queryByText('one-time-token')).toBeNull())
})

test('with hanrel down nothing claims to be live, and it recovers by itself', async () => {
  const answer = globalThis.fetch
  open('/')
  await screen.findByText('Live')
  vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch') })
  await act(async () => { window.dispatchEvent(new Event('visibilitychange')); await new Promise((r) => setTimeout(r, 0)) })
  await userEvent.click(screen.getByRole('link', { name: 'web' })) // any request finds out
  await screen.findByText(/hanrel is not answering/)
  expect(screen.queryByText('Live')).toBeNull()
  expect(screen.getAllByText('Was live').length).toBeGreaterThan(0)
  await accessible()
  vi.stubGlobal('fetch', answer)
  await waitFor(() => expect(screen.queryByText(/hanrel is not answering/)).toBeNull(), { timeout: 7000 })
  expect(screen.getAllByText('Live').length).toBeGreaterThan(0)
}, 12_000)

test('a session that ends during a re-auth does not break the next one', async () => {
  const gone = () => Response.json({ error: 'not signed in', code: 'session' }, { status: 401 })
  let signedIn = true
  let fresh = false
  routes['GET /me'] = () => (signedIn ? me : gone())
  routes['POST /auth/login'] = () => { signedIn = true; return me }
  routes['POST /auth/reauth'] = () => { if (!signedIn) return gone(); fresh = true; return new Response(null, { status: 204 }) }
  routes['POST /projects/web/services/web/env/API_KEY/reveal'] = () => (fresh ? { value: 's3cret' } : Response.json({ error: 'confirm it is you first', code: 'reauth' }, { status: 403 }))
  open('/projects/web/variables')
  const reveal = () => screen.findByRole('button', { name: 'Reveal API_KEY for Production' })
  const confirm = async () => {
    const dialog = await screen.findByRole('dialog', { name: 'Confirm it is you' })
    await userEvent.type(within(dialog).getByLabelText('Password'), 'right password!')
    await userEvent.click(within(dialog).getByRole('button', { name: 'Confirm' }))
  }
  await userEvent.click(await reveal())
  signedIn = false
  await confirm()
  await screen.findByRole('heading', { name: 'Sign in to hanrel' })
  expect(new URLSearchParams(location.search).get('next')).toBe('/projects/web/variables')
  await userEvent.type(screen.getByLabelText('Email'), 'olive@acme.dev')
  await userEvent.type(screen.getByLabelText('Password'), 'right password!')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await userEvent.click(await reveal())
  await confirm()
  await screen.findByText('s3cret')
})

test('a dropped log stream reconnects and does not repeat itself', async () => {
  const running = deploy('d8', { status: 'live' })
  routes['GET /deploys/d8'] = running
  const base = globalThis.fetch
  let streams = 0
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (!url.includes('/logs')) return base(url, init)
    streams++
    const text = streams === 1 ? 'data: started\n\n' : 'data: started\n\ndata: second line\n\n'
    if (streams === 2) throw new TypeError('network down') // the first retry fails too
    return new Response(new ReadableStream({
      start(c) { c.enqueue(new TextEncoder().encode(text)); if (streams === 1) setTimeout(() => c.error(new TypeError('dropped')), 100) },
    }))
  })
  open('/projects/web/deploys/d8')
  await screen.findByText('started')
  await screen.findByText('Reconnecting…')
  expect(screen.getByText('started')).toBeTruthy() // what was there stays readable
  await screen.findByText('second line', {}, { timeout: 5000 })
  expect(screen.getAllByText('started')).toHaveLength(1)
  expect(screen.getByText('Streaming')).toBeTruthy()
}, 10_000)

test('a deploy page does not claim to be live either while hanrel is down', async () => {
  routes['GET /deploys/d1'] = live
  const answer = globalThis.fetch
  open('/projects/web/deploys/d1')
  await screen.findByText('Live: traffic goes here')
  vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch') })
  await userEvent.click(screen.getByRole('button', { name: 'Build' })) // a request that fails
  await screen.findByText('Was live when hanrel last answered')
  expect(document.querySelector('main')!.textContent).not.toMatch(/\bLive\b/)
  vi.stubGlobal('fetch', answer)
  await screen.findByText('Live: traffic goes here', {}, { timeout: 7000 })
}, 12_000)

test('a malformed link shows a page, not a blank one', async () => {
  vi.spyOn(console, 'error').mockImplementation(() => {})
  open('/projects/%E0%A4%A')
  await screen.findByText(/No such project|This page broke/)
})

test('the title follows the tab back to the overview', async () => {
  open('/projects/web/settings')
  await waitFor(() => expect(document.title).toBe('Settings · web · hanrel'))
  await userEvent.click(screen.getByRole('link', { name: 'Overview' }))
  await waitFor(() => expect(document.title).toBe('web · hanrel'))
})

test('rolling back from a deploy page goes to the new deploy', async () => {
  routes['GET /deploys/d2'] = deploy('d2', {})
  routes['POST /deploys/d2/rollback'] = deploy('d9', { status: 'starting', builtAt: null, finishedAt: null })
  routes['GET /deploys/d9'] = deploy('d9', { status: 'starting', builtAt: null, finishedAt: null })
  open('/projects/web/deploys/d2')
  await userEvent.click(await screen.findByRole('button', { name: /Roll back to/ }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web/deploys/d9'))
  await screen.findByText(/Starting it and waiting/)
})

test('a preview keeps its link while an older deploy still serves', async () => {
  routes['GET /projects/web/deploys'] = [deploy('n1', { previewId: 'pv', status: 'failed' }), deploy('n2', { previewId: 'pv', status: 'live' })]
  routes['GET /projects/web/previews'] = [{ ...(routes['GET /projects/web/previews'] as object[])[0], id: 'pv' }, { ...fork, approved: true }]
  open('/projects/web/previews')
  expect((await screen.findByRole('link', { name: /web-git-redesign/ })).getAttribute('href')).toBe('https://web-git-redesign.acme.dev')
  expect(screen.queryByText(/Waiting for someone to approve/)).toBeNull() // approved, but too old for the list
})

test('the shared clock renders once per tick, however slow a render is', async () => {
  let renders = 0
  function Slow() {
    useNow(true)
    renders++
    const until = Date.now() + 3 // time passes while it renders
    while (Date.now() < until);
    return null
  }
  render(<><Slow /><Slow /></>)
  await act(async () => { await new Promise((r) => setTimeout(r, 450)) })
  expect(renders).toBeLessThanOrEqual(10) // two of them: at first, on subscribing, and for each of two or three ticks
})

test('a value hanrel.yaml sets can be revealed but not changed here', async () => {
  routes['GET /projects/web/services/web/env'] = [{ key: 'LEVEL', environment: 'production', managedBy: 'blueprint' }, { key: 'LEVEL', environment: 'preview' }]
  open('/projects/web/variables')
  await screen.findByText('Set in hanrel.yaml')
  screen.getByRole('button', { name: 'Reveal LEVEL for Production' })
  expect(screen.queryByRole('button', { name: 'Change LEVEL for Production' })).toBeNull()
  expect(screen.queryByRole('button', { name: 'Remove LEVEL for Production' })).toBeNull()
  screen.getByRole('button', { name: 'Remove LEVEL for Preview' })
  await accessible()
})

test('a live preview deploy without an address links nowhere', async () => {
  routes['GET /projects/web/deploys'] = [deploy('d8', { status: 'live', previewId: 'pv1', url: '' })]
  routes['GET /deploys/d8'] = deploy('d8', { status: 'live', previewId: 'pv1', url: '' })
  open('/projects/web/deploys/d8')
  await screen.findByRole('link', { name: 'All deploys of web' })
  expect(screen.queryByRole('link', { name: /Visit/ })).toBeNull()
})

// ---- services ----

test('Deploy releases the whole project, and says what hanrel.yaml let go of', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  routes['POST /projects/web/releases'] = { deploys: [deploy('n1', { status: 'building' }), deploy('n2', { status: 'failed' })], left: ['old-job'] }
  open('/projects/web')
  await userEvent.click(await screen.findByRole('button', { name: 'Deploy main' }))
  await screen.findByText(/to all 2 services/)
  await accessible()
  expect(sent).toEqual([]) // nothing starts before the answer
  await userEvent.click(screen.getByRole('button', { name: 'Deploy 2 Services' }))
  await screen.findByText(/Deploying 1 service, 1 could not start\. hanrel\.yaml no longer has old-job/)
  expect(location.pathname).toBe('/projects/web') // several deploys: the list shows them all
})

test('a release of one service goes to its deploy', async () => {
  routes['POST /projects/web/releases'] = { deploys: [deploy('n1', { status: 'building', builtAt: null, finishedAt: null })], left: [] }
  routes['GET /deploys/n1'] = deploy('n1', { status: 'building', builtAt: null, finishedAt: null })
  open('/projects/web')
  await userEvent.click(await screen.findByRole('button', { name: 'Deploy main' }))
  await userEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Deploy' }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web/deploys/n1'))
})

test.each([
  ['Web service', { port: 0, healthPath: '', command: [], rootDir: '', dockerfile: '', cpuMillis: 0, memoryMB: 0, diskPath: '', drainSeconds: 0, sleep: '', previewSeed: [], nextCacheRedis: '' }],
  ['Worker', { command: [], rootDir: '', dockerfile: '', cpuMillis: 0, memoryMB: 0, diskPath: '', drainSeconds: 0, previewSeed: [] }],
  ['Cron job', { schedule: '0 6 * * *', command: [], rootDir: '', dockerfile: '', cpuMillis: 0, memoryMB: 0, diskPath: '', timeoutSeconds: 0, previews: false }],
  ['Static site', { rootDir: '', publishPath: '', cpuMillis: 0, memoryMB: 0, drainSeconds: 0, sleep: '' }],
])('a new %s is sent only the settings it takes', async (kind, want) => {
  const bodies: { name: string; type: string; config: object }[] = []
  routes['POST /projects/web/services'] = (b: unknown) => { bodies.push(b as never); return service }
  open('/projects/web/new-service')
  await userEvent.click(await screen.findByRole('radio', { name: new RegExp(`^${kind}`) }))
  await userEvent.type(screen.getByLabelText('Name'), 'extra')
  if (kind === 'Cron job') await userEvent.click(screen.getByRole('button', { name: 'Every day at 06:00 UTC' }))
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Create Service' }))
  await waitFor(() => expect(bodies).toHaveLength(1))
  expect(bodies[0]!.config).toEqual(want)
})

test('editing sends only what changed, and leaves what someone else changed alone', async () => {
  let now = { ...service, config: { ...config, command: ['node', 'server.js'] } }
  const patches: unknown[] = []
  routes['GET /overview'] = () => [{ ...project, services: [now] }]
  routes['PATCH /projects/web/services/web'] = (b: unknown) => { patches.push(b); now = { ...now, config: { ...now.config, ...(b as object) } }; return now }
  open('/projects/web/services/web')
  const command = await screen.findByLabelText('Command')
  expect(command).toHaveProperty('value', 'node server.js')
  expect(screen.getByRole('button', { name: 'Save Settings' })).toHaveProperty('disabled', true)
  now = { ...now, config: { ...now.config, memoryMB: 2048 } } // a colleague, in another window
  await userEvent.type(command, " --name 'two words'")
  await userEvent.click(screen.getByRole('button', { name: 'Custom' }))
  await userEvent.type(screen.getByLabelText('CPU'), '0.333')
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  await screen.findByText('Saved. It applies at the next deploy.')
  expect(patches).toEqual([{ command: ['node', 'server.js', '--name', 'two words'], cpuMillis: 333 }])
  await screen.findByText(/What is running still has its old settings/)
  expect(screen.getByLabelText('Memory')).toHaveProperty('value', '2048')
  await accessible()
})

test('a command that expects a shell is pointed out, and an open quote cannot be saved', async () => {
  open('/projects/web/services/web')
  const command = await screen.findByLabelText('Command')
  fireEvent.change(command, { target: { value: 'npm run migrate && npm start' } })
  await screen.findByText(/There is no shell/)
  fireEvent.change(command, { target: { value: "sh -c 'oops" } })
  await screen.findByText('A quote is not closed.')
  expect(screen.getByRole('button', { name: 'Save Settings' })).toHaveProperty('disabled', true)
})

test('a service from hanrel.yaml is shown but not editable', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  open('/projects/web/services/api')
  await screen.findByText(/These come from/)
  expect(screen.getByText('node worker.js')).toBeTruthy()
  expect(screen.getByText('512 MB')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Save Settings' })).toBeNull()
  expect(screen.queryByRole('button', { name: /Delete/ })).toBeNull()
  await accessible()
})

test('deleting a service with a disk says so, even when only hanrel knows of the disk', async () => {
  const own = { ...api, managedBy: '' }
  routes['GET /overview'] = [{ ...project, services: [service, own] }]
  const asked: string[] = []
  const base = globalThis.fetch
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (init.method !== 'DELETE') return base(url, init)
    asked.push(url)
    return url.includes('deleteDisk=true') ? new Response(null, { status: 204 }) : Response.json({ error: "the service has a disk, and deleting it deletes the disk's data; repeat with deleteDisk=true" }, { status: 409 })
  })
  open('/projects/web/services/api')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete api' }))
  const confirm = screen.getByRole('button', { name: 'Delete Service' })
  expect(confirm).toHaveProperty('disabled', true)
  await userEvent.type(screen.getByLabelText('Type api to confirm'), 'api')
  await userEvent.click(confirm)
  await screen.findByText(/Everything on that disk is deleted for good/)
  expect(asked).toHaveLength(1) // it asks again instead of going on by itself
  await userEvent.click(screen.getByRole('button', { name: 'Delete Service and Disk' }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web'))
  expect(asked[1]).toContain('deleteDisk=true')
})

test.each([
  ['Port', "Config: invalid input: port: must be 1 to 65535", 'Must be 1 to 65535.', false],
  ['Health check path', 'config: invalid input: healthPath: must be an absolute path of [A-Za-z0-9._~/-], without a query', 'Must be an absolute path of [A-Za-z0-9._~/-], without a query.', false],
  ['Directory', 'config: rootDir: invalid input: path: must be a relative path inside the repo, of [A-Za-z0-9._@/-]', 'Must be a relative path inside the repo, of [A-Za-z0-9._@/-].', true],
  ['Disk', 'config: diskPath: invalid input: mount path: must not be under /proc', 'Must not be under /proc.', true],
])('a refused %s is explained at its field, which gets the focus', async (label, error, words, folded) => {
  routes['PATCH /projects/web/services/web'] = () => Response.json({ error }, { status: 400 })
  open('/projects/web/services/web')
  await userEvent.type(await screen.findByLabelText('Command'), 'x')
  const field = screen.getByRole('textbox', { name: 'Command' }).closest('form')!.querySelector<HTMLInputElement>(`#${CSS.escape((screen.getByText(label, { selector: 'label' }) as HTMLLabelElement).htmlFor)}`)!
  expect(!!field.closest('details:not([open])')).toBe(folded)
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  await screen.findByText(words)
  expect(field.getAttribute('aria-invalid')).toBe('true')
  expect(document.activeElement).toBe(field)
  expect(field.closest('details:not([open])')).toBeNull()
  expect(screen.queryByText(/invalid input/i)).toBeNull()
  await accessible()
  fireEvent.change(field, { target: { value: '7' } }) // working on it clears it
  await waitFor(() => expect(screen.queryByText(words)).toBeNull())
})

test('a name that is taken is explained at the name; an error about no field stays below', async () => {
  let error = 'name: the project already has a service with this name'
  routes['POST /projects/web/services'] = () => Response.json({ error }, { status: 409 })
  open('/projects/web/new-service')
  const name = await screen.findByRole('textbox', { name: 'Name' })
  await userEvent.type(name, 'api')
  await userEvent.click(screen.getByRole('button', { name: 'Create Service' }))
  await screen.findByText('The project already has a service with this name.')
  expect(document.activeElement).toBe(name)
  error = 'the disk is full'
  await userEvent.type(name, '2')
  await userEvent.click(screen.getByRole('button', { name: 'Create Service' }))
  expect((await screen.findByText('The disk is full.')).closest('[role=alert]')).toBeTruthy()
})

test('a new or saved service shows at once, however slow the overview is', async () => {
  const slow = () => new Promise<never>(() => {})
  routes['POST /projects/web/services'] = { ...api, id: 's_new', name: 'fresh', type: 'web', host: 'web-fresh', managedBy: '', live: undefined, latest: undefined, config }
  open('/projects/web/new-service')
  await userEvent.type(await screen.findByRole('textbox', { name: 'Name' }), 'fresh')
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => (url.includes('/overview') ? slow() : base(url, init)))
  await userEvent.click(screen.getByRole('button', { name: 'Create Service' }))
  await screen.findByRole('heading', { name: 'fresh' })
  expect(screen.queryByText('No such service')).toBeNull()
  routes['PATCH /projects/web/services/fresh'] = { id: 's_new', name: 'fresh', type: 'web', config: { ...config, port: 4100 } }
  const port = screen.getByLabelText('Port')
  fireEvent.change(port, { target: { value: '4100' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  await screen.findByText('Saved. It applies at the next deploy.')
  expect(port).toHaveProperty('value', '4100')
  expect(screen.getByRole('button', { name: 'Save Settings' })).toHaveProperty('disabled', true)
})

test('a section stays open while its field is emptied, and opens for a wrong value', async () => {
  open('/projects/web/services/web')
  await userEvent.click(await screen.findByText('Advanced'))
  const drain = screen.getByLabelText('Time to finish')
  await userEvent.type(drain, '5')
  await userEvent.clear(drain)
  expect(drain.closest('details')!.open).toBe(true)
  await userEvent.type(drain, '9999')
  await userEvent.click(screen.getByText('Advanced'))
  expect(drain.closest('details')!.open).toBe(false)
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  expect(drain.closest('details')!.open).toBe(true)
  expect(sent).toEqual([])
})

test('the primary service has no delete button', async () => {
  open('/projects/web/services/web')
  await screen.findByRole('heading', { name: 'Settings' })
  expect(screen.queryByRole('button', { name: /Delete/ })).toBeNull()
})

test('a cron deploy does not talk about traffic', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, { ...api, type: 'cron' }] }]
  routes['GET /deploys/c1'] = deploy('c1', { status: 'live', serviceId: 's2', url: '' })
  open('/projects/web/deploys/c1')
  await screen.findByText('Live: the next run uses this')
  expect(screen.queryByRole('button', { name: 'Runtime' })).toBeNull()
  expect(screen.queryByText(/traffic/i)).toBeNull()
})

test('a cron service shows its runs, when it runs next, and starts one by hand', async () => {
  const digest = { ...api, id: 's_c', name: 'digest', type: 'cron', live: deploy('d9', { serviceId: 's_c' }), nextRun: new Date(Date.now() + 3 * 3600_000 + 60_000).toISOString() }
  const run = { id: 'r_1', projectId: project.id, serviceId: 's_c', deployId: 'd9', previewId: '', trigger: 'schedule', status: 'failed', exitCode: 3, error: 'exit code 3', startedAt: '2026-12-23T06:00:00Z', finishedAt: '2026-12-23T06:01:05Z' }
  routes['GET /overview'] = [{ ...project, services: [service, digest] }]
  routes['GET /projects/web/services/digest/runs'] = [run]
  routes['POST /projects/web/services/digest/runs'] = { ...run, id: 'r_2', trigger: 'manual', status: 'running', exitCode: null, finishedAt: null }
  routes['GET /runs/r_2'] = { ...run, id: 'r_2', trigger: 'manual', status: 'succeeded', exitCode: 0 }
  open('/projects/web/services/digest')
  expect(await screen.findByText(/It exited with code 3/)).toBeTruthy()
  expect(screen.getByText('1m 5s')).toBeTruthy()
  expect(screen.getByText(/^Next run/).textContent).toContain('in 3')
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Run Now' }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web/runs/r_2'))
  expect(await screen.findByText(/Started by hand/)).toBeTruthy()
  expect(await screen.findByRole('log', { name: 'Run log' })).toBeTruthy()
  await accessible()
})

test('a cron service that runs now, or never deployed, cannot be started', async () => {
  const digest = { ...api, id: 's_c', name: 'digest', type: 'cron', live: null, latest: null }
  routes['GET /overview'] = [{ ...project, services: [service, digest] }]
  routes['GET /projects/web/services/digest/runs'] = []
  open('/projects/web/services/digest')
  expect(await screen.findByText('Deploy it first.')).toBeTruthy()
  expect((screen.getByRole('button', { name: 'Run Now' }) as HTMLButtonElement).disabled).toBe(true)
})

test('box settings show the version, the update command and the network mode, and offer no update button', async () => {
  open('/settings/box')
  expect(await screen.findByText('v1.2.3')).toBeTruthy()
  expect(screen.getByText('sudo hanrel update')).toBeTruthy()
  expect(screen.getByText('Internal')).toBeTruthy()
  expect(screen.getByText('Polling')).toBeTruthy()
  expect(screen.queryByRole('button', { name: /update/i })).toBeNull()
})

// ---- custom domains ----

const shop = { host: 'www.shop.org', challenge: 'http-01', status: 'pending', record: { type: 'TXT', name: '_hanrel.www.shop.org', value: 'hanrel-verify=abc' }, verifiedAt: null, createdAt: '2026-12-23T10:00:00Z' }
const publicBox = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook' }

test('a domain is looked up only once its owner says the record is there, and then verified by itself', async () => {
  routes['GET /network'] = publicBox
  let looks = 0
  let verified = false
  routes['GET /projects/web/domains'] = () => [verified ? { ...shop, status: 'verified' } : shop]
  routes['GET /projects/web/domains/www.shop.org/status'] = () => { looks++; return verified ? { address: 'missing', addresses: ['203.0.113.7', '2001:db8::7'], certificate: 'waiting' } : { record: 'found', addresses: [] } }
  routes['POST /projects/web/domains/www.shop.org/verify'] = () => { verified = true; return { ...shop, status: 'verified' } }
  open('/projects/web/domains')
  await screen.findByText('hanrel-verify=abc')
  expect(screen.getByRole('button', { name: 'Copy value' })).toBeTruthy()
  expect([looks, sent.length]).toEqual([0, 0])
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'I Added the Record' }))
  await screen.findByText('Verified, not pointing here yet')
  expect(sent).toEqual(['POST /projects/web/domains/www.shop.org/verify'])
  expect(screen.getByText('CNAME')).toBeTruthy()
  expect(screen.getByText('AAAA')).toBeTruthy()
  await accessible()
})

test('a record that is not there yet is no error, and nothing is verified', async () => {
  routes['GET /projects/web/domains'] = [shop]
  routes['GET /projects/web/domains/www.shop.org/status'] = { record: 'missing', addresses: [] }
  open('/projects/web/domains')
  await userEvent.click(await screen.findByRole('button', { name: 'I Added the Record' }))
  await screen.findByText(/Not there yet/)
  expect(sent).toEqual([])
})

test('a domain another project holds stops with the reason, and can be tried again', async () => {
  routes['GET /projects/web/domains'] = [shop]
  routes['GET /projects/web/domains/www.shop.org/status'] = { record: 'found', addresses: [] }
  routes['POST /projects/web/domains/www.shop.org/verify'] = () => Response.json({ error: 'the domain is in use by another project' }, { status: 409 })
  open('/projects/web/domains')
  await userEvent.click(await screen.findByRole('button', { name: 'I Added the Record' }))
  await screen.findByText('The domain is in use by another project.')
  await screen.findByRole('button', { name: 'Try Again' })
  expect(sent).toHaveLength(1)
})

test.each([
  [{ address: 'here', certificate: 'active', expiresAt: '2027-03-22T10:00:00Z' }, 'Live', /renews it by itself/],
  [{ address: 'elsewhere', certificate: 'active', expiresAt: '2027-03-22T10:00:00Z' }, 'Live', /That is fine if a proxy/],
  [{ address: 'elsewhere', certificate: 'waiting' }, 'Verified, points elsewhere', /once the domain points here/],
  [{ address: 'here', certificate: 'failed', failure: 'caa' }, 'No certificate', /letsencrypt\.org/],
  [{ address: 'here', certificate: 'active', failure: 'connection', expiresAt: '2027-03-22T10:00:00Z' }, 'Live', /The last renewal failed/],
  [{ address: 'here', certificate: 'off' }, 'Live', /plain HTTP/],
])('a verified domain with %o says what to do', async (status, word, words) => {
  routes['GET /network'] = publicBox
  routes['GET /projects/web/domains'] = [{ ...shop, status: 'verified' }]
  routes['GET /projects/web/domains/www.shop.org/status'] = { addresses: ['203.0.113.7'], ...status }
  open('/projects/web/domains')
  await screen.findByText(word)
  await waitFor(() => expect(document.querySelector('.domain')!.textContent).toMatch(words))
  await accessible()
})

test.each([
  ['https://web.acme.dev', 'https://www.shop.org'], ['http://web.acme.dev', 'http://www.shop.org'], ['http://web.acme.dev:8080', 'http://www.shop.org:8080'],
])('on a box that serves %s a domain links to %s', async (url, link) => {
  routes['GET /network'] = { ...publicBox, tls: url.startsWith('https') }
  routes['GET /overview'] = [{ ...project, url }]
  routes['GET /projects/web/domains'] = [{ ...shop, status: 'verified' }]
  routes['GET /projects/web/domains/www.shop.org/status'] = { address: 'here', addresses: [], certificate: url.startsWith('https') ? 'waiting' : 'off' }
  open('/projects/web/domains')
  expect((await screen.findByRole('link', { name: /www\.shop\.org/ })).getAttribute('href')).toBe(link)
})

test.each([
  ['public without DNS', publicBox, false, false], ['public with DNS', { ...publicBox, dnsProvider: 'cloudflare' }, true, false],
  ['internal', { ...publicBox, mode: 'internal', dnsProvider: 'cloudflare' }, false, true],
])('adding a domain on a %s box', async (_, box, choice, note) => {
  const bodies: unknown[] = []
  routes['GET /network'] = box
  routes['POST /projects/web/domains'] = (b: unknown) => { bodies.push(b); return shop }
  open('/projects/web/domains')
  await userEvent.type(await screen.findByLabelText('Domain'), 'https://WWW.Shop.org/cart?x=1')
  if (choice) await userEvent.click(await screen.findByRole('radio', { name: /^Through DNS/ }))
  if (note) await screen.findByText(/This box is internal/)
  await userEvent.click(screen.getByRole('button', { name: 'Add Domain' }))
  await waitFor(() => expect(bodies).toEqual([{ host: 'www.shop.org', ...(choice ? { challenge: 'dns-01' } : {}) }]))
})

test('an internal box without a DNS token says so instead of offering a form that cannot work', async () => {
  routes['GET /network'] = { ...publicBox, mode: 'internal' }
  open('/projects/web/domains')
  await screen.findByText(/it has no Cloudflare token/)
  expect(screen.queryByRole('button', { name: 'Add Domain' })).toBeNull()
})

test('a deploy that did not come up opens at what the app printed', async () => {
  routes['GET /deploys/d3'] = deploy('d3', { status: 'failed', error: 'the app exited with code 1 after 0.8 s, before it answered on port 3000', runtimeLog: true })
  open('/projects/web/deploys/d3')
  await screen.findByText(/exited with code 1 after 0.8 s/)
  expect(screen.getByRole('button', { name: 'Runtime' }).getAttribute('aria-pressed')).toBe('true')
  routes['GET /deploys/d3'] = deploy('d3', { status: 'failed', error: 'build failed', builtAt: null })
})

test('signing in right after an update waits for it, and says so', async () => {
  updateRetry.ms = 50
  let finishing = true
  let tries = 0
  routes['GET /me'] = () => (tries > 0 && !finishing ? me : Response.json({ error: 'not signed in', code: 'session' }, { status: 401 }))
  routes['POST /auth/login'] = () => { tries++; return finishing ? Response.json({ error: 'an update of hanrel is finishing', code: 'updating' }, { status: 503 }) : me }
  open('/login')
  await userEvent.type(await screen.findByLabelText('Email'), 'olive@acme.dev')
  await userEvent.type(screen.getByLabelText('Password'), 'right password!')
  await userEvent.click(screen.getByRole('button', { name: 'Sign In' }))
  await screen.findByText(/^An update of hanrel is finishing/)
  expect(document.querySelector('.problem')?.textContent ?? '').toBe('')
  await waitFor(() => expect(tries).toBeGreaterThan(2))
  finishing = false
  await screen.findByRole('link', { name: 'Settings' })
  await waitFor(() => expect(screen.queryByText(/^An update of hanrel is finishing/)).toBeNull())
})

test('a live app that fails its health check says why, on its deploy and its service', async () => {
  const sick = { ...live, unhealthy: { at: '2026-12-23T11:00:00Z', reason: 'the app runs, but answered /healthz for the host web.acme.dev with status 400' } }
  routes['GET /deploys/d1'] = sick
  routes['GET /overview'] = [{ ...project, services: [{ ...service, live: sick, latest: sick }] }]
  const { unmount } = open('/projects/web/deploys/d1')
  await screen.findByText(/^It is served, but did not pass its health check.*with status 400/)
  unmount()
  open('/projects/web/services/web')
  await screen.findByText(/^It is served, but did not pass its health check.*with status 400/)
})

test('a live app that was restarted says why, on its deploy and its service', async () => {
  const again = { ...live, restarts: { count: 2, outOfMemory: 1, killed: 1, at: '2026-12-23T11:00:00Z', reason: 'the app used all of its 256 MB of memory and was ended' } }
  routes['GET /deploys/d1'] = again
  routes['GET /overview'] = [{ ...project, services: [{ ...service, live: again, latest: again }] }]
  const { unmount } = open('/projects/web/deploys/d1')
  await screen.findByText(/^Restarted 2 times \(1 for memory\) \(1 killed, probably for memory\) since it went live.*used all of its 256 MB of memory/)
  unmount()
  open('/projects/web/services/web')
  await screen.findByText(/^Restarted 2 times \(1 for memory\) \(1 killed, probably for memory\) since it went live.*used all of its 256 MB of memory/)
})

test('a double click sends an action once, and it can be sent again after it failed', async () => {
  let answer = (_: Response) => {}
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => (init.method === 'POST' ? (sent.push(url), new Promise<Response>((r) => { answer = r })) : base(url, init)))
  open('/projects/web')
  await userEvent.click(await screen.findByRole('button', { name: 'Deploy main' }))
  const go = screen.getByRole('button', { name: 'Deploy 2 Services' })
  act(() => { go.click(); go.click() }) // no render in between
  await waitFor(() => expect(sent.length).toBeGreaterThan(0))
  expect(sent).toHaveLength(1)
  answer(Response.json({ error: 'the disk is full' }, { status: 500 }))
  await screen.findByText('The disk is full.')
  await userEvent.click(go)
  await waitFor(() => expect(sent).toHaveLength(2))
})

const floor = "the host egress floor is not in place, so containers could reach services on this server's own addresses; on the server, run: sudo systemctl reload-or-restart hanrel-egress"
test.each([
  ['the box owner, with the repair', true, floor, 'sudo systemctl reload-or-restart hanrel-egress'],
  ['the box owner, with the log', true, 'the egress policy of builds and containers is not in place; see journalctl -u hanrel on the server', 'journalctl -u hanrel'],
  ['everyone else, without a command', false, floor, null],
])('a server that starts nothing says so to %s', async (_, boxOwner, egressError, command) => {
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress: 'failing', egressError }
  routes['GET /box'] = { ...(routes['GET /box'] as object), boxOwner }
  if (!boxOwner) routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], role: 'member' }] }
  open('/projects/web')
  await screen.findByText('Deploys are paused.')
  if (command) {
    expect(await screen.findByText(command)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Copy command' })).toBeTruthy()
  } else {
    expect(await screen.findByText(/ask an owner of this box/)).toBeTruthy()
    expect(document.body.textContent).not.toContain('systemctl')
  }
  await accessible()
})

const left = 'This server has 1.0 GiB of disk space left, and hanrel keeps 5.0 GiB free for production. Make the disk larger, or remove what you do not need.'
test.each([
  ['its owner, with what is left and where to look', true, 'ok', 1],
  ['everyone else, with whom to ask', false, 'ok', 0],
  ['its owner, next to missing network protection', true, 'failing', 2],
])('a server that is low on disk space says so to %s', async (_, boxOwner, egress, commands) => {
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress, disk: 'low', ...(boxOwner && { egressError: floor, diskFreeBytes: 0, diskFloorBytes: 5, diskError: left }) }
  routes['GET /box'] = { ...(routes['GET /box'] as object), boxOwner }
  if (!boxOwner) routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], role: 'member' }] }
  open('/projects/web')
  if (boxOwner) {
    expect(await screen.findByText(new RegExp(left))).toBeTruthy()
    expect(screen.getByText('hanrel leftovers')).toBeTruthy()
  } else {
    expect(await screen.findByText(/because this server is low on disk space\. Ask the server owner to free some\./)).toBeTruthy()
    expect(document.body.textContent).not.toContain('leftovers')
  }
  expect(screen.queryAllByRole('button', { name: 'Copy command' })).toHaveLength(commands)
  await accessible()
})

const deletes = (status = 202) => {
  const urls: string[] = []
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => (init.method === 'DELETE' ? (urls.push(url), Promise.resolve(new Response('', { status }))) : base(url, init)))
  return urls
}
const aPreview = (o: object) => ({ ...(routes['GET /projects/web/previews'] as object[])[0], ...o })

test('the owner of a server low on disk space can close the previews that use the most', async () => {
  const urls = deletes()
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress: 'enforced', disk: 'low', diskError: left, diskPreviews: [{ project: 'shop', preview: 'shop-git-big', bytes: 3 * 2 ** 30 }, { project: 'web', preview: 'web-git-redesign', bytes: 2 ** 30 }] }
  open('/projects/web')
  // A link only where this team can follow it.
  expect(await screen.findByRole('link', { name: 'web-git-redesign' })).toBeTruthy()
  expect(screen.queryByRole('link', { name: 'shop-git-big' })).toBeNull()
  expect(screen.getByText('of shop, 3.0 GB')).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: 'Close the preview shop-git-big' }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByText(/without a last backup/)).toBeTruthy()
  expect(dialog.getByText(/can belong to another team/)).toBeTruthy()
  await accessible()
  await userEvent.click(dialog.getByRole('button', { name: 'Close Preview' }))
  await waitFor(() => expect(urls).toEqual(['/api/box/previews/shop-git-big']))
  // hanrel still lists it until it measures again.
  expect(await screen.findByText('Closing…')).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Close the preview shop-git-big' })).toBeNull()
})

test.each([
  ['a branch', {}, 'redesign', /a new push to redesign makes it again, empty/],
  ['a fork', { fork: true, pr: 7, approved: true }, '#7', /once someone approves it/],
  ['an upload', { branch: '.local/olive-u_0a1b' }, 'the directory olive uploaded', /The next upload makes it again, empty/],
])('closing the preview of %s says what goes and what brings it back', async (_, o, name, back) => {
  const urls = deletes()
  routes['GET /projects/web/previews'] = [aPreview({ id: 'pv_1', ...o })]
  open('/projects/web/previews')
  await userEvent.click(await screen.findByRole('button', { name: `Close the preview of ${name}` }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByRole('heading', { name: `Close the preview of ${name}?` })).toBeTruthy()
  expect(dialog.getByText(/deleted for good, without a last backup/)).toBeTruthy()
  expect(dialog.getByText((_, e) => e?.tagName === 'P' && back.test(e.textContent ?? ''))).toBeTruthy()
  await accessible()
  routes['GET /projects/web/previews'] = [aPreview({ id: 'pv_1', ...o, state: 'closed' })]
  await userEvent.click(dialog.getByRole('button', { name: 'Close Preview' }))
  await waitFor(() => expect(urls).toEqual(['/api/projects/web/previews/pv_1']))
  await waitFor(() => expect(screen.queryByRole('button', { name: /^Close the preview/ })).toBeNull())
})

test('a project without GitHub shows the previews of uploads, and how to make one', async () => {
  routes['GET /overview'] = [{ ...project, githubRepoId: 0 }]
  routes['GET /projects/web/previews'] = [aPreview({ branch: '.local/token-t-9-t_9f', state: 'stopped' })]
  const page = open('/projects/web/previews')
  expect(await screen.findByText('A directory uploaded with a token')).toBeTruthy()
  expect(screen.getByText(/Upload it again to bring it back/)).toBeTruthy()
  page.unmount()
  routes['GET /projects/web/previews'] = []
  open('/projects/web/previews')
  expect(await screen.findByText('hanrel deploy web --dir .')).toBeTruthy()
})

test.each(['ok', undefined])('nothing about the disk while it is %s', async (disk) => {
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress: 'enforced', disk, diskFreeBytes: 0 }
  open('/settings/box')
  await screen.findByText('Webhooks')
  expect(document.body.textContent).not.toMatch(/paused|disk space/)
})

test.each(['enforced', 'off', undefined])('no banner while the network protection is %s', async (egress) => {
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress, egressError: '' }
  open('/settings/box')
  await screen.findByText('Webhooks')
  expect(screen.queryByText('Deploys are paused.')).toBeNull()
})

// ---- sleep and functions ----

test.each([
  [{ sleep: 'asleep' }, 'Asleep', /The next visit wakes it/], [{ sleep: 'waking' }, 'Waking up', /It is starting/], [{ sleep: 'failed' }, 'Could not wake up', /runtime log says why/],
] as const)('a service that is %o says so everywhere', async (state, word, words) => {
  const d = deploy('d1', { status: 'live', url: 'https://web.acme.dev', ...state })
  routes['GET /overview'] = [{ ...project, services: [{ ...service, live: d, latest: d }] }]
  routes['GET /deploys/d1'] = d
  const list = open('/projects/web')
  await screen.findByText(word)
  list.unmount()
  const page = open('/projects/web/services/web')
  await screen.findByText(words)
  await accessible()
  page.unmount()
  open('/projects/web/deploys/d1')
  await screen.findByText(words)
  expect(screen.getByText(word)).toBeTruthy()
  await accessible()
})

test('a replaced preview deploy that is still served can be visited, any other cannot', async () => {
  for (const served of [true, false]) {
    routes['GET /deploys/d8'] = deploy('d8', { status: 'superseded', previewId: 'pv', url: 'https://web-dpl-x.acme.dev', served, ...(served ? { sleep: 'asleep' } : {}) })
    const page = open('/projects/web/deploys/d8')
    await screen.findByRole('link', { name: 'All deploys of web' })
    expect(!!screen.queryByRole('link', { name: 'Visit' })).toBe(served)
    expect(!!screen.queryByText(/Its own address still serves it, and wakes/)).toBe(served)
    page.unmount()
  }
})

test('sleep is a setting of what answers requests, and goes out as one', async () => {
  const patches: unknown[] = []
  routes['PATCH /projects/web/services/web'] = (b: unknown) => { patches.push(b); return { ...service, config: { ...config, sleep: 'on' } } }
  const page = open('/projects/web/services/web')
  expect((await screen.findByRole('button', { name: 'In previews only' })).getAttribute('aria-pressed')).toBe('true')
  await userEvent.click(screen.getByRole('button', { name: 'In production too' }))
  await screen.findByText(/Timers and queues inside it stop/)
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  await waitFor(() => expect(patches).toEqual([{ sleep: 'on' }]))
  page.unmount()
  routes['GET /overview'] = [{ ...project, services: [service, { ...api, managedBy: '' }] }]
  open('/projects/web/services/api') // a worker
  await screen.findByLabelText('Command')
  expect(screen.queryByRole('button', { name: 'In previews only' })).toBeNull()
})

test('a service from hanrel.yaml shows when it sleeps', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, { ...api, type: 'web', config: { ...config, sleep: 'off' } }] }]
  open('/projects/web/services/api')
  await screen.findByText(/These come from/)
  expect(screen.getByText('Sleep')).toBeTruthy()
  expect(screen.getByText('Never')).toBeTruthy()
})

test('functions are listed with their paths, and only a fixed path is a link', async () => {
  const d = deploy('d1', { status: 'live', url: 'https://web.acme.dev' })
  routes['GET /deploys/d1'] = d
  routes['GET /deploys/d1/functions'] = { total: 5, functions: [{ path: '/api', file: 'api/index.ts' }, { path: '/api/users/[id]', file: 'api/users/[id].ts' }] }
  open('/projects/web/deploys/d1')
  expect((await screen.findByRole('link', { name: /^\/api/ })).getAttribute('href')).toBe('https://web.acme.dev/api')
  expect(screen.getByText('/api/users/[id]').closest('a')).toBeNull()
  expect(screen.getByText(/And 3 more\. What they print is in the runtime log below/)).toBeTruthy()
  await accessible()
})

// ---- databases ----

const main: Database = { id: 'db_1', projectId: 'p_1', name: 'main', engine: 'postgres', version: '18', config: { cpuMillis: 0, memoryMB: 0, pids: 0, backups: 0, previewCopy: false }, status: 'available', error: '', managedBy: '', createdAt: '2026-12-23T10:00:00Z' }
const linked = { key: 'DATABASE_URL', property: 'url', database: main, managed: false }

test('creating a database sends what was chosen, says who did not get linked, and shows it at once', async () => {
  const bodies: unknown[] = []
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  routes['POST /projects/web/databases'] = (b: unknown) => { bodies.push(b); const db = { ...main, id: 'db_9', name: 'cache', engine: 'redis', version: '8', status: 'creating' }; routes['GET /projects/web/databases'] = [db]; return Response.json({ ...db, notLinked: ['api: REDIS_URL is linked to database old already; link this one under another key'] }, { status: 202 }) }
  open('/projects/web/new-database')
  await userEvent.click(await screen.findByRole('radio', { name: /^Redis/ }))
  await userEvent.type(screen.getByRole('textbox', { name: 'Name' }), 'cache')
  expect(screen.getByText('cache:6379')).toBeTruthy()
  await userEvent.click(screen.getByRole('checkbox', { name: 'api' }))
  await userEvent.click(screen.getByRole('button', { name: '2 CPU, 4 GB' }))
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Create Database' }))
  await screen.findByRole('heading', { name: 'cache' })
  expect(bodies).toEqual([{ name: 'cache', engine: 'redis', version: '', config: { cpuMillis: 2000, memoryMB: 4096 }, services: ['web', 'api'] }])
  await screen.findByText(/Not linked to api: REDIS_URL is linked to database old already/)
})

test('a database shows how to reach it and who uses it, never a password', async () => {
  routes['GET /overview'] = [{ ...project, services: [service, api] }]
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/services/web/links'] = [linked]
  routes['GET /projects/web/services/api/links'] = [{ ...linked, key: 'PGPASSWORD', property: 'password', managed: true }]
  open('/projects/web/databases/main')
  await screen.findByText('5432')
  expect(screen.getByRole('button', { name: 'Copy host' })).toBeTruthy()
  expect(screen.queryByRole('button', { name: /copy password/i })).toBeNull()
  await screen.findByRole('button', { name: 'Unlink DATABASE_URL from web' })
  expect(screen.queryByRole('button', { name: /Unlink PGPASSWORD/ })).toBeNull()
  await accessible()
})

test('linking warns about a variable set by hand, and about a link it replaces', async () => {
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/services/web/links'] = [{ ...linked, key: 'OLD_URL', database: { ...main, id: 'db_2', name: 'old' } }]
  routes['GET /projects/web/services/web/env'] = [{ key: 'DATABASE_URL', environment: 'production' }]
  routes['PUT /projects/web/services/web/links/OLD_URL'] = (b: unknown) => { bodies.push(b); return new Response(null, { status: 204 }) }
  open('/projects/web/databases/main')
  await userEvent.click(await screen.findByRole('button', { name: 'Link a Service' }))
  await screen.findByText(/web has a DATABASE_URL that was set by hand/)
  await accessible()
  fireEvent.change(screen.getByLabelText('In the variable'), { target: { value: 'OLD_URL' } })
  await screen.findByText('This replaces its link to old.')
  await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Link' }))
  await waitFor(() => expect(bodies).toEqual([{ database: 'main', property: 'url' }]))
})

test('only an owner can delete a database, after typing its name; an empty 202 is no error', async () => {
  routes['GET /overview'] = [{ ...project, services: [service] }]
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/services/web/links'] = [linked]
  routes['DELETE /projects/web/databases/main'] = () => new Response('', { status: 202 })
  routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], role: 'member' }] }
  const page = open('/projects/web/databases/main')
  expect(await screen.findByRole('button', { name: 'Delete main' })).toHaveProperty('disabled', true)
  expect(screen.getByText('Only an owner of this team can do this.')).toBeTruthy()
  await accessible()
  page.unmount()
  routes['GET /me'] = me
  open('/projects/web/databases/main')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete main' }))
  const dialog = within(screen.getByRole('dialog'))
  await dialog.findByText(/What is running loses its connection, and DATABASE_URL at the next deploy/)
  const go = dialog.getByRole('button', { name: 'Back Up and Delete' })
  expect(go).toHaveProperty('disabled', true)
  await userEvent.type(dialog.getByLabelText('Type main to confirm'), 'main')
  await accessible()
  await userEvent.click(go)
  await screen.findByText('Backing up main, then deleting it.')
})

test('a deletion whose last backup failed says so, and only then offers to go on without one', async () => {
  const urls: string[] = []
  routes['GET /projects/web/databases'] = [{ ...main, status: 'deleting', error: 'deletion stopped: final backup: pg_dump failed' }]
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => (init.method === 'DELETE' ? (urls.push(url), Promise.resolve(new Response('', { status: 202 }))) : base(url, init)))
  open('/projects/web/databases/main')
  await screen.findByText('Deletion stopped: final backup: pg_dump failed.')
  expect(screen.getByText('Could not be deleted')).toBeTruthy()
  expect(screen.getByText(/the data is still there/)).toBeTruthy()
  await userEvent.click(screen.getByRole('button', { name: 'Delete main' }))
  const dialog = within(screen.getByRole('dialog'))
  await userEvent.click(dialog.getByRole('checkbox', { name: /Go on without a last backup/ }))
  await userEvent.type(dialog.getByLabelText('Type main to confirm'), 'main')
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Without a Backup' }))
  await waitFor(() => expect(urls[0]).toContain('confirm=main&skipFinalBackup=true'))
})

test.each(['', 'blueprint'])('a failed database can be tried again, also one of hanrel.yaml (%s)', async (managedBy) => {
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = [{ ...main, status: 'failed', error: 'its volume is gone', managedBy }]
  routes['PATCH /projects/web/databases/main'] = (b: unknown) => { bodies.push(b); return { ...main, status: 'creating', managedBy } }
  open('/projects/web/databases/main')
  await screen.findByText('Its volume is gone.')
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Try Again' }))
  await waitFor(() => expect(bodies).toEqual([{}])) // changes nothing
})

test.each([
  'it was created from backup bk_1, but loading that failed, so it does not have its contents: exit status 1',
  'not changed, still running as before: could not pull the image',
])('an available database with a notice says exactly that: %s', async (error) => {
  routes['GET /projects/web/databases'] = [{ ...main, error }]
  const page = open('/projects/web/databases')
  await screen.findByText(/there is something to know about it/)
  page.unmount()
  open('/projects/web/databases/main')
  expect((await screen.findByText(/exit status 1\.|the image\./)).textContent).toBe(`${error.charAt(0).toUpperCase()}${error.slice(1)}.`)
})

test('a new size sends only what was edited, so a change made meanwhile stays', async () => {
  let now = main
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = () => [now]
  routes['PATCH /projects/web/databases/main'] = (b: unknown) => { bodies.push(b); now = { ...now, config: { ...now.config, ...(b as object) } }; return now }
  open('/projects/web/databases/main')
  await userEvent.click(await screen.findByRole('button', { name: 'Custom' }))
  now = { ...main, config: { ...main.config, memoryMB: 3000 } } // a colleague, in another window
  fireEvent.change(screen.getByLabelText('CPU'), { target: { value: '2' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save and Restart' }))
  await screen.findByText('Saved. The database restarts with its new size.')
  expect(bodies).toEqual([{ cpuMillis: 2000 }])
  expect(now.config).toMatchObject({ cpuMillis: 2000, memoryMB: 3000 })
  await waitFor(() => expect(screen.getByLabelText('Memory')).toHaveProperty('value', '3000'))
})

test('the delete dialog says when it cannot tell who uses the database', async () => {
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/services/web/links'] = () => Response.json({ error: 'no' }, { status: 500 })
  open('/projects/web/databases/main')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete main' }))
  expect(within(screen.getByRole('dialog')).getByText(/could not tell yet which services use it/)).toBeTruthy()
})

test('a database from hanrel.yaml is neither changed nor deleted here', async () => {
  routes['GET /projects/web/databases'] = [{ ...main, managedBy: 'blueprint', config: { ...main.config, memoryMB: 2048 } }]
  open('/projects/web/databases/main')
  await screen.findByText(/1 CPU and 2 GB/)
  expect(screen.queryByRole('button', { name: /Delete main|Save and Restart/ })).toBeNull()
})

test('the variables of a service show what it gets from databases', async () => {
  routes['GET /projects/web/services/web/links'] = [linked]
  open('/projects/web/variables')
  await screen.findByRole('heading', { name: 'From databases' })
  expect(screen.getByRole('link', { name: 'Connection URL of main' }).getAttribute('href')).toBe('/projects/web/databases/main')
  await accessible()
})

test('the variables of a service show the addresses it gets from others', async () => {
  routes['GET /projects/web/services/web/service-links'] = [{ key: 'VITE_API_URL', property: 'url', service: 'api', managed: true }]
  open('/projects/web/variables')
  const heading = await screen.findByRole('heading', { name: 'From services' })
  expect(heading.parentElement!.textContent).toContain('VITE_API_URLPublic URL of api, set in hanrel.yaml')
  await accessible()
})

test('a deletion that stopped after its backup does not claim that the data is still there', async () => {
  routes['GET /projects/web/databases'] = [{ ...main, status: 'deleting', error: 'deletion stopped: remove volume: busy' }]
  open('/projects/web/databases/main')
  await screen.findByText(/could not finish deleting it/)
  expect(screen.queryByText(/still there/)).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: 'Delete main' }))
  // Not knowing which volume is current stops every try before the backup.
  expect(within(screen.getByRole('dialog')).getByRole('checkbox', { name: /Go on without a last backup/ })).toBeTruthy()
})

// ---- backups ----

const backup = (o: Partial<Backup>): Backup => ({ id: 'bk_1', projectId: 'p_1', databaseId: 'db_1', databaseName: 'main', engine: 'postgres', version: '17', kind: 'scheduled', status: 'done', error: '', size: 5_400_000, sha256: 'x', local: true, remote: '', startedAt: '2026-12-22T03:00:00Z', finishedAt: '2026-12-22T03:01:00Z', ...o })
const asMember = () => { routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], role: 'member' }] } }

test('restoring says what is lost, asks for the name, and sends both', async () => {
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = [backup({}), backup({ id: 'bk_0', databaseId: 'db_other' })]
  routes['POST /projects/web/databases/main/restore'] = (b: unknown) => { bodies.push(b); return Response.json({}, { status: 202 }) }
  open('/projects/web/databases/main')
  const restore = await screen.findAllByRole('button', { name: /^Restore the backup of/ })
  expect(restore).toHaveLength(1) // only this database's
  expect(screen.getByText(/on the same disk as the database/)).toBeTruthy()
  await userEvent.click(restore[0]!)
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByText(/Everything written to it since then is gone/)).toBeTruthy()
  const go = dialog.getByRole('button', { name: 'Replace Its Data' })
  expect(go).toHaveProperty('disabled', true)
  await userEvent.type(dialog.getByLabelText('Type main to confirm'), 'main')
  await accessible()
  await userEvent.click(go)
  await waitFor(() => expect(bodies).toEqual([{ backup: 'bk_1', confirm: 'main' }]))
})

test('a member sees what only an owner may do, and may still back up', async () => {
  asMember()
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = [backup({})]
  routes['GET /projects/web/databases/main/volumes'] = [{ name: 'hanrel-db-1', reason: 'replaced', sizeBytes: 2048, createdAt: '2026-12-20T10:00:00Z' }, { name: 'hanrel-db-0', reason: 'data', sizeBytes: null, createdAt: '0001-01-01T00:00:00Z' }]
  open('/projects/web/databases/main')
  await screen.findByRole('button', { name: 'Delete the volume hanrel-db-1' })
  for (const name of [/^Restore the backup/, /^Delete the backup/, 'Copy Production', 'Delete the volume hanrel-db-1', 'Delete main']) expect(screen.getByRole('button', { name })).toHaveProperty('disabled', true)
  expect(screen.getByText('hanrel-db-0').closest('p')!.textContent).toBe('hanrel-db-0, size unknown')
  expect(screen.getByRole('button', { name: 'Back Up Now' })).toHaveProperty('disabled', false)
  fireEvent.change(screen.getByLabelText('Nightly backups'), { target: { value: '3' } })
  expect(await screen.findByText(/keep fewer, because that deletes backups/)).toBeTruthy()
  fireEvent.change(screen.getByLabelText('Nightly backups'), { target: { value: '30' } })
  await waitFor(() => expect(screen.getAllByRole('button', { name: 'Save' }).some((b) => !(b as HTMLButtonElement).disabled)).toBe(true))
  await accessible()
})

test('keeping fewer backups counts what goes and asks for the name; keeping more does not ask', async () => {
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = [...Array(7)].map((_, i) => backup({ id: `bk_${i}` })).concat(backup({ id: 'bk_m', kind: 'manual' }))
  routes['PATCH /projects/web/databases/main'] = (b: unknown) => { bodies.push(b); const db = { ...main, config: { ...main.config, ...(b as object) } }; routes['GET /projects/web/databases'] = [db]; return db }
  open('/projects/web/databases/main')
  const field = await screen.findByLabelText('Nightly backups')
  await screen.findAllByRole('button', { name: /^Restore the backup/ })
  fireEvent.change(field, { target: { value: '4' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  const dialog = within(await screen.findByRole('dialog'))
  expect(dialog.getByText(/The 3 oldest backups are/)).toBeTruthy()
  expect(bodies).toEqual([])
  await userEvent.type(dialog.getByLabelText('Type main to confirm'), 'main')
  await userEvent.click(dialog.getByRole('button', { name: 'Keep Fewer' }))
  await waitFor(() => expect(bodies).toEqual([{ backups: 4 }]))
  await waitFor(() => expect(field).toHaveProperty('value', '4'))
  fireEvent.change(field, { target: { value: '30' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(bodies).toEqual([{ backups: 4 }, { backups: 30 }]))
})

test('giving previews production data is explained first, taking it back is not asked', async () => {
  const bodies: unknown[] = []
  routes['GET /projects/web/databases'] = [main]
  routes['PATCH /projects/web/databases/main'] = (b: unknown) => { bodies.push(b); const db = { ...main, config: { ...main.config, ...(b as object) } }; routes['GET /projects/web/databases'] = [db]; return db }
  open('/projects/web/databases/main')
  await userEvent.click(await screen.findByRole('button', { name: 'Copy Production' }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByText(/Whoever can push a branch can run code that reads it/)).toBeTruthy()
  await accessible()
  await userEvent.click(dialog.getByRole('button', { name: 'Copy Production' }))
  await userEvent.click(await screen.findByRole('button', { name: 'Start Empty' }))
  await waitFor(() => expect(bodies).toEqual([{ previewCopy: true }, { previewCopy: false }]))
})

test('a bucket is set with its secret, and a refusal is shown at its field', async () => {
  const bodies: Record<string, string>[] = []
  let refuse = true
  routes['PUT /projects/web/backup-target'] = (b: unknown) => { bodies.push(b as never); return refuse ? Response.json({ error: 'invalid input: endpoint: must be https://host or https://host:port, without a path' }, { status: 400 }) : new Response(null, { status: 204 }) }
  open('/projects/web/databases')
  await userEvent.click(await screen.findByRole('button', { name: 'Set a Bucket' }))
  const dialog = within(screen.getByRole('dialog'))
  for (const [label, value] of [['Endpoint', 'https://s3.test/'], ['Region', 'eu'], ['Bucket', 'acme'], ['Access key', 'AK'], ['Secret key', 'not-a-secret']] as const) await userEvent.type(dialog.getByLabelText(label), value)
  await accessible()
  await userEvent.click(dialog.getByRole('button', { name: 'Check and Save' }))
  await dialog.findByText('Must be https://host or https://host:port, without a path.')
  expect(document.activeElement).toBe(dialog.getByLabelText('Endpoint'))
  refuse = false
  await userEvent.type(dialog.getByLabelText('Endpoint'), '/')
  await userEvent.click(dialog.getByRole('button', { name: 'Check and Save' }))
  await screen.findByText(/hanrel could write to the bucket/)
  expect(bodies[1]).toEqual({ endpoint: 'https://s3.test', region: 'eu', bucket: 'acme', prefix: '', accessKey: 'AK', secretKey: 'not-a-secret' })
})

test('backups of a deleted database are listed, and a new one is made from them in no older version', async () => {
  const bodies: Record<string, unknown>[] = []
  routes['GET /projects/web/backups'] = [backup({ databaseId: 'db_gone', databaseName: 'old', kind: 'final', version: '17' })]
  routes['POST /projects/web/databases'] = (b: unknown) => { bodies.push(b as never); return Response.json({ ...main, name: 'back', notLinked: [] }, { status: 202 }) }
  open('/projects/web/databases')
  await screen.findByRole('heading', { name: 'old' })
  await userEvent.click(screen.getByRole('link', { name: /^New database from the backup of/ }))
  const versions = await screen.findByLabelText('Version')
  await waitFor(() => expect([...(versions as HTMLSelectElement).options].map((o) => o.value)).toEqual(['18', '17']))
  expect((screen.getByLabelText('Start with') as HTMLSelectElement).value).toBe('bk_1')
  await userEvent.type(screen.getByRole('textbox', { name: 'Name' }), 'back')
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Create Database' }))
  await waitFor(() => expect(bodies[0]).toMatchObject({ name: 'back', engine: 'postgres', restoreFrom: 'bk_1' }))
})

test('a preview server that was stopped says why', async () => {
  routes['GET /projects/web/preview-servers'] = [{ version: '18', sizeBytes: 11 * 1024 ** 3, limitBytes: 10 * 1024 ** 3, error: 'it used more than its 10 GiB of disk' }]
  open('/projects/web/databases')
  await screen.findByText(/It used more than its 10 GiB of disk\./)
  expect(screen.getByText('11 GB of 10 GB')).toBeTruthy()
  await accessible()
})

test('keeping fewer backups never says that nothing goes while the list is not there', async () => {
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = () => Response.json({ error: 'no' }, { status: 500 })
  open('/projects/web/databases/main')
  fireEvent.change(await screen.findByLabelText('Nightly backups'), { target: { value: '2' } })
  await userEvent.click(screen.getByRole('button', { name: 'Save' }))
  expect(within(await screen.findByRole('dialog')).getByText(/What is older is deleted then/)).toBeTruthy()
})

test.each([
  ['did not load', () => Response.json({ error: 'no' }, { status: 500 }), /The list of backups did not load/],
  ['is gone', [], /That backup is not there any more/],
  ['is still being looked for', () => new Promise<never>(() => {}), /Looking for the backup you chose/],
])('a backup that %s never becomes an empty database', async (_, answer, words) => {
  if (typeof answer === 'function' && words.source.startsWith('Looking')) {
    const base = globalThis.fetch
    vi.stubGlobal('fetch', (url: string, init: RequestInit) => (url.endsWith('/backups') ? new Promise(() => {}) : base(url, init)))
  } else routes['GET /projects/web/backups'] = answer as never
  open('/projects/web/new-database?from=bk_1')
  await screen.findByText(words, {}, { timeout: 12_000 }) // it tries again before it gives up
  const name = screen.getByRole('textbox', { name: 'Name' })
  await userEvent.type(name, 'rescue{Enter}')
  expect(screen.getByRole('button', { name: 'Create Database' })).toHaveProperty('disabled', true)
  expect(sent).toEqual([])
  await accessible()
  await userEvent.selectOptions(screen.getByLabelText('Start with'), 'Nothing in it') // said out loud
  expect(screen.getByRole('button', { name: 'Create Database' })).toHaveProperty('disabled', false)
}, 20_000)

test('a restore that runs says that what is written now is lost', async () => {
  routes['GET /projects/web/databases'] = [{ ...main, status: 'restoring' }]
  routes['GET /projects/web/databases/main/restores'] = [{ id: 'rs_1', projectId: 'p_1', databaseId: 'db_1', backupId: 'bk_1', status: 'running', error: '', fresh: false, createdAt: '2026-12-23T10:00:00Z', finishedAt: null }]
  open('/projects/web/databases/main')
  await screen.findByText('what is written to it now is lost')
  expect(screen.queryByText(/not available until/)).toBeNull()
})

test('volumes of a database that does not run are never called unused', async () => {
  routes['GET /projects/web/databases'] = [{ ...main, status: 'failed', error: 'volumes a, b all hold data of this database, and nothing says which is current' }]
  routes['GET /projects/web/databases/main/volumes'] = ['a', 'b'].map((name) => ({ name, reason: 'data', sizeBytes: 2048, createdAt: '2026-12-20T10:00:00Z' }))
  open('/projects/web/databases/main')
  expect(await screen.findAllByText(/hanrel cannot tell whether it is the current one/)).toHaveLength(2)
  expect(screen.queryByText(/no longer uses|not the one in use/)).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: 'Delete the volume a' }))
  expect(within(screen.getByRole('dialog')).getByText(/you lose everything since the last backup/)).toBeTruthy()
  await accessible()
})

// ---- leaving, wrong addresses, lists that end ----

test('leaving with unsaved edits asks first: links, the palette, and closing the tab', async () => {
  const ask = vi.spyOn(window, 'confirm').mockReturnValue(false)
  const closing = () => { const e = new Event('beforeunload', { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented }
  open('/projects/web/services/web')
  const port = await screen.findByLabelText('Port')
  expect(closing()).toBe(false)
  fireEvent.change(port, { target: { value: '4000' } })
  expect(closing()).toBe(true)
  await userEvent.click(screen.getByRole('link', { name: 'All services of web' }))
  expect(location.pathname).toBe('/projects/web/services/web')
  expect(port).toHaveProperty('value', '4000')
  expect(ask).toHaveBeenCalledTimes(1)
  await userEvent.click(screen.getByRole('button', { name: 'Deploy web' }))
  expect(ask.mock.calls[1]![0]).toMatch(/this deploy would not have them/)
  expect(sent).toEqual([])
  ask.mockReturnValue(true)
  await userEvent.click(screen.getByRole('link', { name: 'All services of web' }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web'))
  await userEvent.click(await screen.findByRole('link', { name: 'Variables' })) // nothing left to lose
  expect(ask).toHaveBeenCalledTimes(3)
  expect(closing()).toBe(false)
  ask.mockRestore()
})

test('undoing or saving the edits ends the question', async () => {
  const ask = vi.spyOn(window, 'confirm').mockReturnValue(false)
  open('/projects/web/services/web')
  fireEvent.change(await screen.findByLabelText('Port'), { target: { value: '4000' } })
  await userEvent.click(screen.getByRole('button', { name: 'Undo Changes' }))
  await userEvent.click(screen.getByRole('link', { name: 'All services of web' }))
  await waitFor(() => expect(location.pathname).toBe('/projects/web'))
  expect(ask).not.toHaveBeenCalled()
  ask.mockRestore()
})

test('a run or a deploy is not shown under the name of another project', async () => {
  routes['GET /overview'] = [project, { ...project, id: 'p_2', name: 'other' }]
  routes['GET /runs/r_1'] = { id: 'r_1', projectId: project.id, serviceId: 's', deployId: 'd', previewId: '', trigger: 'manual', status: 'succeeded', exitCode: 0, error: '', startedAt: '2026-12-23T06:00:00Z', finishedAt: '2026-12-23T06:01:00Z' }
  routes['GET /deploys/d3'] = deploy('d3', { projectId: project.id })
  let page = open('/projects/other/runs/r_1')
  await screen.findByText('Run not found')
  page.unmount()
  page = open('/projects/other/deploys/d3')
  await screen.findByText('Deploy not found')
  page.unmount()
  open('/projects/web/runs/r_1')
  await screen.findByText(/Started by hand/)
})

test('a full list of runs says that it is the newest 50', async () => {
  const digest = { ...api, id: 's_c', name: 'digest', type: 'cron', live: deploy('d9', {}) }
  const run = (i: number) => ({ id: `r_${i}`, projectId: 'p_1', serviceId: 's_c', deployId: 'd9', previewId: '', trigger: 'schedule', status: 'succeeded', exitCode: 0, error: '', startedAt: '2026-12-23T06:00:00Z', finishedAt: '2026-12-23T06:01:05Z' })
  routes['GET /overview'] = [{ ...project, services: [service, digest] }]
  for (const n of [49, 50]) {
    routes['GET /projects/web/services/digest/runs'] = [...Array(n)].map((_, i) => run(i))
    const page = open('/projects/web/services/digest')
    await screen.findAllByText('1m 5s')
    expect(!!screen.queryByText('These are the newest 50.')).toBe(n === 50)
    page.unmount()
  }
})

test('what was stopped to free memory says that no visit is missing', async () => {
  const d = deploy('d1', { status: 'live', previewId: 'pv', sleep: 'parked' })
  routes['GET /overview'] = [{ ...project, services: [service, { ...api, type: 'worker' }] }]
  for (const [serviceId, more] of [[service.id, true], [api.id, false]] as const) {
    routes['GET /deploys/d1'] = { ...d, serviceId }
    const page = open('/projects/web/deploys/d1')
    await screen.findByText('Stopped for now')
    expect(screen.getByText(/to free memory for production/).textContent!.includes('or on the next visit')).toBe(more)
    page.unmount()
  }
})

test('an owner of the box in another team is told where the repair is', async () => {
  routes['GET /network'] = { mode: 'public', tls: true, dnsProvider: '', github: 'webhook', egress: 'failing' }
  routes['GET /box'] = { ...(routes['GET /box'] as object), boxOwner: false }
  routes['GET /me'] = { ...me, teams: [{ id: 'team_2', name: 'Side', role: 'owner' }, { id: 'default', name: 'Acme', role: 'owner' }] }
  open('/projects/web')
  await screen.findByText(/Switch to the team Acme to see how/)
  expect(screen.queryByText(/ask an owner/)).toBeNull()
})

test('the first deploy of a new project is shown while the project list does not have it yet', async () => {
  routes['GET /overview'] = [project]
  routes['GET /deploys/d_new'] = deploy('d_new', { projectId: 'p_new', status: 'building', builtAt: null, finishedAt: null, ref: 'first' })
  const seen = new Set<string>()
  const watch = new MutationObserver(() => document.querySelectorAll('h1').forEach((h) => seen.add(h.textContent!)))
  watch.observe(document.body, { childList: true, subtree: true })
  open('/projects/brand-new/deploys/d_new')
  await screen.findByText('Building the image')
  watch.disconnect()
  expect([...seen].join()).not.toContain('not found')
})

test('losing the last team, and getting one, does not break an open page', async () => {
  const none = { ...me, teams: [] }
  const client = makeClient()
  history.replaceState(null, '', '/projects/web')
  render(<QueryClientProvider client={client}><App /></QueryClientProvider>)
  await screen.findByRole('heading', { name: 'web' })
  for (const [who, heading] of [[none, 'You are not in a team'], [me, 'web']] as const) {
    routes['GET /me'] = who
    await act(() => client.invalidateQueries({ queryKey: ['me'] }))
    await screen.findByRole('heading', { name: heading })
  }
  expect(screen.queryByText(/This page broke/)).toBeNull()
})

// ---- the Next.js cache ----

const pages: Database = { ...main, id: 'db_r', name: 'pages', engine: 'redis', version: '8' }
const cached = { ...service, config: { ...config, nextCacheRedis: 'pages' } }

test('the Next.js cache is on disk unless a Redis is picked, with the risk beside it', async () => {
  const patches: unknown[] = []
  routes['GET /projects/web/databases'] = [main, pages]
  routes['PATCH /projects/web/services/web'] = (b: unknown) => { patches.push(b); return cached }
  open('/projects/web/services/web')
  const field = await screen.findByLabelText('Next.js cache')
  await waitFor(() => expect([...(field as HTMLSelectElement).options].map((o) => o.text)).toEqual(['On disk', 'In the Redis pages'])) // no Postgres
  expect(field).toHaveProperty('value', '')
  expect(screen.getByText(/already survives deploys/)).toBeTruthy()
  expect(screen.queryByText(/push out your app/)).toBeNull()
  await userEvent.click(screen.getByText('Advanced'))
  await userEvent.selectOptions(field, 'pages')
  expect(screen.getByText(/push out your app’s own data, such as login sessions/)).toBeTruthy()
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: 'Save Settings' }))
  await waitFor(() => expect(patches).toEqual([{ nextCacheRedis: 'pages' }]))
})

test.each([
  ['none', [], [], true], ['only its host', [{ ...linked, database: pages, property: 'host' }], [], true], ['another database', [linked], [], true],
  ['one that a variable set by hand hides', [{ ...linked, key: 'REDIS_URL', database: pages }], [{ key: 'REDIS_URL', environment: 'production' }], true],
  ['its URL', [{ ...linked, key: 'REDIS_URL', database: pages }], [], false], ['its password', [{ ...linked, key: 'PW', property: 'password', database: pages }], [], false],
])('a cache Redis with a link that gives %s', async (_, links, env, missing) => {
  const bodies: unknown[] = []
  routes['GET /overview'] = [{ ...project, services: [cached] }]
  routes['GET /projects/web/databases'] = [pages]
  routes['GET /projects/web/services/web/links'] = links
  routes['GET /projects/web/services/web/env'] = env
  routes['PUT /projects/web/services/web/links/NEXT_CACHE_REDIS_URL'] = (b: unknown) => { bodies.push(b); return new Response(null, { status: 204 }) }
  open('/projects/web/services/web')
  if (!missing) {
    await screen.findByText(/push out your app/)
    await new Promise((r) => setTimeout(r, 200))
    expect(screen.queryByRole('button', { name: 'Link pages' })).toBeNull()
    return
  }
  await userEvent.click(await screen.findByRole('button', { name: 'Link pages' }))
  await waitFor(() => expect(bodies).toEqual([{ database: 'pages' }]))
  await accessible()
})

test('a cache Redis that was deleted stays visible, and can be let go', async () => {
  routes['GET /overview'] = [{ ...project, services: [cached] }]
  routes['GET /projects/web/databases'] = [main]
  open('/projects/web/services/web')
  await screen.findByText(/This project has no Redis called pages/)
  const field = screen.getByLabelText('Next.js cache') as HTMLSelectElement
  expect(field.value).toBe('pages')
  expect(screen.queryByRole('button', { name: 'Link pages' })).toBeNull()
  await userEvent.selectOptions(field, 'On disk')
  expect([...field.options].map((o) => o.text)).toEqual(['On disk'])
})

test('the read only page lists every setting that is set, also one it does not know', async () => {
  const c = { ...config, nextCacheRedis: 'pages', someday: 'later', limits: { rps: 5 }, empty: '', none: [] as string[], off: false }
  for (const [type, cache] of [['web', 'In the Redis pages'], ['private', 'pages']] as const) {
    routes['GET /overview'] = [{ ...project, services: [service, { ...api, type, config: c }] }]
    const page = open('/projects/web/services/api')
    await screen.findByText(/These come from/)
    const rows = [...document.querySelectorAll('.plain-rows li')].map((l) => [l.querySelector('p')!.textContent, l.querySelector('.end')!.textContent])
    expect(rows).toEqual([['Next.js cache', cache], ['someday', 'later'], ['limits', '{"rps":5}']])
    await accessible()
    page.unmount()
  }
})

// ---- the production branch, deleting a team, a project on its way out ----

test('an owner changes the production branch, a refusal is shown at the field, and nothing deploys', async () => {
  const bodies: unknown[] = []
  let refuse = true
  routes['PATCH /projects/web'] = (b: unknown) => { bodies.push(b); return refuse ? Response.json({ error: 'branch: acme/web has no branch nxt' }, { status: 400 }) : (routes['GET /overview'] = [{ ...project, branch: 'next' }], { ...project, branch: 'next' }) }
  open('/projects/web/settings')
  await userEvent.click(await screen.findByRole('button', { name: 'Change Branch' }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByText(/with production’s variables/)).toBeTruthy()
  const field = dialog.getByLabelText('New production branch')
  await userEvent.type(field, 'main')
  expect(dialog.getByRole('button', { name: 'Change Branch' })).toHaveProperty('disabled', true) // it is that already
  await userEvent.clear(field)
  await userEvent.type(field, 'nxt{Enter}')
  await dialog.findByText('Acme/web has no branch nxt.')
  await accessible()
  refuse = false
  await userEvent.clear(field)
  await userEvent.type(field, ' next ')
  await userEvent.click(dialog.getByRole('button', { name: 'Change Branch' }))
  await screen.findByText(/next is the production branch now/)
  expect(screen.getByRole('button', { name: 'Deploy next' })).toBeTruthy() // shown at once
  expect(bodies).toEqual([{ branch: 'nxt' }, { branch: 'next' }])
  expect(sent.filter((x) => x.startsWith('POST'))).toEqual([])
})

test('a member sees the production branch and who can change it', async () => {
  asMember()
  open('/projects/web/settings')
  expect(await screen.findByRole('button', { name: 'Change Branch' })).toHaveProperty('disabled', true)
  expect(screen.getByText('Only an owner of this team can change it.')).toBeTruthy()
  await accessible()
})

const side = { id: 'tm_2', name: 'Side', role: 'owner' as const }
test('a team is deleted after its name, and the page goes on as another team', async () => {
  const asked: string[] = []
  setTeam('tm_2')
  routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], id: 'default' }, side] }
  const base = globalThis.fetch
  let gone = false
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => {
    const team = (init.headers as Record<string, string>)['X-Hanrel-Team']
    if (init.method === 'DELETE') { asked.push(`${url} ${team}`); gone = true; routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], id: 'default' }] }; return Promise.resolve(new Response(null, { status: 204 })) }
    if (gone && team === 'tm_2') asked.push(`as a deleted team: ${url}`)
    if (url.includes('/overview') && team === 'tm_2') return Promise.resolve(Response.json([]))
    return base(url, init)
  })
  open('/settings')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete Side' }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.getByText(/nobody can open its audit log any more/)).toBeTruthy()
  await userEvent.type(dialog.getByLabelText('Type Side to confirm'), 'Side')
  await accessible()
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Team' }))
  await screen.findByRole('heading', { name: 'Projects' })
  await screen.findByRole('link', { name: 'web' })
  expect(asked.filter((a) => !a.includes('/me'))).toEqual(['/api/teams/tm_2?confirm=Side tm_2'])
  setTeam('')
})

test('a team that cannot be deleted says why', async () => {
  routes['GET /me'] = { ...me, teams: [side] }
  const page = open('/settings')
  await screen.findByText(/It still has a project/)
  expect(screen.queryByRole('button', { name: 'Delete Side' })).toBeNull()
  page.unmount()
  routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], id: 'default' }] }
  open('/settings')
  await screen.findByText(/It cannot be deleted/)
})

test.each([
  [{ deleting: true }, /everything runs until that is done/, true], [{ deleting: true, deleteError: 'deletion stopped at its databases' }, /partly deleted/, true],
  [{ deleting: false, deleteError: 'main: pg_dump failed' }, /was not deleted, and works as before/, false],
])('a project with %o says where it stands', async (state, words, going) => {
  routes['GET /overview'] = [{ ...project, ...state }]
  const page = open('/projects/web')
  await screen.findByText(words)
  await accessible()
  page.unmount()
  open('/')
  await screen.findByRole('link', { name: 'web' })
  expect(!!screen.queryByText('Deleting')).toBe(going)
})

// ---- deleting a project, and what it leaves ----

const pv = (branch: string, state = 'active') => ({ id: branch, branch, url: '', state, pr: 0, openPrs: [], fork: false, approved: false, headSha: '', lastPushAt: '2026-12-23T10:00:00Z' })

test('deleting a project names what goes and what stays, and asks for its name', async () => {
  const urls: string[] = []
  routes['GET /overview'] = [{ ...project, services: [service, { ...api, config: { ...config, diskPath: '/data' } }] }]
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/previews'] = [pv('redesign'), pv('old', 'closed')]
  routes['GET /projects/web/domains'] = [{ ...shop, host: 'www.shop.org' }]
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => {
    if (init.method !== 'DELETE') return base(url, init)
    urls.push(url)
    routes['GET /overview'] = [{ ...project, deleting: true }]
    return Promise.resolve(Response.json({ ...project, deleting: true }, { status: 202 }))
  })
  open('/projects/web/settings')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete web' }))
  const dialog = within(screen.getByRole('dialog'))
  await dialog.findByText('www.shop.org')
  expect([...document.querySelectorAll('.goes li')].map((l) => l.textContent)).toEqual([
    'Services: web and api', 'Disks, with their files, of: api', 'Databases, with their data: main', 'Previews of: redesign', 'Domains: www.shop.org', 'Its variables, deploys and logs, and the API tokens made only for it',
  ])
  expect(dialog.getByText(/What is written after that is lost\. If a backup fails, nothing is deleted/)).toBeTruthy()
  expect(dialog.getByRole('link', { name: 'Settings, under Backups' }).getAttribute('href')).toBe('/settings/backups')
  expect(dialog.queryByRole('checkbox')).toBeNull()
  await userEvent.type(dialog.getByLabelText('Type web to confirm'), 'web')
  await accessible()
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Project' }))
  await screen.findByText('Deleting')
  expect(location.pathname).toBe('/')
  expect(urls).toEqual(['/api/projects/web?confirm=web'])
})

test('without a database, the dialog says nothing about backups; what did not load is said', async () => {
  routes['GET /projects/web/domains'] = () => Response.json({ error: 'no' }, { status: 500 })
  open('/projects/web/settings')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete web' }))
  const dialog = within(screen.getByRole('dialog'))
  await dialog.findByText('could not be listed', {}, { timeout: 12_000 })
  expect(dialog.queryByText(/back/i)).toEqual(dialog.queryByText(/cannot be brought back/))
}, 20_000)

test('after a failed backup it can go on without; once partly deleted there is only going on', async () => {
  const urls: string[] = []
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => (init.method === 'DELETE' ? (urls.push(url), Promise.resolve(new Response('', { status: 202 }))) : base(url, init)))
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = [backup({ id: 'bk_1', databaseName: 'main' })]
  routes['GET /overview'] = [{ ...project, deleting: false, deleteError: 'main: pg_dump failed' }]
  let page = open('/projects/web/settings')
  await screen.findByText(/works as before/)
  await userEvent.click(screen.getByRole('button', { name: 'Delete web' }))
  const dialog = within(screen.getByRole('dialog'))
  await dialog.findByText(/If a backup fails, nothing is deleted/)
  await userEvent.click(await dialog.findByRole('checkbox', { name: /Go on without the last backups/ }))
  expect(dialog.queryByText(/first, while everything goes on|nothing is deleted/)).toBeNull()
  expect(dialog.getByText(/written since the newest backup is lost/)).toBeTruthy()
  await userEvent.type(dialog.getByLabelText('Type web to confirm'), 'web')
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Without Backups' }))
  await waitFor(() => expect(urls).toEqual(['/api/projects/web?confirm=web&skipFinalBackup=true']))
  page.unmount()
  routes['GET /overview'] = [{ ...project, deleting: true, deleteError: 'deletion stopped at its databases' }]
  page = open('/projects/web/settings')
  expect(await screen.findByText(/There is no way back/)).toBeTruthy()
  expect(screen.queryByRole('button', { name: 'Delete web' })).toBeNull()
  await userEvent.click(screen.getByRole('button', { name: 'Go On Deleting' }))
  await waitFor(() => expect(urls[1]).toBe('/api/projects/web?confirm=web'))
})

const keptOne = backup({ id: 'bk_k', databaseName: 'main', projectName: 'shop', kind: 'final', remote: 'https://s3.test/x', version: '17' })
test('the backups of a deleted project are used in another one, or deleted', async () => {
  const bodies: Record<string, unknown>[] = []
  routes['GET /backups'] = [keptOne]
  routes['POST /projects/web/databases'] = (b: unknown) => { bodies.push(b as never); return Response.json({ ...main, notLinked: [] }, { status: 202 }) }
  open('/settings')
  await userEvent.click(await screen.findByRole('link', { name: 'Backups' }))
  await screen.findByRole('heading', { name: /main of shop, Postgres 17/ })
  expect(screen.getByText(/on this box and in the bucket/)).toBeTruthy()
  await accessible()
  await userEvent.click(screen.getByRole('button', { name: /^New database from the backup/ }))
  await userEvent.click(within(screen.getByRole('dialog')).getByRole('link', { name: 'Use It Here, in web' }))
  await screen.findByText('A backup loads only into the engine it came from.')
  expect(screen.getByRole('option', { name: /of the deleted project shop/ })).toBeTruthy()
  await userEvent.type(screen.getByRole('textbox', { name: 'Name' }), 'back')
  await userEvent.click(screen.getByRole('button', { name: 'Create Database' }))
  await waitFor(() => expect(bodies[0]).toMatchObject({ name: 'back', restoreFrom: 'bk_k' }))
})

test('without any backup, skipping the last one loses everything, and nothing is said to stay', async () => {
  routes['GET /projects/web/databases'] = [main]
  routes['GET /projects/web/backups'] = [backup({ id: 'bk_1', databaseName: 'main', status: 'failed' })]
  routes['GET /overview'] = [{ ...project, deleting: false, deleteError: 'main: pg_dump failed' }]
  open('/projects/web/settings')
  await userEvent.click(await screen.findByRole('button', { name: 'Delete web' }))
  const dialog = within(screen.getByRole('dialog'))
  await userEvent.click(await dialog.findByRole('checkbox', { name: /Go on without the last backups/ }))
  expect(await dialog.findByText(/There is no backup, so all data/)).toBeTruthy()
  expect(dialog.queryByText(/All its backups stay/)).toBeNull()
})

test('open settings find the backups a deletion leaves when it ends', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    routes['GET /backups'] = []
    open('/settings/backups')
    await screen.findByText(/^None\./)
    routes['GET /backups'] = [keptOne]
    await vi.advanceTimersByTimeAsync(5_000)
    expect(await screen.findByRole('link', { name: 'Backups' })).toBeTruthy()
    expect(screen.queryByText(/^None\./)).toBeNull()
  } finally { vi.useRealTimers() }
})

test('a kept backup has nowhere to go while every project is being deleted', async () => {
  routes['GET /backups'] = [keptOne]
  routes['GET /overview'] = [{ ...project, deleting: true }]
  open('/settings/backups')
  await userEvent.click(await screen.findByRole('button', { name: /^New database from/ }))
  expect(await screen.findByText(/This team has no project to put it in/)).toBeTruthy()
})

test('a bucket that cannot be reached: a copy may stay there, in plain words', async () => {
  const urls: string[] = []
  routes['GET /backups'] = [keptOne]
  const base = globalThis.fetch
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => {
    if (init.method !== 'DELETE') return base(url, init)
    urls.push(url)
    return Promise.resolve(url.includes('keepCopy') ? new Response(null, { status: 204 }) : Response.json({ error: 'delete the copy https://s3.test/x: no such host. Repeat with keepCopy=true to leave the copy in the bucket' }, { status: 502 }))
  })
  open('/settings/backups')
  await userEvent.click(await screen.findByRole('button', { name: /^Delete the backup/ }))
  const dialog = within(screen.getByRole('dialog'))
  expect(dialog.queryByRole('checkbox')).toBeNull()
  await userEvent.type(dialog.getByLabelText('Type main to confirm'), 'main')
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Backup' }))
  const box = await dialog.findByRole('checkbox', { name: /The bucket cannot be reached, so a copy may stay there/ })
  expect(dialog.queryByText(/keepCopy/)).toBeNull()
  await accessible()
  await userEvent.click(box)
  await userEvent.click(dialog.getByRole('button', { name: 'Delete Backup' }))
  await screen.findByText(/A copy may still be in the bucket/)
  expect(urls).toEqual(['/api/backups/bk_k', '/api/backups/bk_k?keepCopy=true'])
})

test('a member sees kept backups and who may use them; a team without any has no tab', async () => {
  asMember()
  routes['GET /backups'] = [keptOne]
  let page = open('/settings/backups')
  expect(await screen.findByRole('button', { name: /^New database from/ })).toHaveProperty('disabled', true)
  expect(screen.getByText(/use or delete one of these/)).toBeTruthy()
  page.unmount()
  page = open('/projects/web/new-database?from=bk_k')
  await screen.findByText(/Only an owner of this team can use the backup of a deleted project/)
  expect(screen.getByRole('button', { name: 'Create Database' })).toHaveProperty('disabled', true)
  page.unmount()
  routes['GET /backups'] = []
  open('/settings')
  await screen.findByRole('heading', { name: 'Members' })
  expect(screen.queryByRole('link', { name: 'Backups' })).toBeNull()
})

test('an owner adds a webhook, tests it and sees why it failed', async () => {
  const bodies: unknown[] = []
  routes['POST /alerts/webhooks'] = (b: unknown) => { bodies.push(b); return { id: 'wh_2', alreadyOpen: 2 } }
  routes['POST /alerts/webhooks/wh_1/test'] = () => Response.json({ error: 'the test did not arrive: it answered 404 Not Found: Unknown Webhook' }, { status: 502 })
  open('/settings/alerts')
  await userEvent.click(await screen.findByRole('button', { name: 'Send a test to Ops' }))
  await screen.findByText('The test did not arrive: it answered 404 Not Found: Unknown Webhook.')
  await userEvent.click(screen.getByRole('button', { name: 'Add Webhook' }))
  await userEvent.type(screen.getByLabelText('Webhook URL'), 'https://discord.com/api/webhooks/1/x')
  await userEvent.click(screen.getByLabelText('A cron run fails'))
  await accessible()
  await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Add Webhook' }))
  await screen.findByText(/2 problems were there before and will not be sent/)
  const kinds = ['deploy', 'app', 'database', 'backup', ...(me.teams[0]!.id === 'default' ? ['disk'] : [])]
  expect(bodies).toEqual([{ url: 'https://discord.com/api/webhooks/1/x', kinds, previews: false }])
})

test('a member sees the webhooks and can change none', async () => {
  routes['GET /me'] = { ...me, teams: [{ ...me.teams[0], role: 'member' }] }
  open('/settings/alerts')
  await screen.findByText('Ops')
  for (const name of ['Add Webhook', 'Send a test to Ops', 'Edit Ops', 'Remove Ops']) expect(screen.queryByRole('button', { name })).toBeNull()
})

test('a new address of another service gets its own format', async () => {
  const bodies: unknown[] = []
  routes['PATCH /alerts/webhooks/wh_1'] = (b: unknown) => { bodies.push(b); return { id: 'wh_1', alreadyOpen: 0 } }
  open('/settings/alerts')
  await userEvent.click(await screen.findByRole('button', { name: 'Edit Ops' }))
  await userEvent.type(screen.getByLabelText('New webhook URL'), 'https://hooks.slack.com/services/x')
  await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(bodies).toHaveLength(1))
  expect(bodies[0]).not.toHaveProperty('format') // hanrel picks it by the address
})
