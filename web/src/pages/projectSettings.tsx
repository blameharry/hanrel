import { useState } from 'react'
import { call, enc } from '../api.ts'
import { useAction } from '../queries.ts'
import type { Overview, Project } from '../types.ts'
import { Button, Confirm, External, Section, useTitle } from '../ui.tsx'

export function ProjectSettings({ project: p }: { project: Overview }) {
  useTitle(`Settings · ${p.name}`)
  const [asking, setAsking] = useState<'privateEgress' | 'forkPreviewEnv' | null>(null)
  const save = useAction((change: Partial<Pick<Project, 'privateEgress' | 'forkPreviewEnv'>>) => call('PATCH', `/projects/${enc(p.name)}`, change), { refresh: ['overview'], done: 'Saved.', onDone: () => setAsking(null) })
  const repo = p.repoUrl.replace(/^https:\/\/(github\.com\/)?/, '').replace(/\.git$/, '')
  const link = useAction(() => call('PUT', `/projects/${enc(p.name)}/github`, { repo }), { refresh: ['overview', 'repos'], done: 'Linked. The next push deploys.' })
  // Turning either on opens something up, so it asks. Turning it off does not.
  const flip = (k: 'privateEgress' | 'forkPreviewEnv') => (p[k] ? save.mutate({ [k]: false }) : setAsking(k))
  return (
    <>
      <Section title="Source">
        <ul className="ledger plain-rows">
          <li><div><p>Repository</p><p className="muted clip">{p.githubRepoId ? 'Linked: pushes deploy on their own' : 'Not linked to GitHub, so it deploys only when you ask'}</p></div>
            <div className="end"><External href={p.repoUrl}><span translate="no">{repo}</span></External>{!p.githubRepoId && p.repoUrl.startsWith('https://github.com/') && <Button busy={link.isPending} onClick={() => link.mutate()}>Link to GitHub</Button>}</div></li>
          <li><p>Production branch</p><code>{p.branch}</code></li>
          <li><p>Port</p><code>{p.port}</code></li>
        </ul>
      </Section>
      <Section title="Access">
        <div className="stack">
          <label className="check"><input type="checkbox" checked={p.privateEgress} disabled={save.isPending} onChange={() => flip('privateEgress')} /><span><strong>Let the app reach private networks</strong><br /><span className="muted">Off, it reaches only the public internet. Previews and builds never get this.</span></span></label>
          <label className="check"><input type="checkbox" checked={p.forkPreviewEnv} disabled={save.isPending} onChange={() => flip('forkPreviewEnv')} /><span><strong>Give fork previews the preview variables</strong><br /><span className="muted">Off, approved pull requests from forks run without any.</span></span></label>
        </div>
      </Section>
      {asking && <Confirm title={asking === 'privateEgress' ? 'Open private networks?' : 'Share preview variables with forks?'} action="Turn On" busy={save.isPending} onClose={() => setAsking(null)} onConfirm={() => save.mutate({ [asking]: true })}>
        <p>{asking === 'privateEgress' ? `Anything that runs in ${p.name} will be able to connect to machines on your private network. Cloud metadata stays blocked.` : 'Code from outside your team will be able to read every preview variable of this project, once someone approves it.'}</p>
      </Confirm>}
    </>
  )
}
