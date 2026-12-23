import { useState } from 'react'
import { call, enc } from '../api.ts'
import { fieldProblem, problem, useAction, useOwner, usePutProject } from '../queries.ts'
import type { Overview, Project } from '../types.ts'
import { Button, Confirm, Dialog, External, Field, Problem, Section, useTitle } from '../ui.tsx'

export function ProjectSettings({ project: p }: { project: Overview }) {
  useTitle(`Settings · ${p.name}`)
  const owner = useOwner()
  const [branching, setBranching] = useState(false)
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
          <li><div><p>Production branch</p>{!owner && <p className="note">Only an owner of this team can change it.</p>}</div><div className="end"><code translate="no">{p.branch}</code><Button disabled={!owner} onClick={() => setBranching(true)}>Change Branch</Button></div></li>
          <li><p>Port</p><code>{p.port}</code></li>
        </ul>
      </Section>
      <Section title="Access">
        <div className="stack">
          <label className="check"><input type="checkbox" checked={p.privateEgress} disabled={save.isPending} onChange={() => flip('privateEgress')} /><span><strong>Let the app reach private networks</strong><br /><span className="muted">Off, it reaches only the public internet. Previews and builds never get this.</span></span></label>
          <label className="check"><input type="checkbox" checked={p.forkPreviewEnv} disabled={save.isPending} onChange={() => flip('forkPreviewEnv')} /><span><strong>Give fork previews the preview variables</strong><br /><span className="muted">Off, approved pull requests from forks run without any.</span></span></label>
        </div>
      </Section>
      <Dialog title="Change the production branch" open={branching} onClose={() => setBranching(false)}>{branching && <BranchForm project={p} close={() => setBranching(false)} />}</Dialog>
      {asking && <Confirm title={asking === 'privateEgress' ? 'Open private networks?' : 'Share preview variables with forks?'} action="Turn On" busy={save.isPending} onClose={() => setAsking(null)} onConfirm={() => save.mutate({ [asking]: true })}>
        <p>{asking === 'privateEgress' ? `Anything that runs in ${p.name} will be able to connect to machines on your private network. Cloud metadata stays blocked.` : 'Code from outside your team will be able to read every preview variable of this project, once someone approves it.'}</p>
      </Confirm>}
    </>
  )
}

function BranchForm({ project: p, close }: { project: Overview; close: () => void }) {
  const put = usePutProject()
  const [typed, setTyped] = useState('')
  const branch = typed.trim()
  const change = useAction(() => call<Project>('PATCH', `/projects/${enc(p.name)}`, { branch }), {
    inline: true, refresh: ['overview', 'previews'], done: `${branch} is the production branch now. Deploy it when you are ready.`, onDone: (x) => { put(x); close() },
  })
  const refusal = fieldProblem(change.error, ['branch'])
  return (
    <form onSubmit={(e) => { e.preventDefault(); change.mutate() }}>
      <p>Production goes on running what it runs now. The next deploy, and every push to the new branch, puts that branch’s code live, with production’s variables and its own <code>hanrel.yaml</code>.</p>
      <p>If the new branch has a preview, it closes. <strong translate="no">{p.branch}</strong> gets a preview at its next push, like every other branch.</p>
      <Problem>{!refusal && problem(change.error)}</Problem>
      <Field label="New production branch" name="branch" className="mono" autoComplete="off" autoCapitalize="none" spellCheck={false} autoFocus required maxLength={255} placeholder={p.branch} value={typed} onChange={(e) => { change.reset(); setTyped(e.target.value) }} error={refusal?.text}
        hint={p.githubRepoId ? undefined : 'This project is not linked to GitHub, so hanrel cannot check that the branch exists. If it does not, the next deploy fails.'} />
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={change.isPending} disabled={!branch || branch === p.branch}>Change Branch</Button></div>
    </form>
  )
}
