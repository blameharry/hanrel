import { useState, type ReactNode } from 'react'
import { Link, useLocation } from 'wouter'
import { ApiError, call, enc } from '../api.ts'
import { joinArgv, parseArgv, shortSha } from '../format.ts'
import { problem, useAction } from '../queries.ts'
import type { Overview, Service, ServiceConfig, ServiceType } from '../types.ts'
import { Button, Dialog, Empty, External, Field, Problem, Section, Status, useTitle } from '../ui.tsx'
import { DeployButton } from './project.tsx'
import { Runs } from './run.tsx'

export const kinds: Record<ServiceType, { name: string; what: string }> = {
  web: { name: 'Web service', what: 'Answers HTTP at its own public address.' },
  private: { name: 'Private service', what: 'Answers only the other services of this project, by its name.' },
  worker: { name: 'Worker', what: 'Runs all the time and answers nobody. For queues and bots.' },
  cron: { name: 'Cron job', what: 'Runs a command on a schedule, then stops.' },
  static: { name: 'Static site', what: 'Files, built once and served by hanrel.' },
}

export function ServicePage({ project, name }: { project: Overview; name: string }) {
  const s = project.services.find((x) => x.name === name)
  useTitle(`${name} · ${project.name}`)
  if (!s) return <Empty title="No such service"><p>{project.name} has no service called {name}.</p><Link className="button" href={`/projects/${project.name}`}>Back to {project.name}</Link></Empty>
  const live = s.live ?? s.latest
  return (
    <>
      <div className="head">
        <p><Link href={`/projects/${project.name}`}>All services of {project.name}</Link></p>
        <div className="row">
          <h1 className="clip" translate="no">{s.name}</h1>
          <div className="row">
            {live && <Link className="button" href={`/projects/${project.name}/deploys/${live.id}`}>{s.type === 'cron' ? 'Build Log' : 'Logs'}</Link>}
            <Link className="button" href={`/projects/${project.name}/variables?service=${enc(s.name)}`}>Variables</Link>
            <DeployButton project={project} service={s} main />
          </div>
        </div>
        <div className="row facts">
          {s.live ? <Status status="live" /> : s.latest ? <Status status={s.latest.status} /> : <span className="muted">Never deployed</span>}
          <span className="muted">{kinds[s.type].name}</span>
          {s.url && <External href={s.url}>{s.url.replace(/^https?:\/\//, '')}</External>}
          {s.type === 'private' && <code translate="no">http://{s.name}:{s.config.port}</code>}
        </div>
      </div>
      {s.type === 'cron' && <Runs key={`${s.id} runs`} project={project} service={s} />}
      {s.managedBy
        ? <Section title="Settings"><p className="muted" style={{ marginBottom: 14 }}>These come from <code>hanrel.yaml</code>. Change them there: the next push to {project.branch} applies them.</p><ReadOnly service={s} /></Section>
        : <Settings key={s.id} project={project} service={s} />}
      {!s.managedBy && !s.primary && <Delete project={project} service={s} />}
    </>
  )
}

/** Settings as rows: only the ones a service of this type has. */
function ReadOnly({ service: s }: { service: Service }) {
  const c = s.config
  const rows: [string, ReactNode][] = fieldsOf(s.type).map((f) => [labels[f], shown(c, f)])
  return <ul className="ledger plain-rows">{rows.map(([k, v]) => <li key={k}><p>{k}</p><div className="end">{v}</div></li>)}</ul>
}

type FieldName = keyof ServiceConfig
const labels: Record<FieldName, string> = {
  schedule: 'Schedule', port: 'Port', healthPath: 'Health check path', command: 'Command', rootDir: 'Directory', dockerfile: 'Dockerfile', publishPath: 'Publish',
  cpuMillis: 'CPU', memoryMB: 'Memory', pids: 'Processes', diskPath: 'Disk', drainSeconds: 'Time to finish', timeoutSeconds: 'Time limit', previews: 'Runs in previews',
}
const running: FieldName[] = ['cpuMillis', 'memoryMB', 'pids', 'diskPath', 'drainSeconds']
const building: FieldName[] = ['command', 'rootDir', 'dockerfile']
/** The settings each type takes, in the order they are shown. */
export function fieldsOf(type: ServiceType): FieldName[] {
  switch (type) {
    case 'web': case 'private': return ['port', 'healthPath', ...building, ...running]
    case 'worker': return [...building, ...running]
    case 'cron': return ['schedule', ...building, 'cpuMillis', 'memoryMB', 'pids', 'diskPath', 'timeoutSeconds', 'previews']
    case 'static': return ['rootDir', 'publishPath', 'cpuMillis', 'memoryMB', 'pids', 'drainSeconds']
  }
}

const byDefault = (text: string) => <span className="muted">{text}</span>
function shown(c: ServiceConfig, f: FieldName): ReactNode {
  switch (f) {
    case 'cpuMillis': return c.cpuMillis ? `${c.cpuMillis / 1000} CPU` : byDefault('1 CPU')
    case 'memoryMB': return c.memoryMB ? `${c.memoryMB} MB` : byDefault('1024 MB')
    case 'pids': return c.pids || byDefault('512')
    case 'drainSeconds': return c.drainSeconds ? `${c.drainSeconds} s` : byDefault('30 s')
    case 'timeoutSeconds': return c.timeoutSeconds ? `${c.timeoutSeconds} s` : byDefault('1 hour')
    case 'command': return c.command.length ? <code translate="no">{joinArgv(c.command)}</code> : byDefault('The image’s own')
    case 'previews': return c.previews ? 'Yes' : byDefault('No')
    case 'port': return <code>{c.port}</code>
    case 'schedule': return <code>{c.schedule}</code>
    default: return c[f] ? <code translate="no">{c[f]}</code> : byDefault({ healthPath: 'Any answer on /', rootDir: 'The whole repo', dockerfile: 'Detected', publishPath: 'Detected', diskPath: 'None' }[f])
  }
}

// ---- the form ----

/** What is typed. Empty means the default. */
export type Draft = Record<Exclude<FieldName, 'previews'>, string> & { previews: boolean }
const num = (n: number) => (n ? String(n) : '')
export function draftOf(c?: ServiceConfig): Draft {
  return {
    port: num(c?.port ?? 0), healthPath: c?.healthPath ?? '', command: joinArgv(c?.command ?? []), rootDir: c?.rootDir ?? '', dockerfile: c?.dockerfile ?? '', publishPath: c?.publishPath ?? '',
    cpuMillis: c?.cpuMillis ? String(c.cpuMillis / 1000) : '', memoryMB: num(c?.memoryMB ?? 0), pids: num(c?.pids ?? 0), diskPath: c?.diskPath ?? '', drainSeconds: num(c?.drainSeconds ?? 0),
    schedule: c?.schedule ?? '', timeoutSeconds: num(c?.timeoutSeconds ?? 0), previews: c?.previews ?? false,
  }
}

/** The settings of a draft that a service of this type takes; null if its command cannot be read. */
export function configOf(type: ServiceType, d: Draft): Partial<ServiceConfig> | null {
  const command = parseArgv(d.command)
  if (!command) return null
  const all: ServiceConfig = {
    port: Number(d.port), healthPath: d.healthPath.trim(), command, rootDir: d.rootDir.trim(), dockerfile: d.dockerfile.trim(), publishPath: d.publishPath.trim(),
    cpuMillis: Math.round(Number(d.cpuMillis) * 1000), memoryMB: Number(d.memoryMB), pids: Number(d.pids), diskPath: d.diskPath.trim(), drainSeconds: Number(d.drainSeconds),
    schedule: d.schedule.trim().replace(/\s+/g, ' '), timeoutSeconds: Number(d.timeoutSeconds), previews: d.previews,
  }
  return Object.fromEntries(fieldsOf(type).map((f) => [f, all[f]]))
}

function Fields({ type, draft: d, set, hadDisk }: { type: ServiceType; draft: Draft; set: (d: Draft) => void; hadDisk?: boolean }) {
  const has = new Set(fieldsOf(type))
  const text = (f: Exclude<FieldName, 'previews'>, hint: ReactNode, more: object = {}) => has.has(f) &&
    <Field label={labels[f]} name={f} autoComplete="off" spellCheck={false} value={d[f]} onChange={(e) => set({ ...d, [f]: e.target.value })} hint={hint} {...more} />
  const whole = (min: number, max: number, placeholder: string) => ({ type: 'number', inputMode: 'numeric', min, max, step: 1, placeholder })
  return (
    <>
      {has.has('schedule') && <ScheduleField value={d.schedule} onChange={(schedule) => set({ ...d, schedule })} />}
      {has.has('command') && <CommandField cron={type === 'cron'} value={d.command} onChange={(command) => set({ ...d, command })} />}
      {text('port', <>What the app listens on. hanrel also sets <code>PORT</code> to it.</>, whole(1, 65535, '3000'))}
      {text('healthPath', type === 'private' ? 'Must answer with success before a deploy goes live. Empty: accepting a connection is enough.' : 'Must answer under 400 before a deploy goes live. Empty: any answer under 500 on / is enough.', { placeholder: '/healthz', pattern: '/.*', title: 'Starts with /' })}
      <details open={!!(d.rootDir || d.dockerfile || d.publishPath)}>
        <summary>Build</summary>
        <div className="stack">
          {text('rootDir', 'The folder of the repo to build. Nothing outside it is included. Empty: the whole repo.', { placeholder: 'apps/api' })}
          {text('dockerfile', 'Inside that folder. Empty: hanrel works out how to build it.', { placeholder: 'Dockerfile' })}
          {text('publishPath', 'The folder with the finished files. Empty: out, dist or build.', { placeholder: 'dist' })}
        </div>
      </details>
      <details open={!!(d.cpuMillis || d.memoryMB || d.pids || d.drainSeconds || d.timeoutSeconds)}>
        <summary>Limits</summary>
        <div className="stack">
          <div className="thirds">
            {text('cpuMillis', 'CPUs', { type: 'number', inputMode: 'decimal', min: 0.05, max: 256, step: 0.05, placeholder: '1' })}
            {text('memoryMB', 'MB', whole(16, 1 << 20, '1024'))}
            {text('pids', 'At most', whole(8, 32768, '512'))}
          </div>
          {text('drainSeconds', `Seconds a replaced copy gets to finish ${type === 'web' || type === 'private' ? 'open requests' : 'its work'} before it is stopped.`, whole(1, 300, '30'))}
          {text('timeoutSeconds', 'Seconds after which a run is ended.', whole(1, 86400, '3600'))}
        </div>
      </details>
      {has.has('diskPath') && (
        <details open={!!d.diskPath || hadDisk}>
          <summary>Disk</summary>
          <div className="stack">
            {text('diskPath', 'Where files that must survive a deploy go. Empty: no disk.', { placeholder: '/data', pattern: '/.+', title: 'An absolute path, not /' })}
            {d.diskPath && type !== 'cron' && <p className="note">Two copies must never write one disk, so this service is down for a few seconds on each deploy. Disks are not backed up yet.</p>}
            {!d.diskPath && hadDisk && <p className="note">The files stay on the box, out of the app’s reach. Set the path again to get them back.</p>}
          </div>
        </details>
      )}
      {has.has('previews') && <label className="check"><input type="checkbox" checked={d.previews} onChange={(e) => set({ ...d, previews: e.target.checked })} /><span>Run it in previews too<br /><span className="muted">Every open preview then runs it on the same schedule.</span></span></label>}
    </>
  )
}

const presets: [string, string][] = [['*/15 * * * *', 'Every 15 minutes'], ['0 * * * *', 'Every hour'], ['0 6 * * *', 'Every day at 06:00'], ['0 6 * * 1', 'Every Monday at 06:00'], ['0 6 1 * *', 'The 1st of each month at 06:00']]
function ScheduleField({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const known = presets.find(([p]) => p === value.trim())
  return (
    <div className="stack">
      <Field label={labels.schedule} name="schedule" className="mono" autoComplete="off" spellCheck={false} required value={value} onChange={(e) => onChange(e.target.value)} placeholder="0 6 * * *" hint={known ? `${known[1]}, UTC` : 'Minute, hour, day of month, month, day of week. In UTC.'} />
      <div className="row" role="group" aria-label="Common schedules">{presets.map(([p, words]) => <button key={p} type="button" className="pill pick" aria-pressed={value.trim() === p} onClick={() => onChange(p)}>{words}</button>)}</div>
    </div>
  )
}

function CommandField({ value, onChange, cron }: { value: string; onChange: (v: string) => void; cron: boolean }) {
  const argv = parseArgv(value)
  const shell = argv?.find((a) => /^(&&|\|\|?|;|>>?|<|&)$/.test(a) || /^\$[A-Za-z_({]/.test(a))
  return (
    <div className="stack">
      <Field
        label={labels.command} name="command" className="mono" autoComplete="off" spellCheck={false} value={value} onChange={(e) => onChange(e.target.value)} placeholder={cron ? 'node digest.js' : 'node server.js'}
        error={argv ? undefined : 'A quote is not closed.'} hint={argv?.length ? <>Runs {argv.map((a, i) => <code key={i} className="arg" translate="no">{a || ' '}</code>)}</> : 'Empty: what the image runs by itself.'}
      />
      {shell && <p className="note bad">There is no shell, so <code>{shell}</code> is handed to the program as it is. To use one, write <code>sh -c '…'</code>.</p>}
    </div>
  )
}

function Settings({ project, service: s }: { project: Overview; service: Service }) {
  // Only what was edited here: everything else follows hanrel, so saving never
  // undoes a change someone else made meanwhile.
  const [edits, setEdits] = useState<Partial<Draft>>({})
  const base = draftOf(s.config)
  const draft = { ...base, ...edits }
  const set = (d: Draft) => setEdits(Object.fromEntries(Object.entries(d).filter(([k, v]) => v !== base[k as keyof Draft])))
  const config = configOf(s.type, draft)
  const changed = config && Object.fromEntries(Object.entries(config).filter(([k, v]) => JSON.stringify(v) !== JSON.stringify(s.config[k as FieldName])))
  const dirty = !config || Object.keys(changed!).length > 0
  const save = useAction(() => call<Service>('PATCH', `/projects/${enc(project.name)}/services/${enc(s.name)}`, changed), {
    inline: true, refresh: ['overview'], done: 'Saved. It applies at the next deploy.', onDone: () => setEdits({}),
  })
  // What runs keeps the settings it was deployed with.
  const waiting = !dirty && s.live && fieldsOf(s.type).some((f) => JSON.stringify(s.live!.config[f]) !== JSON.stringify(s.config[f]))
  return (
    <Section title="Settings">
      {s.leftBlueprint && <p className="muted" style={{ marginBottom: 14 }}><code>hanrel.yaml</code> stopped declaring this service at <code>{shortSha(s.leftBlueprint)}</code>. It runs on as it was, and is yours to change or delete here.</p>}
      {waiting && <p className="notice">What is running still has its old settings. Deploy to apply the saved ones.</p>}
      <form className="narrow" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
        <Fields type={s.type} draft={draft} set={set} hadDisk={!!s.config.diskPath} />
        <Problem>{problem(save.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={save.isPending} disabled={!config || !dirty}>Save Settings</Button>{dirty && <Button onClick={() => { setEdits({}); save.reset() }}>Undo Changes</Button>}</div>
      </form>
    </Section>
  )
}

export function NewService({ project }: { project: Overview }) {
  useTitle(`New service · ${project.name}`)
  const [, go] = useLocation()
  const [type, setType] = useState<ServiceType>('web')
  const [name, setName] = useState('')
  const [draft, set] = useState(() => draftOf())
  const config = configOf(type, draft)
  const create = useAction(() => call<Service>('POST', `/projects/${enc(project.name)}/services`, { name, type, config }), {
    inline: true, refresh: ['overview'], done: `Created ${name}. Set its variables if it needs any, then deploy it.`, onDone: () => go(`/projects/${project.name}/services/${name}`),
  })
  const domain = project.url.replace(/^https?:\/\/[^.]+/, '') // with its leading dot
  return (
    <>
      <div className="head"><p><Link href={`/projects/${project.name}`}>All services of {project.name}</Link></p><h2>New service</h2></div>
      <form className="narrow" onSubmit={(e) => { e.preventDefault(); create.mutate() }}>
        <fieldset className="types"><legend>What is it?</legend>
          {(Object.keys(kinds) as ServiceType[]).map((t) => (
            <label key={t} className="check"><input type="radio" name="type" value={t} checked={type === t} onChange={() => setType(t)} /><span><strong>{kinds[t].name}</strong><br /><span className="muted">{kinds[t].what}</span></span></label>
          ))}
        </fieldset>
        <Field label="Name" name="service-name" autoComplete="off" spellCheck={false} required maxLength={40} pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" title="Lowercase letters, digits and hyphens" value={name} onChange={(e) => setName(e.target.value)}
          hint={!name ? 'Lowercase letters, digits and hyphens.' : type === 'web' || type === 'static' ? <>It will live at <strong translate="no">{project.name}-{name}{domain}</strong></> : type === 'private' ? <>The other services reach it at <strong translate="no">http://{name}:{draft.port || 3000}</strong></> : 'It has no address.'} />
        <Fields type={type} draft={draft} set={set} />
        <Problem>{problem(create.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={create.isPending} disabled={!config}>Create Service</Button><Link className="button" href={`/projects/${project.name}`}>Cancel</Link></div>
      </form>
    </>
  )
}

function Delete({ project, service: s }: { project: Overview; service: Service }) {
  const [, go] = useLocation()
  const [open, setOpen] = useState(false)
  const [disk, setDisk] = useState(!!s.config.diskPath)
  const [typed, setTyped] = useState('')
  const remove = useAction(() => call('DELETE', `/projects/${enc(project.name)}/services/${enc(s.name)}${disk ? '?deleteDisk=true' : ''}`), {
    inline: true, refresh: ['overview', 'deploys'], done: `Deleted ${s.name}.`, onDone: () => go(`/projects/${project.name}`),
  })
  // A disk can be left from before its path was cleared: only hanrel knows.
  const refused = remove.error instanceof ApiError && /deleteDisk/.test(remove.error.message)
  if (refused && !disk) { setDisk(true); remove.reset() }
  const close = () => { setOpen(false); setTyped(''); remove.reset() }
  const address = s.type !== 'worker' && s.type !== 'cron'
  return (
    <Section title="Delete this service">
      <p style={{ marginBottom: 12 }}>It stops at once, and its {address && 'address and '}variables go with it. Its deploys stay in the list.</p>
      <Button kind="danger" onClick={() => setOpen(true)}>Delete {s.name}</Button>
      <Dialog title={`Delete ${s.name}?`} open={open} onClose={close}>
        <form onSubmit={(e) => { e.preventDefault(); remove.mutate() }}>
          <p>This stops {s.name} and removes its {address && 'address, '}variables and images. It cannot be undone.</p>
          {disk && <p className="problem">It has a disk. Everything on that disk is deleted for good. There is no backup.</p>}
          <Problem>{problem(remove.error)}</Problem>
          <Field label={`Type ${s.name} to confirm`} name="confirm" autoComplete="off" spellCheck={false} autoFocus required value={typed} onChange={(e) => setTyped(e.target.value)} />
          <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="danger" type="submit" busy={remove.isPending} disabled={typed !== s.name}>{disk ? 'Delete Service and Disk' : 'Delete Service'}</Button></div>
        </form>
      </Dialog>
    </Section>
  )
}
