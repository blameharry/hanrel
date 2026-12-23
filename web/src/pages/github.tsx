import { useEffect, useRef, useState } from 'react'
import { useLocation } from 'wouter'
import { call } from '../api.ts'
import { useAction, useBox } from '../queries.ts'
import { Button, Empty, External, Field, Loaded, Mark, Problem } from '../ui.tsx'

/** Creates the box's GitHub App: hanrel writes the manifest, GitHub shows it for one click. */
export function ConnectGitHub() {
  const [org, setOrg] = useState('')
  const start = useAction(async () => {
    const back = `${location.origin}/settings/github`
    const manifest = await call<object>('GET', `/github/manifest?redirect=${encodeURIComponent(back)}`)
    const state = Array.from(crypto.getRandomValues(new Uint8Array(32)), (b) => b.toString(16).padStart(2, '0')).join('')
    sessionStorage.setItem('github-app', state)
    const form = document.createElement('form')
    form.method = 'post'
    form.action = `https://github.com/${org ? `organizations/${encodeURIComponent(org)}/` : ''}settings/apps/new?state=${state}`
    const input = document.createElement('input')
    input.type = 'hidden'
    input.name = 'manifest'
    input.value = JSON.stringify(manifest)
    form.append(input)
    document.body.append(form)
    form.submit()
  })
  return (
    <div className="empty">
      <Mark size={56} />
      <h2>Connect GitHub</h2>
      <p>This box gets its own private GitHub App. Pushes deploy, branches get previews, and pull requests get a comment with the link. No tokens to copy.</p>
      <form className="narrow" onSubmit={(e) => { e.preventDefault(); start.mutate() }}>
        <Field label="Organization (optional)" name="org" autoComplete="off" spellCheck={false} pattern="[A-Za-z0-9\-]{1,39}" value={org} onChange={(e) => setOrg(e.target.value.trim())} hint="Leave empty to create it under your own account." />
        <div><Button kind="main" type="submit" busy={start.isPending}>Continue on GitHub</Button></div>
      </form>
    </div>
  )
}

let returned = '' // the manifest code is single use

export function GitHubSettings() {
  const box = useBox()
  const [, go] = useLocation()
  const [error, setError] = useState('')
  const save = useAction((code: string) => call<{ installUrl: string }>('POST', '/github/app', { code }), {
    refresh: ['box', 'repos'], done: 'GitHub is connected. Now choose which repos it covers.',
  })
  const finish = useRef(save.mutate)
  useEffect(() => {
    const q = new URLSearchParams(location.search)
    const code = q.get('code')
    if (!code || code === returned) return
    returned = code
    go('/settings/github', { replace: true })
    // Both must be there: a link with no state must not pass when none is stored.
    const expected = sessionStorage.getItem('github-app')
    if (!expected || q.get('state') !== expected) { setError('GitHub’s answer does not belong to this browser. Start again.'); return }
    sessionStorage.removeItem('github-app')
    finish.current(code)
  }, [go])
  if (save.isPending) return <Empty title="Finishing with GitHub…" />
  return (
    <>
      <Problem>{error}</Problem>
      <Loaded q={box}>{(b) => b.github
        ? (
          <div className="stack narrow">
            <p>Connected as the GitHub App <strong translate="no">{b.github.slug}</strong>. {b.githubPoll ? 'GitHub cannot reach this box, so hanrel checks for pushes every few seconds.' : 'GitHub tells this box about every push.'}</p>
            <p><External href={b.github.installUrl}>Choose which repos it covers</External></p>
          </div>
        )
        : b.boxOwner ? <ConnectGitHub /> : <p>GitHub is not connected. The owner of this box can do it here.</p>}</Loaded>
    </>
  )
}
