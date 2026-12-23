import { useState } from 'react'
import { Link, useLocation } from 'wouter'
import { call, enc } from '../api.ts'
import { duration, previewName, when } from '../format.ts'
import { Logs } from '../logs.tsx'
import { useAction, useOnChange, usePreviews, useElsewhere, useProject, useRun, useRuns } from '../queries.ts'
import { useReachable } from '../reach.ts'
import type { Environment, Overview, Run, Service } from '../types.ts'
import { Ago, Button, Empty, Loaded, Problem, Section, Status, useNow, useTitle } from '../ui.tsx'

/** How long it ran, counting while it still does. */
function Took({ run: r }: { run: Run }) {
  const { down } = useReachable()
  const now = useNow(r.status === 'running' && !down)
  const end = r.finishedAt ? new Date(r.finishedAt).getTime() : now
  return end ? <span className="num">{duration(end - new Date(r.startedAt).getTime())}</span> : null
}

const how = (r: Run) => (r.trigger === 'manual' ? 'Started by hand' : 'On schedule')
const result = (r: Run) => (r.exitCode ? `It exited with code ${r.exitCode}` : r.error.charAt(0).toUpperCase() + r.error.slice(1))

function RunNow({ project, service: s, busy }: { project: Overview; service: Service; busy: boolean }) {
  const [, go] = useLocation()
  const start = useAction(() => call<Run>('POST', `/projects/${enc(project.name)}/services/${enc(s.name)}/runs`), {
    refresh: ['runs'], done: `Running ${s.name}.`, onDone: (r) => go(`/projects/${project.name}/runs/${r.id}`),
  })
  return <Button busy={start.isPending} disabled={!s.live || busy} onClick={() => start.mutate()}>Run Now</Button>
}

/** The newest runs of a cron service. */
export function Runs({ project, service: s }: { project: Overview; service: Service }) {
  const [env, setEnv] = useState<Environment>('production')
  const production = useRuns(project.name, s.name, 'production')
  const q = useRuns(project.name, s.name, env)
  const branches = usePreviews(project.name).data
  const busy = !!production.data?.some((r) => r.status === 'running')
  return (
    <Section title="Runs" side={<RunNow project={project} service={s} busy={busy} />}>
      <p className="muted" style={{ marginBottom: 14 }}>
        {s.nextRun ? <>Next run <Ago at={s.nextRun} />: {when(s.nextRun)}.</> : 'It runs on its schedule once it is deployed.'}
        {busy && ' One is running now, and two never run at once.'}
      </p>
      {s.config.previews && (
        <div className="row" role="group" aria-label="Which runs" style={{ marginBottom: 14 }}>
          {(['production', 'preview'] as const).map((e) => <button key={e} type="button" className="pill pick" aria-pressed={env === e} onClick={() => setEnv(e)}>{e === 'production' ? 'Production' : 'Previews'}</button>)}
        </div>
      )}
      <Loaded q={q} rows={3}>{(list) => (list.length
        ? <ul className="ledger plain-rows">{list.map((r) => (
            <li key={r.id}>
              <div>
                <div className="row"><Status status={r.status} /><Link href={`/projects/${project.name}/runs/${r.id}`}>{when(r.startedAt)}</Link></div>
                <p className="muted">{how(r)}{r.previewId && `, preview of ${previewName(branches?.find((b) => b.id === r.previewId)?.branch ?? 'a closed branch')}`}{result(r) && `. ${result(r)}`}</p>
              </div>
              <div className="end"><Took run={r} /></div>
            </li>
          ))}{list.length >= 50 && <li><p className="note">These are the newest 50.</p></li>}</ul>
        : <p className="muted">{env === 'preview' ? 'No preview has run it yet.' : s.live ? 'It has not run yet.' : 'Deploy it first.'}</p>)}
      </Loaded>
    </Section>
  )
}

export function RunPage({ name, id }: { name: string; id: string }) {
  const q = useRun(id)
  const { data: project } = useProject(name)
  const elsewhere = useElsewhere(name, q.data?.projectId)
  useOnChange(q.data?.status, 'runs')
  const s = project?.services.find((x) => x.id === q.data?.serviceId)
  useTitle(`${s?.name ?? 'Run'} · ${name}`)
  // The address names a project, and the run has to be one of its own.
  if (elsewhere) return <Empty page title="Run not found"><p>{name} has no such run.</p><Link className="button" href="/">Go to projects</Link></Empty>
  return (
    <Loaded q={q}>{(r) => (
      <>
        <div className="head">
          <p>{s ? <Link href={`/projects/${name}/services/${s.name}`}>All runs of {s.name}</Link> : <Link href={`/projects/${name}`}>Back to {name}</Link>}</p>
          <div className="row">
            <h1 className="clip">{s ? <span translate="no">{s.name}</span> : 'Run'}</h1>
            <Link className="button" href={`/projects/${name}/deploys/${r.deployId}`}>View Its Deploy</Link>
          </div>
          <div className="row facts"><Status status={r.status} /><Took run={r} /><span className="muted">{r.previewId ? 'Preview' : 'Production'}. {how(r)}, {when(r.startedAt)}</span></div>
        </div>
        <Problem>{r.status === 'failed' && (result(r) || 'This run failed. Its log may have the reason.')}</Problem>
        <Section title="Log">
          <Logs path={`/runs/${enc(r.id)}/logs`} name="Run log" follow={r.status === 'running'} idle={r.status === 'running' ? 'It has not printed anything yet.' : 'It printed nothing.'} />
        </Section>
      </>
    )}</Loaded>
  )
}
