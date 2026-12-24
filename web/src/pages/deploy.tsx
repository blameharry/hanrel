import { useState } from 'react'
import { Link } from 'wouter'
import { enc } from '../api.ts'
import { commitUrl, duration, running, shortSha, spans } from '../format.ts'
import { Logs } from '../logs.tsx'
import { useDeploy, useOnChange, useElsewhere, useProject } from '../queries.ts'
import { useReachable } from '../reach.ts'
import type { Deploy, ServiceType } from '../types.ts'
import { Ago, Empty, External, Loaded, Problem, Ruler, Section, Status, Tape, useNow, useTitle } from '../ui.tsx'
import { RollbackButton, scaleOf } from './project.tsx'
import { FunctionList, Napping, Restarted, Unhealthy } from './sleep.tsx'

export function DeployPage({ name, id }: { name: string; id: string }) {
  const q = useDeploy(id, name)
  const { data: project } = useProject(name)
  const elsewhere = useElsewhere(name, q.data?.projectId)
  useOnChange(q.data?.status, 'overview', 'deploys')
  useTitle(`${q.data?.ref ?? 'Deploy'} · ${name}`)
  if (elsewhere) return <Empty page title="Deploy not found"><p>{name} has no such deploy.</p><Link className="button" href="/">Go to projects</Link></Empty>
  return (
    <Loaded q={q}>{(d) => {
      const commit = project && commitUrl(project, d.commit)
      const service = project?.services.find((s) => s.id === d.serviceId)
      const type = service?.type ?? 'web'
      return (
        <>
          <div className="head">
            <p><Link href={`/projects/${name}`}>All deploys of {name}</Link></p>
            <div className="row">
              <h1 className="clip">{d.ref}{d.commit && <> <code>{shortSha(d.commit)}</code></>}</h1>
              <div className="row">
                {commit && <External href={commit}>View Commit</External>}
                {d.canRollback && !d.previewId && <RollbackButton deploy={d} name={name} follow />}
                {(d.status === 'live' || d.served) && d.url && <a className="button main" href={d.url} target="_blank" rel="noreferrer">Visit</a>}
              </div>
            </div>
            <div className="row facts"><Status status={d.status} sleep={d.sleep} /><span className="muted">{d.previewId ? 'Preview' : 'Production'}{project && project.services.length > 1 && <> of {service ? <Link href={`/projects/${name}/services/${service.name}`} translate="no">{service.name}</Link> : 'a deleted service'}</>}, started <Ago at={d.createdAt} /></span></div>
          </div>
          <Napping deploy={d} type={type} />
          <Restarted deploy={d} />
          <Unhealthy deploy={d} />
          <Problem>{d.status === 'failed' && (d.error || 'This deploy failed. The log below has the reason.')}</Problem>
          <Timeline deploy={d} type={type} />
          {type === 'web' && <FunctionList deploy={d} />}
          <DeployLogs deploy={d} type={type} />
        </>
      )
    }}</Loaded>
  )
}

/** The last step of a deploy, in words that fit what the service does. */
const arrival: Record<ServiceType, { live: string; next: string }> = {
  web: { live: 'Live: traffic goes here', next: 'Traffic moves here' }, static: { live: 'Live: traffic goes here', next: 'Traffic moves here' },
  private: { live: 'Live: the other services reach this one', next: 'The other services reach it' }, worker: { live: 'Live: this copy does the work', next: 'It takes over the work' },
  cron: { live: 'Live: the next run uses this', next: 'The next run uses it' },
}

function Timeline({ deploy: d, type }: { deploy: Deploy; type: ServiceType }) {
  const { down } = useReachable()
  const now = useNow(running(d) && !down)
  const s = spans(d, now || undefined)
  const failed = d.status === 'failed'
  const inBuild = d.status === 'building' || (failed && !d.builtAt)
  const step = (active: boolean, broken: boolean, done: boolean) => (broken ? 'broken' : active ? 'active' : done ? 'done' : 'todo')
  return (
    <Section title="Timeline">
      {s && <div className="scale tape-row"><Ruler max={scaleOf([d], now || undefined)} /><Tape deploy={d} max={scaleOf([d], now || undefined)} /></div>}
      <ol className="steps">
        <li className={step(d.status === 'building', failed && inBuild, !inBuild)}><span className="dot" /><span>{s?.reused ? 'Build skipped: this image already existed' : d.status === 'building' ? (down ? 'Was building when hanrel last answered' : 'Building the image') : failed && inBuild ? 'The build failed' : 'Built the image'}</span><span className="num">{s && !s.reused && duration(s.build)}</span></li>
        <li className={step(d.status === 'starting', failed && !inBuild, d.status === 'live' || d.status === 'superseded')}><span className="dot" /><span>{d.status === 'starting' ? (down ? 'Was starting when hanrel last answered' : 'Starting it and waiting for a healthy answer') : failed && !inBuild ? 'It did not start or did not answer' : type === 'cron' ? 'Nothing to start: it runs on its schedule' : type === 'worker' ? 'Start and stay up' : 'Start and health check'}</span><span className="num">{s && !inBuild && duration(s.start)}</span></li>
        <li className={step(false, false, d.status === 'live' || d.status === 'superseded')}><span className="dot" /><span>{d.status === 'live' ? (down ? 'Was live when hanrel last answered' : arrival[type].live) : d.status === 'superseded' ? 'Was live, then replaced' : failed ? 'Never went live. What ran before still does' : arrival[type].next}</span><span className="num">{d.finishedAt && !failed && <Ago at={d.finishedAt} />}</span></li>
      </ol>
    </Section>
  )
}

function DeployLogs({ deploy: d, type: kind }: { deploy: Deploy; type: ServiceType }) {
  const [picked, pick] = useState<'build' | 'runtime' | null>(null)
  // While it builds you want the build; once it is live, or if it did not come up, the app.
  const type = picked ?? ((d.status === 'live' || d.runtimeLog) && kind !== 'cron' ? 'runtime' : 'build')
  return (
    <Section title="Logs" side={
      <div className="row" role="group" aria-label="Which log">
        {(kind === 'cron' ? ['build'] as const : ['build', 'runtime'] as const).map((t) => <button key={t} type="button" className={`button ${type === t ? 'main' : ''}`} aria-pressed={type === t} onClick={() => pick(t)}>{t === 'build' ? 'Build' : 'Runtime'}</button>)}
      </div>}>
      {type === 'build'
        ? <Logs key={`${d.id} build`} path={`/deploys/${enc(d.id)}/logs?type=build`} name="Build log" follow={d.status === 'building'} idle={d.builtAt || d.status === 'building' ? 'No build output yet.' : 'Nothing was built for this deploy.'} />
        : <Logs key={`${d.id} runtime`} path={`/deploys/${enc(d.id)}/logs?type=runtime`} name="Runtime log" follow={d.status === 'live'} idle={d.status === 'live' ? 'Your app has not printed anything yet.' : 'This deploy has no running container.'} />}
    </Section>
  )
}
