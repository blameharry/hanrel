import { previewName } from '../format.ts'
import { useState, type ReactNode } from 'react'
import { Link, useLocation } from 'wouter'
import { call, enc } from '../api.ts'
import { fieldProblem, problem, useAction, useBackups, useDatabases, useDomains, useOwner, usePreviews, usePutProject } from '../queries.ts'
import type { Overview, Project } from '../types.ts'
import { Button, Confirm, Dialog, External, Field, Problem, Section, useTitle } from '../ui.tsx'
import { Irreversible } from './backups.tsx'
import { OwnerOnly } from './databases.tsx'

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
      <DeleteProject project={p} />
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

/** Names a few, and says how many more. undefined: they could not be listed. */
const named = (list: string[] | undefined): ReactNode => {
  if (!list) return <span className="bad">could not be listed</span>
  const shown = list.length > 6 ? [...list.slice(0, 5), `${list.length - 5} more`] : list
  return <span translate="no">{new Intl.ListFormat('en').format(shown)}</span>
}

export const deleteProject = (p: Overview, skip = false) => call<Project | undefined>('DELETE', `/projects/${enc(p.name)}?confirm=${enc(p.name)}${skip ? '&skipFinalBackup=true' : ''}`)

function DeleteProject({ project: p }: { project: Overview }) {
  const [asking, setAsking] = useState(false)
  const failed = !!p.deleteError
  if (p.deleting) return null // the notice at the top has it
  return (
    <Section title="Delete this project">
      <p style={{ marginBottom: 12 }}>It goes with everything in it, for good. The repository is not touched.</p>
      <OwnerOnly>{(owner) => <Button kind="danger" disabled={!owner} onClick={() => setAsking(true)}>Delete {p.name}</Button>}</OwnerOnly>
      {asking && <DeleteDialog project={p} failed={failed} close={() => setAsking(false)} />}
    </Section>
  )
}

function DeleteDialog({ project: p, failed, close }: { project: Overview; failed: boolean; close: () => void }) {
  const [, go] = useLocation()
  const put = usePutProject()
  const [skip, setSkip] = useState(false)
  const previews = usePreviews(p.name)
  const domains = useDomains(p.name)
  const databases = useDatabases(p.name)
  const backups = useBackups(p.name)
  const all = [previews, domains, databases, backups]
  const loading = all.some((q) => !q.data && !q.error)
  const disks = p.services.filter((s) => s.config.diskPath).map((s) => s.name)
  const rows: [string, string[] | undefined][] = [
    ['Services', p.services.map((s) => s.name)], ['Disks, with their files, of', disks], ['Databases, with their data', databases.data?.map((d) => d.name)],
    ['Previews of', previews.data?.filter((v) => v.state !== 'closed').map((v) => previewName(v.branch))], ['Domains', domains.data?.map((d) => d.host)],
  ]
  const data = !databases.data || databases.data.length > 0
  const stored = !backups.data || backups.data.some((b) => b.status === 'done')
  const kept = (data && !skip) || stored
  const remove = useAction(() => deleteProject(p, skip), {
    inline: true, refresh: ['overview', 'kept'], done: data && !skip ? `Deleting ${p.name}. Its databases are backed up first.` : `Deleting ${p.name}.`, onDone: (x) => { if (x) put(x); close(); go('/') },
  })
  return (
    <Irreversible title={`Delete ${p.name}?`} name={p.name} action={skip ? 'Delete Without Backups' : 'Delete Project'} busy={remove.isPending || loading} error={remove.error} onClose={close} onConfirm={() => remove.mutate()}>
      <div className="stack">
        <p>This is deleted, and cannot be brought back:</p>
        <ul className="goes">
          {rows.filter(([, list]) => !list || list.length).map(([what, list]) => <li key={what}>{what}: {loading && !list ? '…' : named(list)}</li>)}
          <li>Its variables, deploys and logs, and the API tokens made only for it</li>
        </ul>
        {data && !skip && <p>hanrel backs up {databases.data?.length === 1 ? 'the database' : 'the databases'} first, while everything goes on running. What is written after that is lost. If a backup fails, nothing is deleted.</p>}
        {data && skip && <p><strong>hanrel makes no backup first.</strong> {stored ? 'What was written since the newest backup is lost, and everything in a database that has none.' : 'There is no backup, so all data in its databases is lost.'}</p>}
        {kept && <p><strong>All its backups stay</strong>, on this box and in the bucket if there is one, until an owner deletes them. You find them in the team’s <Link href="/settings/backups">Settings, under Backups</Link>.</p>}
        <p>The audit log stays too. The name, the addresses and the repository can be used again once it is gone.</p>
        {failed && data && <label className="check"><input type="checkbox" checked={skip} onChange={(e) => setSkip(e.target.checked)} /><span>Go on without the last backups<br /><span className="muted">Then only the backups that are there already are left.</span></span></label>}
      </div>
    </Irreversible>
  )
}
