import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'wouter'
import { ApiError, call, currentTeam, enc, get } from '../api.ts'
import { previewName, shortSha, uploaded } from '../format.ts'
import { problem, useAction, useDeploys, usePreviews } from '../queries.ts'
import type { ForkPull, Overview, Preview } from '../types.ts'
import { Ago, Button, Confirm, Dialog, External, Loaded, Problem, Section, Status, useTitle } from '../ui.tsx'

export function PreviewsTab({ project }: { project: Overview }) {
  useTitle(`Previews · ${project.name}`)
  const q = usePreviews(project.name)
  const deploys = useDeploys(project.name).data
  const [approving, setApproving] = useState<number | null>(null)
  const [closing, setClosing] = useState<Preview | null>(null)
  return (
    <Section title="Previews">
      <Loaded q={q}>{(all) => {
        const open = all.filter((v) => v.state !== 'closed')
        if (!open.length && !project.githubRepoId) return <p>Every branch gets a preview once the project has a GitHub repo. Link one in its <Link href={`/projects/${project.name}/settings`}>settings</Link>. Without one, <code>hanrel deploy {project.name} --dir .</code> makes a preview of a directory on your computer.</p>
        if (!open.length) return <p>Push any branch but <code>{project.branch}</code> and it gets its own address here, and in a comment on its pull request.</p>
        return (
          <ul className="ledger plain-rows">
            {open.map((v) => {
              const own = deploys?.filter((d) => d.previewId === v.id) ?? []
              const latest = own[0]
              // Without any deploy in the list (it holds the newest 50) an older one may still serve.
              const serves = !latest || own.some((d) => d.status === 'live')
              const host = v.url.replace(/^https?:\/\//, '')
              return (
                <li key={v.id}>
                  <div>
                    <p className="row"><strong className="clip" translate="no">{sentence(previewName(v.branch))}</strong>{v.fork && <span className="pill">Fork</span>}{prs(v).map((n) => project.githubRepo && <External key={n} href={`https://github.com/${project.githubRepo}/pull/${n}`}>#{n}</External>)}</p>
                    <p className="muted clip">{v.state === 'stopped' ? (uploaded(v.branch) ? 'Stopped after a week without uploads. Upload it again to bring it back.' : 'Stopped after a week without pushes. Push again to bring it back.') : v.fork && !v.approved && !own.some((d) => d.status === 'live') ? 'Waiting for someone to approve this commit' : serves ? <External href={v.url}>{host}</External> : host}</p>
                  </div>
                  <div className="end">
                    <span className="muted">{v.headSha && <code>{shortSha(v.headSha)}</code>} <Ago at={v.lastPushAt} /></span>
                    {latest && <Link href={`/projects/${project.name}/deploys/${latest.id}`}><Status status={latest.status} sleep={v.sleep} /></Link>}
                    {v.fork && !v.approved && <Button onClick={() => setApproving(v.pr)}>Review and Approve</Button>}
                    <Button kind="quiet" onClick={() => setClosing(v)} aria-label={`Close the preview of ${v.fork ? `#${v.pr}` : previewName(v.branch)}`}>Close</Button>
                  </div>
                </li>
              )
            })}
          </ul>
        )
      }}</Loaded>
      <Dialog title={`Build pull request #${approving ?? ''}?`} open={approving !== null} onClose={() => setApproving(null)}>
        {approving !== null && <Approve project={project} pr={approving} close={() => setApproving(null)} />}
      </Dialog>
      {closing && <Close project={project} preview={closing} close={() => setClosing(null)} />}
    </Section>
  )
}

const sentence = (s: string) => (/^(the|a) /.test(s) ? s[0]!.toUpperCase() + s.slice(1) : s)

/** What goes with any preview. */
export const goesWithPreview = <p>Its address stops working. Its containers, its logs and its own databases and disks are <strong>deleted for good, without a last backup</strong>. Production is not touched.</p>

function Close({ project, preview: v, close }: { project: Overview; preview: Preview; close: () => void }) {
  const name = v.fork ? `#${v.pr}` : previewName(v.branch)
  const drop = useAction(() => call('DELETE', `/projects/${enc(project.name)}/previews/${enc(v.id)}`), { refresh: ['previews', 'deploys', 'overview', 'network'], done: `Closing the preview of ${name}.`, onDone: close })
  return (
    <Confirm title={`Close the preview of ${name}?`} action="Close Preview" busy={drop.isPending} onClose={close} onConfirm={() => drop.mutate()}>
      {goesWithPreview}
      <p>{v.fork ? 'A new push to the pull request can make it again, empty, once someone approves it.' : uploaded(v.branch) ? 'The next upload makes it again, empty.' : <>As long as the branch is there, a new push to <strong translate="no">{v.branch}</strong> makes it again, empty.</>}</p>
    </Confirm>
  )
}

const prs = (v: Preview) => (v.fork ? [v.pr] : v.openPrs)

/**
 * Shows one commit as GitHub had it when the dialog opened, and approves only
 * that one. It never changes under the reader: a newer push is fetched when
 * they ask for it, after hanrel refused the old commit.
 */
function Approve({ project, pr, close }: { project: Overview; pr: number; close: () => void }) {
  const url = `/projects/${enc(project.name)}/previews/${pr}`
  const q = useQuery({
    queryKey: [currentTeam(), 'fork', project.name, pr], queryFn: get<ForkPull>(url),
    staleTime: Infinity, gcTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false,
  })
  // What the reader sees, whatever else refetches the query.
  const [shown, show] = useState<ForkPull | null>(null)
  if (!shown && q.data) show(q.data)
  const approve = useAction((sha: string) => call('POST', `${url}/approve`, { sha }), { inline: true, refresh: ['previews', 'deploys'], done: `Building #${pr}.`, onDone: close })
  const moved = approve.error instanceof ApiError && /newer push/.test(approve.error.message)
  return (
    <Loaded q={{ ...q, data: shown ?? undefined }} rows={2}>{(p) => (
      <div className="stack">
        <Problem>{problem(approve.error)}</Problem>
        <p><strong>{p.title}</strong>, by {p.user} from <span translate="no">{p.headRepo}</span>.</p>
        <p>This runs someone else’s code on your box. Read <External href={`https://github.com/${project.githubRepo}/pull/${pr}/files/${p.sha}`}>the changes up to this commit</External> first. {project.forkPreviewEnv ? <strong>It will get this project’s preview variables.</strong> : 'It gets none of your variables.'}</p>
        <p>You approve commit <code>{shortSha(p.sha)}</code> only. A new push needs a new approval.</p>
        <div className="actions">
          <Button onClick={close}>Cancel</Button>
          {moved
            ? <Button kind="main" busy={q.isFetching} onClick={() => void q.refetch().then((r) => { if (r.data) show(r.data); approve.reset() })}>Show the Newest Commit</Button>
            : <Button kind="main" busy={approve.isPending} onClick={() => approve.mutate(p.sha)}>Build {shortSha(p.sha)}</Button>}
        </div>
      </div>
    )}</Loaded>
  )
}
