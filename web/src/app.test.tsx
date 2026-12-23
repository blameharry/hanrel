import { QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import axe from 'axe-core'
import { beforeEach, expect, test, vi } from 'vitest'
import { App } from './app.tsx'
import { makeClient } from './queries.ts'
import type { Deploy } from './types.ts'

const user = { id: 'u_1', email: 'olive@acme.dev', name: 'Olive', totp: false, githubLogin: '' }
const me = { user, teams: [{ id: 'default', name: 'Acme', role: 'owner' }] }
const deploy = (id: string, o: Partial<Deploy>): Deploy => ({ id, projectId: 'p', serviceId: 's', ref: 'main', commit: `${id}aaaaaaaaaa`, status: 'superseded', error: '', createdAt: '2026-12-23T10:00:00Z', builtAt: '2026-12-23T10:00:12Z', finishedAt: '2026-12-23T10:00:14Z', previewId: '', url: 'https://web.acme.dev', canRollback: true, ...o })
const live = deploy('d1', { status: 'live', canRollback: false })
const service = { id: 's', name: 'web', type: 'web', host: 'web', primary: true, managedBy: '', url: 'https://web.acme.dev', live, latest: live }
const api = { id: 's2', name: 'api', type: 'worker', host: '', primary: false, managedBy: 'blueprint', url: '', live: null, latest: null }
const project = { services: [service], id: 'p', name: 'web', repoUrl: 'https://github.com/acme/web', branch: 'main', port: 3000, privateEgress: false, githubRepoId: 1, githubRepo: 'acme/web', forkPreviewEnv: false, createdAt: '2026-12-23T10:00:00Z', url: 'https://web.acme.dev', live, latest: live }

type Route = unknown | ((body: unknown) => unknown)
let routes: Record<string, Route>
let sent: string[]

beforeEach(() => {
  sent = []
  routes = {
    'GET /auth/state': { setup: false, github: true }, 'GET /me': me, 'GET /overview': [project], 'GET /me/passkeys': [],
    'GET /box': { baseDomain: 'acme.dev', previewDomain: 'acme.dev', boxOwner: true, githubPoll: false, dns: false, github: { slug: 'h', installUrl: 'https://github.com/apps/h/installations/new' } },
    'GET /projects/web/deploys': [live, deploy('d2', {}), deploy('d3', { status: 'failed', error: 'build failed', builtAt: null, canRollback: false }), deploy('d4', { status: 'live', previewId: 'pv', ref: 'redesign', canRollback: false })],
    'GET /projects/web/services/web/env': [{ key: 'API_KEY', environment: 'production' }], 'GET /members': [{ ...user, role: 'owner', joinedAt: '2026-12-23T10:00:00Z' }], 'GET /invites': [],
    'GET /projects/web/previews': [{ id: 'pv', branch: 'redesign', url: 'https://web-git-redesign.acme.dev', state: 'active', pr: 0, openPrs: [12], fork: false, headSha: 'abc', lastPushAt: '2026-12-23T10:00:00Z' }],
    'GET /tokens': [{ id: 't_1', name: 'CI', projectId: '', actions: ['deploys:create'], userName: 'Olive', createdAt: null, expiresAt: '2027-03-01T00:00:00Z' }],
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
  ['/projects/web/settings', 'Production branch'], ['/projects/web/deploys/d3', 'The build failed'], ['/settings', 'olive@acme.dev'], ['/settings/tokens', 'CI'], ['/settings/audit', 'Signed in'],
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
  expect(screen.getByText('No public address')).toBeTruthy()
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
