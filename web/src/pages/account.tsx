import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { call, enc, get } from '../api.ts'
import { CodeField } from '../app.tsx'
import { addPasskey, passkeysWork } from '../passkey.ts'
import { problem, useAction, usePasskeys } from '../queries.ts'
import type { AuthState, Me } from '../types.ts'
import { Ago, Button, Confirm, Copy, Dialog, Field, Loaded, Problem, Section, useTitle } from '../ui.tsx'
import { goToGitHub } from './auth.tsx'

export function AccountPage({ me }: { me: Me }) {
  useTitle('Account')
  return (
    <>
      <div className="head"><h1>{me.user.name}</h1><p className="muted" translate="no">{me.user.email}</p></div>
      <Passkeys />
      <Authenticator on={me.user.totp} />
      <GitHubLink login={me.user.githubLogin} />
      <Password />
      <Sessions />
    </>
  )
}

function Passkeys() {
  const q = usePasskeys()
  const [name, setName] = useState('')
  const [adding, setAdding] = useState(false)
  const add = useAction(() => addPasskey(name), { inline: true, refresh: ['passkeys'], done: 'Passkey added.', onDone: () => { setAdding(false); setName('') } })
  const remove = useAction((id: string) => call('DELETE', `/me/passkeys/${enc(id)}`), { refresh: ['passkeys'], done: 'Passkey removed.' })
  return (
    <Section title="Passkeys" side={passkeysWork() && <Button onClick={() => setAdding(true)}>Add a Passkey</Button>}>
      <Loaded q={q} rows={1}>{(list) => list.length
        ? <ul className="ledger people">{list.map((k) => <li key={k.id}><div><p>{k.name}</p><p className="muted">{k.usedAt ? <>Last used <Ago at={k.usedAt} /></> : 'Not used yet'}</p></div><div className="end"><Button busy={remove.isPending} onClick={() => remove.mutate(k.id)} aria-label={`Remove the passkey ${k.name}`}>Remove</Button></div></li>)}</ul>
        : <p>Sign in with your fingerprint, face or device PIN. Faster than a password, and it cannot be phished.</p>}</Loaded>
      <Dialog title="Add a passkey" open={adding} onClose={() => setAdding(false)}>
        <form onSubmit={(e) => { e.preventDefault(); add.mutate() }}>
          <Problem>{problem(add.error)}</Problem>
          <Field label="Name it" name="passkey-name" autoComplete="off" required autoFocus maxLength={100} placeholder="Work laptop…" value={name} onChange={(e) => setName(e.target.value)} />
          <div className="actions"><Button onClick={() => setAdding(false)}>Cancel</Button><Button kind="main" type="submit" busy={add.isPending}>Continue</Button></div>
        </form>
      </Dialog>
    </Section>
  )
}

function Authenticator({ on }: { on: boolean }) {
  const [code, setCode] = useState('')
  const [removing, setRemoving] = useState(false)
  const begin = useAction(() => call<{ secret: string; qr: string }>('POST', '/me/totp'))
  const confirm = useAction(() => call('POST', '/me/totp/confirm', { code }), { inline: true, refresh: ['me'], done: 'Authenticator app added.', onDone: () => { begin.reset(); setCode('') } })
  const off = useAction(() => call('DELETE', '/me/totp'), { refresh: ['me'], done: 'Authenticator app removed.', onDone: () => setRemoving(false) })
  return (
    <Section title="Authenticator app" side={on ? <Button onClick={() => setRemoving(true)}>Remove</Button> : <Button busy={begin.isPending} onClick={() => begin.mutate()}>Set Up</Button>}>
      <p>{on ? 'On. Signing in with a password or GitHub also asks for a code.' : 'Asks for a code from your phone after your password or GitHub.'}</p>
      <Dialog title="Set up your authenticator app" open={!!begin.data} onClose={() => begin.reset()}>
        {begin.data && <form onSubmit={(e) => { e.preventDefault(); confirm.mutate() }}>
          <p>Scan this with an app like 1Password, Google Authenticator or Aegis.</p>
          <div className="row"><img className="qr" src={begin.data.qr} width={200} height={200} alt="QR code for your authenticator app" /></div>
          <div className="row"><span className="muted">Or type it in:</span><code translate="no" style={{ overflowWrap: 'anywhere' }}>{begin.data.secret}</code><Copy text={begin.data.secret} /></div>
          <Problem>{problem(confirm.error)}</Problem>
          <CodeField value={code} onChange={setCode} />
          <div className="actions"><Button onClick={() => begin.reset()}>Cancel</Button><Button kind="main" type="submit" busy={confirm.isPending}>Turn On</Button></div>
        </form>}
      </Dialog>
      {removing && <Confirm title="Remove your authenticator app?" action="Remove App" busy={off.isPending} onConfirm={() => off.mutate()} onClose={() => setRemoving(false)}><p>Your password or GitHub alone will be enough to sign in.</p></Confirm>}
    </Section>
  )
}

function GitHubLink({ login }: { login: string }) {
  const state = useQuery({ queryKey: ['auth-state'], queryFn: get<AuthState>('/auth/state') })
  const link = useAction(() => goToGitHub('link', '/account'))
  const unlink = useAction(() => call('DELETE', '/me/github'), { refresh: ['me'], done: 'GitHub unlinked.' })
  if (!login && !state.data?.github) return null
  return (
    <Section title="GitHub" side={login ? <Button busy={unlink.isPending} onClick={() => unlink.mutate()}>Unlink</Button> : <Button busy={link.isPending} onClick={() => link.mutate()}>Link GitHub</Button>}>
      <p>{login ? <>You can sign in as <strong translate="no">{login}</strong>.</> : 'Link your GitHub account to sign in with it.'}</p>
    </Section>
  )
}

function Password() {
  const [password, setPassword] = useState('')
  const change = useAction(() => call('PUT', '/me/password', { password }), { inline: true, done: 'Password changed. Your other sessions are signed out.', onDone: () => setPassword('') })
  return (
    <Section title="Password">
      <form className="narrow" onSubmit={(e) => { e.preventDefault(); change.mutate() }}>
        <Problem>{problem(change.error)}</Problem>
        <Field label="New password" type="password" name="new-password" autoComplete="new-password" required minLength={12} maxLength={1024} hint="At least 12 characters." value={password} onChange={(e) => setPassword(e.target.value)} />
        <div><Button type="submit" busy={change.isPending}>Change Password</Button></div>
      </form>
    </Section>
  )
}

function Sessions() {
  const end = useAction(() => call('DELETE', '/me/sessions'), { done: 'Every other session is signed out.' })
  return <Section title="Other sessions" side={<Button busy={end.isPending} onClick={() => end.mutate()}>Sign Out Everywhere Else</Button>}><p>Left yourself signed in on another computer? End those sessions from here.</p></Section>
}
