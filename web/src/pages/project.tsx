import { useState, type ReactNode } from 'react'
import { Link, useLocation } from 'wouter'
import { call, enc } from '../api.ts'
import { commitUrl, running, scheduleWords, shortSha, spans, when } from '../format.ts'
import { useAction, useDeploys, useOnChange, useOverview, useOwner, useProject } from '../queries.ts'
import type { Deploy, Overview, Service } from '../types.ts'
import { Ago, Button, Confirm, Empty, External, Loaded, Problem, Ruler, Section, Status, Tabs, Tape, useNow, useTitle } from '../ui.tsx'
import { goOn } from '../unsaved.ts'
import { DatabasesTab, NewDatabase } from './databases.tsx'
import { DomainsTab } from './domains.tsx'
import { PreviewsTab } from './previews.tsx'
import { deleteProject, ProjectSettings } from './projectSettings.tsx'
import { kinds, NewService, ServicePage } from './service.tsx'
import { VariablesTab } from './variables.tsx'

export function ProjectPage({ name, tab }: { name: string; tab: string }) {
  const q = useOverview()
  const { data: p } = useProject(name)
  if (q.data && !p) return <Empty page title="No such project"><p>There is no project called {name} in this team.</p><Link className="button" href="/">Go to projects</Link></Empty>
  const base = `/projects/${name}`
  return (
    <>
      <div className="head">
        <div className="row"><h1 className="clip" translate="no">{name}</h1>{p && <ReleaseButton project={p} />}</div>
        <Tabs label="Project" items={[[base, 'Overview'], [`${base}/databases`, 'Databases'], [`${base}/previews`, 'Previews'], [`${base}/variables`, 'Variables'], [`${base}/domains`, 'Domains'], [`${base}/settings`, 'Settings']]} />
      </div>
      {p && <Deletion project={p} />}
      <Loaded q={{ ...q, data: p }}>{(project) => {
        switch (tab) {
          case '': return <OverviewTab project={project} />
          case 'previews': return <PreviewsTab project={project} />
          case 'variables': return <VariablesTab key={project.id} project={project} />
          case 'databases': return <DatabasesTab key={project.id} project={project} />
          case 'new-database': return <NewDatabase key={project.id} project={project} />
          case 'domains': return <DomainsTab key={project.id} project={project} />
          case 'new-service': return <NewService project={project} />
          case 'settings': return <ProjectSettings project={project} />
          default: return <Empty title="Nothing at this address" />
        }
      }}</Loaded>
    </>
  )
}

/** Where a deletion of the project stands. Nothing when none was asked for. */
export function Deletion({ project: p }: { project: Overview }) {
  const owner = useOwner()
  const again = useAction(() => deleteProject(p), { refresh: ['overview', 'kept'], done: `Going on with deleting ${p.name}.` })
  if (p.deleting && !p.deleteError) return <p className="notice" role="status"><strong>hanrel is deleting this project.</strong> If it has databases, they are backed up first, unless an owner chose not to, and everything runs until that is done. Nothing can be changed any more.</p>
  if (!p.deleteError) return null
  const why = p.deleteError.charAt(0).toUpperCase() + p.deleteError.slice(1).replace(/[.\s]*$/, '.')
  if (!p.deleting) return <p className="notice"><strong>This project was not deleted, and works as before.</strong> {why} An owner can try again in its <Link href={`/projects/${p.name}/settings`}>settings</Link>, also without the last backups.</p>
  return (
    <div className="stack">
      <Problem><strong>This project is partly deleted.</strong> {why} There is no way back.</Problem>
      <div className="row"><Button kind="danger" disabled={!owner} busy={again.isPending} onClick={() => again.mutate()}>Go On Deleting</Button>{!owner && <span className="note">Only an owner of this team can do this.</span>}</div>
    </div>
  )
}

/** One service of a project, at /projects/NAME/services/SERVICE. */
export function ProjectService({ name, service }: { name: string; service: string }) {
  const q = useOverview()
  const { data: p } = useProject(name)
  if (q.data && !p) return <Empty page title="No such project"><Link className="button" href="/">Go to projects</Link></Empty>
  return <Loaded q={{ ...q, data: p }}>{(project) => <ServicePage project={project} name={service} />}</Loaded>
}

/** Deploys the production branch of one service. */
export function DeployButton({ project, service, main }: { project: Overview; service: Service; main?: boolean }) {
  const [, go] = useLocation()
  const deploy = useAction(() => call<Deploy>('POST', `/projects/${enc(project.name)}/services/${enc(service.name)}/deploys`, {}), {
    refresh: ['overview', 'deploys'], onDone: (d) => go(`/projects/${project.name}/deploys/${d.id}`),
  })
  return <Button kind={main ? 'main' : 'plain'} busy={deploy.isPending} onClick={() => { if (goOn('Deploy without your changes? They are not saved, so this deploy would not have them.')) deploy.mutate() }} aria-label={`Deploy ${service.name}`}>Deploy</Button>
}

const names = (list: string[]) => new Intl.ListFormat('en').format(list)

/**
 * What a push to the production branch does: applies hanrel.yaml, if the repo
 * has one, and deploys every service.
 */
function ReleaseButton({ project }: { project: Overview }) {
  const [, go] = useLocation()
  const [asking, setAsking] = useState(false)
  const release = useAction(() => call<{ deploys: Deploy[]; left: string[] }>('POST', `/projects/${enc(project.name)}/releases`, {}), {
    refresh: ['overview', 'deploys'],
    done: ({ deploys: ds, left }) => {
      const failed = ds.filter((d) => d.status === 'failed').length
      const words = failed === ds.length ? 'Nothing was deployed. The newest deploy says why.' : `Deploying ${ds.length - failed} ${ds.length - failed === 1 ? 'service' : 'services'}${failed ? `, ${failed} could not start` : ''}.`
      return left.length ? `${words} hanrel.yaml no longer has ${left.join(', ')}: still running, and yours to change or delete.` : words
    },
    onDone: ({ deploys: ds }) => { setAsking(false); if (ds.length === 1) go(`/projects/${project.name}/deploys/${ds[0]!.id}`) },
  })
  const all = project.services
  // Two copies must never write one disk, so these stop before they start.
  const down = all.filter((s) => s.live && s.config.diskPath && s.type !== 'cron').map((s) => s.name)
  return (
    <>
      <Button kind="main" onClick={() => setAsking(true)}>Deploy {project.branch}</Button>
      {asking && <Confirm title={`Deploy ${project.branch}?`} action={all.length === 1 ? 'Deploy' : `Deploy ${all.length} Services`} kind="main" busy={release.isPending} onClose={() => setAsking(false)} onConfirm={() => release.mutate()}>
        <p>This deploys the newest commit of <strong translate="no">{project.branch}</strong> to {all.length === 1 ? 'your service' : `all ${all.length} services`}: <span translate="no">{names(all.map((s) => s.name))}</span>. If the repo has a <code>hanrel.yaml</code>, it is applied first.</p>
        {down.length > 0 && <p><strong translate="no">{names(down)}</strong> {down.length === 1 ? 'has a disk and is' : 'have a disk and are'} down for a few seconds. {down.length < all.length && 'The rest stay up.'}</p>}
      </Confirm>}
    </>
  )
}

function OverviewTab({ project }: { project: Overview }) {
  useTitle(project.name)
  const many = project.services.length > 1
  const add = <Link className="button" href={`/projects/${project.name}/new-service`}>Add Service</Link>
  return (
    <>
      {many
        ? <Section title="Services" side={add}><ul className="ledger">{project.services.map((s) => <li key={s.id}><ServiceRow project={project} service={s} many /></li>)}</ul></Section>
        : <section aria-label="Service">{project.services.map((s) => <ServiceRow key={s.id} project={project} service={s} extra={add} />)}</section>}
      <Deploys project={project} />
    </>
  )
}

/** What fires is the schedule of the live deploy, not one saved since. */
function CronLine({ service: s }: { service: Service }) {
  const schedule = s.live?.config.schedule || s.config.schedule
  return <p className="muted">{scheduleWords(schedule) ?? 'On its schedule, in UTC'} <code>{schedule}</code>{s.nextRun ? <>. Next run {when(s.nextRun)}</> : ', once it is deployed'}</p>
}

function ServiceRow({ project, service: s, many, extra }: { project: Overview; service: Service; many?: boolean; extra?: ReactNode }) {
  const d = s.live
  const commit = d && commitUrl(project, d.commit)
  const host = s.url.replace(/^https?:\/\//, '')
  const page = `/projects/${project.name}/services/${s.name}`
  return (
    <div className={many ? 'now many' : 'now'}>
      <div className="stack">
        <div className="row">
          {many && <h3 translate="no"><Link href={page}>{s.name}</Link></h3>}
          {d ? <Status status="live" sleep={d.sleep} /> : s.latest ? <Status status={s.latest.status} /> : <span className="muted">Never deployed</span>}
          <span className="muted">{kinds[s.type].name}</span>
          {s.managedBy && <span className="pill">From hanrel.yaml</span>}
        </div>
        {host ? (d ? <p className="address"><External href={s.url}>{host}</External></p> : <p className="address muted">{host}</p>)
          : s.type === 'private' ? <p className="muted">Other services reach it at <code translate="no">http://{s.name}:{s.config.port}</code></p>
          : s.type === 'cron' ? <CronLine service={s} />
          : <p className="muted">No address</p>}
        {d && <p className="muted">{d.ref}{d.commit && <> at {commit ? <External href={commit}><code>{shortSha(d.commit)}</code></External> : <code>{shortSha(d.commit)}</code>}</>}, went live <Ago at={d.finishedAt ?? d.createdAt} /></p>}
        {s.latest && s.latest.id !== d?.id && s.latest.status === 'failed' && <p className="note bad">The newest deploy failed. {d ? 'This one stays.' : ''}</p>}
      </div>
      <div className="end">
        {many && <DeployButton project={project} service={s} />}
        {d && s.type !== 'cron' && <Link className="button" href={`/projects/${project.name}/deploys/${d.id}`} aria-label={many ? `Logs of ${s.name}` : undefined}>Logs</Link>}
        <Link className="button" href={page} aria-label={s.type === 'cron' ? `Runs and settings of ${s.name}` : `Settings of ${s.name}`}>{s.type === 'cron' ? 'Runs and Settings' : 'Settings'}</Link>
        {extra}
      </div>
    </div>
  )
}

/**
 * Rolls back at once: it takes about two seconds and can itself be rolled
 * back. follow goes to the new deploy, to see it through.
 */
export function RollbackButton({ deploy, name, follow }: { deploy: Deploy; name: string; follow?: boolean }) {
  const [, go] = useLocation()
  const roll = useAction(() => call<Deploy>('POST', `/deploys/${enc(deploy.id)}/rollback`), {
    refresh: ['overview', 'deploys', 'deploy'], done: `Rolling ${name} back to ${shortSha(deploy.commit) || deploy.ref}.`,
    onDone: (d) => { if (follow) go(`/projects/${name}/deploys/${d.id}`) },
  })
  return <Button busy={roll.isPending} onClick={() => roll.mutate()} aria-label={`Roll back to ${shortSha(deploy.commit) || deploy.id}`}>Roll Back</Button>
}

/** The longest deploy sets the scale, but one slow outlier does not flatten the rest. */
export function scaleOf(list: Deploy[], now?: number) {
  const totals = list.map((d) => spans(d, now)?.total ?? 0).sort((a, b) => a - b)
  const typical = totals[Math.floor(totals.length * 0.9)] ?? 0
  return Math.max(typical * 1.1, 20_000)
}

function Deploys({ project }: { project: Overview }) {
  const q = useDeploys(project.name)
  const [filter, setFilter] = useState<'all' | 'production' | 'previews'>('all')
  const t = useNow(!!q.data?.some(running))
  useOnChange(q.data?.map((d) => d.id + d.status).join(), 'overview')
  const names = new Map(project.services.map((s) => [s.id, s.name]))
  return (
    <Section title="Deploys" side={
      <select aria-label="Show deploys of" style={{ width: 'auto' }} value={filter} onChange={(e) => setFilter(e.target.value as typeof filter)}>
        <option value="all">All deploys</option><option value="production">Production</option><option value="previews">Previews</option>
      </select>}>
      <Loaded q={q}>{(all) => {
        const list = all.filter((d) => filter === 'all' || (filter === 'previews') === !!d.previewId)
        if (!list.length) return <p className="muted">{all.length ? 'None of these yet.' : 'The first deploy will show up here.'}</p>
        const max = scaleOf(list, t || undefined)
        return (
          <>
            <div className="deploys-head" aria-hidden="true"><span /><span /><span className="scale"><Ruler max={max} /></span><span /></div>
            <ol className="ledger deploys">
              {list.map((d) => (
                <li key={d.id}>
                  <Status status={d.status} />
                  <div className="what">
                    <p className="clip"><Link className="open" href={`/projects/${project.name}/deploys/${d.id}`}>{d.ref}{d.commit && <> <code>{shortSha(d.commit)}</code></>}</Link></p>
                    <p className="sub clip">{d.previewId ? 'Preview' : 'Production'}{names.size > 1 && <> of <span translate="no">{names.get(d.serviceId) ?? 'a deleted service'}</span></>}, <Ago at={d.createdAt} />{d.error && <>. {d.error}</>}</p>
                  </div>
                  <div className="scale"><Tape deploy={d} max={max} /></div>
                  <div className="end">{d.canRollback && !d.previewId && <RollbackButton deploy={d} name={project.name} />}{d.previewId && d.status === 'live' && d.url && <External href={d.url} aria-label={`Open the preview of ${d.ref}`}>Open</External>}</div>
                </li>
              ))}
            </ol>
          </>
        )
      }}</Loaded>
    </Section>
  )
}
