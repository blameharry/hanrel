import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState, type ReactNode } from 'react'
import { Link, Redirect, useLocation } from 'wouter'
import { call, get, request } from '../api.ts'
import { CodeField } from '../app.tsx'
import { passkeysWork, withPasskey } from '../passkey.ts'
import { problem, useAction } from '../queries.ts'
import type { AuthState, Me } from '../types.ts'
import { Button, Field, Loaded, Mark, Problem, useTitle } from '../ui.tsx'

/** The lineup wall every signed out page stands against. */
function Wall({ title, look = 'ahead', children }: { title: string; look?: 'ahead' | 'down' | 'up'; children: ReactNode }) {
  useTitle(title)
  return (
    <div className="wall">
      <div className="lines" aria-hidden="true"><Mark size={380} look={look} /></div>
      <main><h1>{title}</h1>{children}</main>
    </div>
  )
}

/** Where to go after signing in: our own pages only. */
export function nextPage(search = location.search) {
  const next = new URLSearchParams(search).get('next') ?? '/'
  return /^\/(?![/\\])/.test(next) ? next : '/'
}

function useArrive() {
  const qc = useQueryClient()
  const [, go] = useLocation()
  return (me: Me, to = '/') => { qc.clear(); qc.setQueryData(['me'], me); go(to, { replace: true }) }
}

const useAuthState = () => useQuery({ queryKey: ['auth-state'], queryFn: get<AuthState>('/auth/state') })

/** Starts a trip to GitHub; GitHubReturn finishes it. */
export async function goToGitHub(why: 'login' | 'link', next: string) {
  const { url } = await call<{ url: string }>('POST', why === 'link' ? '/me/github/begin' : '/auth/github/begin')
  sessionStorage.setItem('github', JSON.stringify({ why, next }))
  location.assign(url)
}

export function LoginPage() {
  const state = useAuthState()
  const arrive = useArrive()
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [needCode, setNeedCode] = useState(() => new URLSearchParams(location.search).has('code'))
  const login = useAction(() => call<Me | { totp: true }>('POST', '/auth/login', { email, password }), {
    inline: true, onDone: (r) => ('totp' in r ? setNeedCode(true) : arrive(r, nextPage())),
  })
  const key = useAction(() => withPasskey<Me>('/auth/passkey'), { inline: true, onDone: (m) => arrive(m, nextPage()) })
  const github = useAction(() => goToGitHub('login', nextPage()), { inline: true })
  if (state.data?.setup) return <Redirect to="/setup" />
  if (needCode) return <CodeStep back={() => setNeedCode(false)} />
  return (
    <Wall title="Sign in to hanrel" look={login.error ? 'up' : password ? 'down' : 'ahead'}>
      <form onSubmit={(e) => { e.preventDefault(); login.mutate() }}>
        <Problem>{problem(login.error) || problem(key.error) || problem(github.error)}</Problem>
        <Field label="Email" type="email" name="email" autoComplete="username webauthn" spellCheck={false} required value={email} onChange={(e) => setEmail(e.target.value)} />
        <Field label="Password" type="password" name="password" autoComplete="current-password" required value={password} onChange={(e) => setPassword(e.target.value)} />
        <Button kind="main" type="submit" busy={login.isPending}>Sign In</Button>
      </form>
      {(passkeysWork() || state.data?.github) && <div className="or">or</div>}
      <div className="stack">
        {passkeysWork() && <Button busy={key.isPending} onClick={() => key.mutate()}>Use a Passkey</Button>}
        {state.data?.github && <Button busy={github.isPending} onClick={() => github.mutate()}>Continue with GitHub</Button>}
      </div>
      <p className="note">Locked out? The owner of this box can make you a reset link.</p>
    </Wall>
  )
}

function CodeStep({ back }: { back: () => void }) {
  const arrive = useArrive()
  const [code, setCode] = useState('')
  const check = useAction(() => call<Me>('POST', '/auth/login/totp', { code }), { inline: true, onDone: (m) => arrive(m, nextPage()) })
  return (
    <Wall title="Enter your code" look="down">
      <form onSubmit={(e) => { e.preventDefault(); check.mutate() }}>
        <Problem>{problem(check.error)}</Problem>
        <CodeField value={code} onChange={setCode} />
        <Button kind="main" type="submit" busy={check.isPending}>Sign In</Button>
        <Button kind="quiet" onClick={back}>Start again</Button>
      </form>
    </Wall>
  )
}

function NewPassword({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  return <Field label="Password" type="password" name="new-password" autoComplete="new-password" minLength={12} maxLength={1024} required hint="At least 12 characters. A few random words work well." value={value} onChange={(e) => onChange(e.target.value)} />
}

export function SetupPage() {
  const state = useAuthState()
  const arrive = useArrive()
  const [f, set] = useState({ token: '', name: '', email: '', password: '' })
  const setup = useAction(async () => {
    // The one request that carries a token: the session it starts replaces it.
    const { token, ...body } = f
    const r = await fetch('/api/setup', { method: 'POST', headers: { Authorization: `Bearer ${token.trim()}`, 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
    const out = await r.json() as Me & { error?: string }
    if (!r.ok) throw new Error(r.status === 401 ? 'That admin token is wrong or has expired.' : out.error)
    return out
  }, { inline: true, onDone: (m) => arrive(m) })
  if (state.data && !state.data.setup) return <Redirect to="/login" />
  return (
    <Wall title="Set up this box" look={setup.error ? 'up' : 'ahead'}>
      <p>You are the first one here, so you become its owner. The admin token proves the box is yours.</p>
      <form onSubmit={(e) => { e.preventDefault(); setup.mutate() }}>
        <Problem>{problem(setup.error)}</Problem>
        <Field label="Admin token" type="password" name="token" autoComplete="off" spellCheck={false} required hint={<>Do not have one? Run <code>hanrel token bootstrap</code> on the box.</>} value={f.token} onChange={(e) => set({ ...f, token: e.target.value })} />
        <Field label="Your name" name="name" autoComplete="name" maxLength={100} required value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} />
        <Field label="Email" type="email" name="email" autoComplete="username" spellCheck={false} required value={f.email} onChange={(e) => set({ ...f, email: e.target.value })} />
        <NewPassword value={f.password} onChange={(password) => set({ ...f, password })} />
        <Button kind="main" type="submit" busy={setup.isPending}>Create Owner Account</Button>
      </form>
    </Wall>
  )
}

/** The one-time token in the fragment. It never leaves the page except to the API. */
const useLinkToken = () => useState(() => location.hash.slice(1))[0]

const useLink = <T,>(path: string, token: string) => useQuery({
  queryKey: [path, token], queryFn: () => call<T>('POST', path, { token }), retry: false, staleTime: Infinity, refetchOnWindowFocus: false,
})

/** An invite survives a trip to the sign in page, for people who have an account. */
const inviteToken = () => location.hash.slice(1) || sessionStorage.getItem('invite') || ''

export function InvitePage() {
  const [token] = useState(inviteToken)
  const arrive = useArrive()
  const [, go] = useLocation()
  const link = useLink<{ team: string; email: string; role: string }>('/auth/invite', token)
  // Who is signed in here, if anyone. Being signed out is a normal answer.
  const me = useQuery({ queryKey: ['invite-me'], queryFn: () => fetch('/api/me').then((r) => (r.ok ? r.json() as Promise<Me> : null)), staleTime: 0 })
  const [name, setName] = useState('')
  const [password, setPassword] = useState('')
  const accept = useAction(() => call<Me>('POST', '/auth/invite/accept', { token, name, password }), {
    inline: true, onDone: (m) => { sessionStorage.removeItem('invite'); arrive(m) },
  })
  const signIn = () => { sessionStorage.setItem('invite', token); go('/login?next=/invite') }
  return (
    <Wall title={link.data ? `Join ${link.data.team}` : 'Your invite'} look={link.error ? 'up' : 'ahead'}>
      <Loaded q={link} rows={2}>{(i) => {
        const already = me.data?.user.email === i.email
        return (
          <form onSubmit={(e) => { e.preventDefault(); accept.mutate() }}>
            <p>You are invited as {i.role === 'owner' ? 'an owner' : 'a member'}, for <strong translate="no">{i.email}</strong>.</p>
            <Problem>{problem(accept.error)}</Problem>
            {!already && <>
              <Field label="Your name" name="name" autoComplete="name" maxLength={100} required value={name} onChange={(e) => setName(e.target.value)} />
              <input type="text" name="username" autoComplete="username" value={i.email} readOnly hidden />
              <NewPassword value={password} onChange={setPassword} />
            </>}
            <Button kind="main" type="submit" busy={accept.isPending}>Join {i.team}</Button>
            {!already && <Button kind="quiet" onClick={signIn}>I already have an account here</Button>}
          </form>
        )
      }}</Loaded>
    </Wall>
  )
}

export function ResetPage() {
  const token = useLinkToken()
  const [, go] = useLocation()
  const link = useLink<{ email: string }>('/auth/reset', token)
  const [password, setPassword] = useState('')
  const reset = useAction(() => call('POST', '/auth/reset/accept', { token, password }), { inline: true, done: 'Password changed. Sign in with it.', onDone: () => go('/login', { replace: true }) })
  return (
    <Wall title="Choose a new password" look={link.error ? 'up' : 'down'}>
      <Loaded q={link} rows={2}>{(r) => (
        <form onSubmit={(e) => { e.preventDefault(); reset.mutate() }}>
          <p>For <strong translate="no">{r.email}</strong>. This signs you out everywhere and removes your authenticator app, passkeys and GitHub link, so add them again after.</p>
          <Problem>{problem(reset.error)}</Problem>
          <input type="text" name="username" autoComplete="username" value={r.email} readOnly hidden />
          <NewPassword value={password} onChange={setPassword} />
          <Button kind="main" type="submit" busy={reset.isPending}>Change Password</Button>
        </form>
      )}</Loaded>
    </Wall>
  )
}

let returned = '' // the code is single use: never send it twice

/** Where GitHub sends the browser back. It posts the code to our own API. */
export function GitHubReturn() {
  const arrive = useArrive()
  const [, go] = useLocation()
  const [error, setError] = useState('')
  useEffect(() => {
    const q = new URLSearchParams(location.search)
    const code = q.get('code') ?? ''
    if (code && code === returned) return
    returned = code
    history.replaceState(null, '', location.pathname)
    const { why, next } = JSON.parse(sessionStorage.getItem('github') ?? '{"why":"login","next":"/"}') as { why: string; next: string }
    sessionStorage.removeItem('github')
    if (!code) { setError(q.get('error') === 'access_denied' ? 'You cancelled at GitHub.' : 'GitHub sent no answer. Start again.'); return }
    const body = { code, state: q.get('state') ?? '' }
    request('POST', why === 'link' ? '/me/github' : '/auth/github', { body }).then(async (r) => {
      if (why === 'link') { go('/account', { replace: true }); return }
      const out = await r.json() as Me | { totp: true }
      if ('totp' in out) go(`/login?code&next=${encodeURIComponent(next)}`, { replace: true })
      else arrive(out, nextPage(`?next=${encodeURIComponent(next)}`))
    }).catch((e: Error) => setError(e.message))
  }, []) // eslint-disable-line react-hooks/exhaustive-deps
  return (
    <Wall title={error ? 'GitHub sign in did not finish' : 'Finishing with GitHub…'} look={error ? 'up' : 'down'}>
      <Problem>{error}</Problem>
      {error && <Link className="button" href="/login">Back to Sign In</Link>}
    </Wall>
  )
}
