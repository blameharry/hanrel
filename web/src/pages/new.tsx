import { useState } from 'react'
import { useLocation } from 'wouter'
import { call } from '../api.ts'
import { projectName } from '../format.ts'
import { problem, useAction, useBox, useRepos } from '../queries.ts'
import type { Box, Deploy, Repo } from '../types.ts'
import { Button, Dialog, Empty, External, Field, Loaded, Problem, useTitle } from '../ui.tsx'
import { ConnectGitHub } from './github.tsx'

export function NewPage() {
  useTitle('New project')
  const box = useBox()
  return (
    <>
      <div className="head"><h1>New project</h1></div>
      <Loaded q={box} rows={5}>{(b) => b.github
        ? <Picker box={b} />
        : b.boxOwner
          ? <ConnectGitHub />
          : <Empty title="GitHub is not connected"><p>The owner of this box connects it once, in Settings. Then you can pick a repo here.</p></Empty>}</Loaded>
    </>
  )
}

function Picker({ box }: { box: Box }) {
  const repos = useRepos(true)
  const [text, setText] = useState('')
  const [chosen, setChosen] = useState<Repo | null>(null)
  const install = box.github!.installUrl
  return (
    <>
      <Loaded q={repos} rows={6}>{(all) => {
        const found = all.filter((r) => r.repo.toLowerCase().includes(text.trim().toLowerCase()))
        if (!all.length) return <Empty title="No repos yet"><p>Install the GitHub App on the repos you want to deploy, then come back: this page updates itself.</p><External href={install}>Choose repos on GitHub</External></Empty>
        return (
          <div className="stack">
            <Field label="Find a repo" type="search" name="repo" autoComplete="off" spellCheck={false} placeholder="acme/website…" value={text} onChange={(e) => setText(e.target.value)} hint={<>Not listed? <External href={install}>Give hanrel access to more repos</External></>} />
            <ul className="ledger plain-rows">
              {found.slice(0, 100).map((r) => (
                <li key={r.repo}>
                  <div className="row"><strong className="clip" translate="no">{r.repo}</strong>{r.private && <span className="pill">Private</span>}</div>
                  <div className="end">{r.project ? <span className="muted">Deployed as {r.project}</span> : <Button onClick={() => setChosen(r)} aria-label={`Deploy ${r.repo}`}>Deploy</Button>}</div>
                </li>
              ))}
            </ul>
            <p className="note" role="status">{found.length > 100 ? `Showing 100 of ${found.length}. Type to narrow it down.` : !found.length && `No repo matches “${text}”.`}</p>
          </div>
        )
      }}</Loaded>
      <Dialog title={`Deploy ${chosen?.repo ?? ''}`} open={!!chosen} onClose={() => setChosen(null)}>{chosen && <Import repo={chosen} domain={box.baseDomain} />}</Dialog>
    </>
  )
}

function Import({ repo, domain }: { repo: Repo; domain: string }) {
  const [, go] = useLocation()
  const [f, set] = useState({ name: projectName(repo.repo), branch: repo.defaultBranch, port: '3000' })
  const deploy = useAction(() => call<Deploy>('POST', '/import', { repo: repo.repo, name: f.name, branch: f.branch, port: Number(f.port) }), {
    inline: true, refresh: ['overview', 'repos'], onDone: (d) => go(`/projects/${f.name}/deploys/${d.id}`),
  })
  return (
    <form onSubmit={(e) => { e.preventDefault(); deploy.mutate() }}>
      <Problem>{problem(deploy.error)}</Problem>
      <Field label="Project name" name="project" autoComplete="off" spellCheck={false} required maxLength={63} pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" title="Lowercase letters, digits and hyphens" value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} hint={<>It will live at <strong translate="no">{f.name || 'name'}.{domain}</strong></>} />
      <details>
        <summary>Branch and port</summary>
        <div className="stack" style={{ marginTop: 14 }}>
          <Field label="Production branch" name="branch" autoComplete="off" spellCheck={false} required value={f.branch} onChange={(e) => set({ ...f, branch: e.target.value })} hint="Other branches get previews." />
          <Field label="Port" name="port" type="number" inputMode="numeric" min={1} max={65535} required value={f.port} onChange={(e) => set({ ...f, port: e.target.value })} hint="What your app listens on. hanrel also sets PORT to it." />
        </div>
      </details>
      <div className="actions"><Button kind="main" type="submit" busy={deploy.isPending}>Deploy</Button></div>
    </form>
  )
}
