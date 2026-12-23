import { useState } from 'react'
import { Link, useLocation } from 'wouter'
import { call, enc } from '../api.ts'
import { commitUrl, running, shortSha, spans } from '../format.ts'
import { useAction, useDeploys, useOnChange, useOverview, useProject } from '../queries.ts'
import type { Deploy, Overview, Service } from '../types.ts'
import { Ago, Button, Empty, External, Loaded, Ruler, Section, Status, Tabs, Tape, useNow, useTitle } from '../ui.tsx'
import { PreviewsTab } from './previews.tsx'
import { ProjectSettings } from './projectSettings.tsx'
import { VariablesTab } from './variables.tsx'

export function ProjectPage({ name, tab }: { name: string; tab: string }) {
  const q = useOverview()
  const { data: p } = useProject(name)
  if (q.data && !p) return <Empty title="No such project"><p>There is no project called {name} in this team.</p><Link className="button" href="/">Go to projects</Link></Empty>
  const base = `/projects/${name}`
  return (
    <>
      <div className="head">
        <div className="row"><h1 className="clip" translate="no">{name}</h1>{p && p.services.length === 1 && <DeployButton project={p} />}</div>
        <Tabs label="Project" items={[[base, 'Overview'], [`${base}/previews`, 'Previews'], [`${base}/variables`, 'Variables'], [`${base}/settings`, 'Settings']]} />
      </div>
      <Loaded q={{ ...q, data: p }}>{(project) => {
        switch (tab) {
          case '': return <OverviewTab project={project} />
          case 'previews': return <PreviewsTab project={project} />
          case 'variables': return <VariablesTab key={project.id} project={project} />
          case 'settings': return <ProjectSettings project={project} />
          default: return <Empty title="Nothing at this address" />
        }
      }}</Loaded>
    </>
  )
}

/** Deploys the production branch: of one service, or of a project's only one. */
function DeployButton({ project, service }: { project: Overview; service?: Service }) {
  const [, go] = useLocation()
  const path = `/projects/${enc(project.name)}${service ? `/services/${enc(service.name)}` : ''}/deploys`
  const deploy = useAction(() => call<Deploy>('POST', path, {}), {
    refresh: ['overview', 'deploys'], onDone: (d) => go(`/projects/${project.name}/deploys/${d.id}`),
  })
  return <Button kind={service ? 'plain' : 'main'} busy={deploy.isPending} onClick={() => deploy.mutate()} aria-label={service && `Deploy ${service.name}`}>{service ? 'Deploy' : `Deploy ${project.branch}`}</Button>
}

const kinds: Record<string, string> = { web: 'Web service', private: 'Private service', worker: 'Worker', cron: 'Cron job', static: 'Static site' }

function OverviewTab({ project }: { project: Overview }) {
  useTitle(project.name)
  const many = project.services.length > 1
  return (
    <>
      {many
        ? <Section title="Services"><ul className="ledger">{project.services.map((s) => <li key={s.id}><ServiceRow project={project} service={s} many /></li>)}</ul></Section>
        : <section aria-label="Service">{project.services.map((s) => <ServiceRow key={s.id} project={project} service={s} />)}</section>}
      <Deploys project={project} />
    </>
  )
}

function ServiceRow({ project, service: s, many }: { project: Overview; service: Service; many?: boolean }) {
  const d = s.live
  const commit = d && commitUrl(project, d.commit)
  const host = s.url.replace(/^https?:\/\//, '')
  return (
    <div className={many ? 'now many' : 'now'}>
      <div className="stack">
        <div className="row">
          {many && <h3 translate="no">{s.name}</h3>}
          {d ? <Status status="live" /> : s.latest ? <Status status={s.latest.status} /> : <span className="muted">Never deployed</span>}
          <span className="muted">{kinds[s.type] ?? s.type}</span>
          {s.managedBy && <span className="pill">From hanrel.yaml</span>}
        </div>
        {!host ? <p className="muted">No public address</p> : d ? <p className="address"><External href={s.url}>{host}</External></p> : <p className="address muted">{host}</p>}
        {d && <p className="muted">{d.ref}{d.commit && <> at {commit ? <External href={commit}><code>{shortSha(d.commit)}</code></External> : <code>{shortSha(d.commit)}</code>}</>}, went live <Ago at={d.finishedAt ?? d.createdAt} /></p>}
        {s.latest && s.latest.id !== d?.id && s.latest.status === 'failed' && <p className="note bad">The newest deploy failed. {d ? 'This one keeps serving.' : ''}</p>}
      </div>
      <div className="end">
        {many && <DeployButton project={project} service={s} />}
        {d && <Link className="button" href={`/projects/${project.name}/deploys/${d.id}`} aria-label={many ? `Logs of ${s.name}` : undefined}>Logs</Link>}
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
