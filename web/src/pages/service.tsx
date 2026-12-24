import { useEffect, useRef, useState, type ReactNode } from 'react'
import { Link, useLocation } from 'wouter'
import { ApiError, call, enc } from '../api.ts'
import { joinArgv, megabytes, parseArgv, scheduleWords, seconds, shortSha } from '../format.ts'
import { fieldProblem, problem, useAction, useDatabases, useEnv, useLinks, usePutService } from '../queries.ts'
import type { Overview, Service, ServiceConfig, ServiceType } from '../types.ts'
import { Button, Dialog, Empty, External, Field, Problem, Section, Status, useTitle } from '../ui.tsx'
import { useUnsaved } from '../unsaved.ts'
import { DeployButton } from './project.tsx'
import { FunctionList, Napping, Restarted, Unhealthy } from './sleep.tsx'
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
  if (!s) return <Empty page title="No such service"><p>{project.name} has no service called {name}.</p><Link className="button" href={`/projects/${project.name}`}>Back to {project.name}</Link></Empty>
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
          {s.live ? <Status status="live" sleep={s.live.sleep} /> : s.latest ? <Status status={s.latest.status} /> : <span className="muted">Never deployed</span>}
          <span className="muted">{kinds[s.type].name}</span>
          {s.url && <External href={s.url}>{s.url.replace(/^https?:\/\//, '')}</External>}
          {s.type === 'private' && <code translate="no">http://{s.name}:{s.config.port}</code>}
        </div>
        <Napping deploy={s.live} type={s.type} />
        <Restarted deploy={s.live} />
        <Unhealthy deploy={s.live} />
      </div>
      {s.type === 'web' && s.live && <FunctionList deploy={s.live} logs={`/projects/${project.name}/deploys/${s.live.id}`} />}
      {s.type === 'cron' && <Runs key={`${s.id} runs`} project={project} service={s} />}
      {s.managedBy
        ? <Section title="Settings"><p className="muted" style={{ marginBottom: 14 }}>These come from <code>hanrel.yaml</code>. Change them there: the next push to {project.branch} applies them.</p><ReadOnly service={s} /></Section>
        : <Settings key={s.id} project={project} service={s} />}
      {!s.managedBy && !s.primary && <Delete project={project} service={s} />}
      {s.primary && project.services.length > 1 && <p className="muted">This is the main service of {project.name}, so it cannot be deleted.</p>}
    </>
  )
}

const isSet = (v: unknown) => !!v && (typeof v !== 'object' || Object.keys(v).length > 0)
/**
 * The settings that differ from hanrel's defaults, as rows. One that this page
 * does not know, or that a service of this type has no field for, is listed
 * by its name: the page must never call a setting a default that is not.
 */
function ReadOnly({ service: s }: { service: Service }) {
  const known = fieldsOf(s.type)
  const rows: [string, ReactNode][] = known.map((f): [string, ReactNode] => [labels[f], shown(s.config, f)]).filter(([, v]) => v !== null)
  for (const [k, v] of Object.entries(s.config)) {
    if (k !== 'pids' && !known.includes(k as FieldName) && isSet(v)) rows.push([labels[k as FieldName] ?? k, <code key={k} translate="no">{typeof v === 'object' ? JSON.stringify(v) : String(v)}</code>])
  }
  return (
    <>
      {rows.length > 0 && <ul className="ledger plain-rows">{rows.map(([k, v]) => <li key={k}><p>{k}</p><div className="end" style={{ overflowWrap: 'anywhere' }}>{v}</div></li>)}</ul>}
      <p className="muted" style={{ marginTop: 14 }}>{s.config.pids && s.config.pids !== 512 ? `The file also limits it to ${s.config.pids} processes. ` : ''}{rows.length || s.config.pids ? 'Everything else is hanrel’s default.' : 'Everything is hanrel’s default.'}</p>
    </>
  )
}

// The process limit is left to the API and hanrel.yaml: nobody deploying an app wants to choose one.
type FieldName = Exclude<keyof ServiceConfig, 'pids'>
const labels: Record<FieldName, string> = {
  schedule: 'Schedule', port: 'Port', healthPath: 'Health check path', command: 'Command', rootDir: 'Directory', dockerfile: 'Dockerfile', publishPath: 'Publish',
  cpuMillis: 'CPU', memoryMB: 'Memory', diskPath: 'Disk', drainSeconds: 'Time to finish', timeoutSeconds: 'Time limit', previews: 'Runs in previews', sleep: 'Sleep', previewSeed: 'Preview setup', nextCacheRedis: 'Next.js cache',
}
const running: FieldName[] = ['cpuMillis', 'memoryMB', 'diskPath', 'drainSeconds']
const building: FieldName[] = ['command', 'rootDir', 'dockerfile']
/** The settings each type takes, in the order they are shown. */
export function fieldsOf(type: ServiceType): FieldName[] {
  switch (type) {
    case 'web': return ['port', 'healthPath', ...building, ...running, 'sleep', 'previewSeed', 'nextCacheRedis']
    case 'private': return ['port', 'healthPath', ...building, ...running, 'sleep', 'previewSeed']
    case 'worker': return [...building, ...running, 'previewSeed']
    case 'cron': return ['schedule', ...building, 'cpuMillis', 'memoryMB', 'diskPath', 'timeoutSeconds', 'previews']
    case 'static': return ['rootDir', 'publishPath', 'cpuMillis', 'memoryMB', 'drainSeconds', 'sleep']
  }
}

/** A setting as people read it, or null when it is the default. */
function shown(c: ServiceConfig, f: FieldName): ReactNode {
  switch (f) {
    case 'cpuMillis': return c.cpuMillis && c.cpuMillis !== 1000 ? `${c.cpuMillis / 1000} CPU` : null
    case 'memoryMB': return c.memoryMB && c.memoryMB !== 1024 ? megabytes(c.memoryMB) : null
    case 'drainSeconds': return c.drainSeconds && c.drainSeconds !== (c.diskPath ? 10 : 30) ? seconds(c.drainSeconds) : null
    case 'timeoutSeconds': return c.timeoutSeconds && c.timeoutSeconds !== 3600 ? seconds(c.timeoutSeconds) : null
    case 'command': return c.command.length ? <code translate="no">{joinArgv(c.command)}</code> : null
    case 'previewSeed': return c.previewSeed.length ? <code translate="no">{joinArgv(c.previewSeed)}</code> : null
    case 'previews': return c.previews ? 'Yes' : null
    case 'nextCacheRedis': return c.nextCacheRedis ? <>In the Redis <code translate="no">{c.nextCacheRedis}</code></> : null
    case 'sleep': return c.sleep ? naps[c.sleep] : null
    case 'port': return c.port && c.port !== 3000 ? <code>{c.port}</code> : null
    case 'schedule': return <>{scheduleWords(c.schedule)} <code>{c.schedule}</code></>
    default: return c[f] ? <code translate="no">{c[f]}</code> : null
  }
}

// ---- the form ----

/** What is typed. Empty means the default. */
export type Draft = Record<Exclude<FieldName, 'previews' | 'sleep'>, string> & Pick<ServiceConfig, 'previews' | 'sleep'>
const num = (n: number) => (n ? String(n) : '')
export function draftOf(c?: ServiceConfig): Draft {
  return {
    port: num(c?.port ?? 0), healthPath: c?.healthPath ?? '', command: joinArgv(c?.command ?? []), previewSeed: joinArgv(c?.previewSeed ?? []), rootDir: c?.rootDir ?? '', dockerfile: c?.dockerfile ?? '', publishPath: c?.publishPath ?? '',
    cpuMillis: c?.cpuMillis ? String(c.cpuMillis / 1000) : '', memoryMB: num(c?.memoryMB ?? 0), diskPath: c?.diskPath ?? '', drainSeconds: num(c?.drainSeconds ?? 0),
    schedule: c?.schedule ?? '', timeoutSeconds: num(c?.timeoutSeconds ?? 0), previews: c?.previews ?? false, sleep: c?.sleep ?? '', nextCacheRedis: c?.nextCacheRedis ?? '',
  }
}

/** The settings of a draft that a service of this type takes; null if its command cannot be read. */
export function configOf(type: ServiceType, d: Draft): Partial<ServiceConfig> | null {
  const command = parseArgv(d.command)
  const previewSeed = parseArgv(d.previewSeed)
  if (!command || !previewSeed) return null
  const all: Omit<ServiceConfig, 'pids'> = {
    port: Number(d.port), healthPath: d.healthPath.trim(), command, previewSeed, rootDir: d.rootDir.trim(), dockerfile: d.dockerfile.trim(), publishPath: d.publishPath.trim(),
    cpuMillis: Math.round(Number(d.cpuMillis) * 1000), memoryMB: Number(d.memoryMB), diskPath: d.diskPath.trim(), drainSeconds: Number(d.drainSeconds),
    schedule: d.schedule.trim().replace(/\s+/g, ' '), timeoutSeconds: Number(d.timeoutSeconds), previews: d.previews, sleep: d.sleep, nextCacheRedis: d.nextCacheRedis,
  }
  return Object.fromEntries(fieldsOf(type).map((f) => [f, all[f]]))
}

export type Refusal = { field: string; text: string } | null

/** Moves to the field hanrel refused, opening the section it is in. */
export function useShowRefusal(refusal: Refusal) {
  const form = useRef<HTMLFormElement>(null)
  const { field, text } = refusal ?? {}
  useEffect(() => {
    const input = field && form.current?.querySelector<HTMLElement>(`[name="${field === 'name' ? 'service-name' : field}"]`)
    if (!input) return
    unfold(input)
    input.focus()
  }, [field, text])
  return form
}
const unfold = (e: Element) => { const d = e.closest('details'); if (d) d.open = true }
/** Before the browser checks the form: it cannot point at a wrong field in a closed section. */
const showInvalid = (form: HTMLFormElement | null) => form?.querySelectorAll('details :invalid').forEach(unfold)

/** A section that starts open or closed; from then on only the reader, or an error in it, changes that. */
function Fold({ title, start, children }: { title: string; start: boolean; children: ReactNode }) {
  const [open] = useState(start)
  return <details open={open}><summary>{title}</summary><div className="stack">{children}</div></details>
}

function Fields({ project, service, type, draft: d, set, hadDisk, refusal }: { project: string; service?: string; type: ServiceType; draft: Draft; set: (d: Draft) => void; hadDisk?: boolean; refusal: Refusal }) {
  const wrong = (f: FieldName) => (refusal?.field === f ? refusal.text : undefined)
  const has = new Set(fieldsOf(type))
  const text = (f: Exclude<FieldName, 'previews' | 'sleep'>, hint: ReactNode, more: object = {}) => has.has(f) &&
    <Field label={labels[f]} name={f} autoComplete="off" spellCheck={false} value={d[f]} onChange={(e) => set({ ...d, [f]: e.target.value })} hint={hint} error={wrong(f)} {...more} />
  const whole = (min: number, max: number, placeholder: string) => ({ type: 'number', inputMode: 'numeric', min, max, step: 1, placeholder })
  return (
    <>
      {has.has('schedule') && <ScheduleField error={wrong('schedule')} value={d.schedule} onChange={(schedule) => set({ ...d, schedule })} />}
      {has.has('command') && <CommandField error={wrong('command')} cron={type === 'cron'} value={d.command} onChange={(command) => set({ ...d, command })} />}
      {text('port', <>What the app listens on. hanrel also sets <code>PORT</code> to it.</>, whole(1, 65535, '3000'))}
      {text('healthPath', type === 'private' ? 'Must answer with success before a deploy goes live. Empty: accepting a connection is enough.' : 'Must answer under 400 before a deploy goes live. Empty: any answer under 500 on / is enough.', { placeholder: '/healthz', pattern: '/.*', title: 'Starts with /' })}
      <SizeField size={d} set={(size) => set({ ...d, ...size })} text={text} />
      {has.has('sleep') && <SleepField type={type} value={d.sleep} onChange={(sleep) => set({ ...d, sleep })} />}
      <Fold title="Build" start={!!(d.rootDir || d.dockerfile || d.publishPath)}>
        {text('rootDir', 'The folder of the repo to build. Nothing outside it is included. Empty: the whole repo.', { placeholder: 'apps/api' })}
        {text('dockerfile', 'Inside that folder. Empty: hanrel works out how to build it.', { placeholder: 'Dockerfile' })}
        {text('publishPath', 'The folder with the finished files. Empty: out, dist or build.', { placeholder: 'dist' })}
      </Fold>
      {has.has('diskPath') && (
        <Fold title="Disk" start={!!d.diskPath || !!hadDisk}>
          {text('diskPath', 'Where files that must survive a deploy go. Empty: no disk.', { placeholder: '/data', pattern: '/.+', title: 'An absolute path, not /' })}
          {d.diskPath && type !== 'cron' && <p className="note">Two copies must never write one disk, so this service is down for a few seconds on each deploy, and for up to a minute more if the new version runs but never answers. Disks are not backed up yet.</p>}
          {!d.diskPath && hadDisk && <p className="note">The files stay on the box, out of the app’s reach. Set the path again to get them back.</p>}
        </Fold>
      )}
      <Fold title="Advanced" start={!!(d.drainSeconds || d.timeoutSeconds || d.previewSeed || d.nextCacheRedis)}>
        {text('drainSeconds', d.diskPath.trim() ? `With a disk, the old copy is told to stop at once and gets ${seconds(Number(d.drainSeconds) || 10)} to finish ${type === 'worker' ? 'its work' : 'open requests'}. The service is down meanwhile.` : `A replaced copy gets ${seconds(Number(d.drainSeconds) || 30)} to finish ${type === 'web' || type === 'private' ? 'open requests' : type === 'static' ? 'open downloads' : 'its work'} before it is stopped.`, whole(1, 300, d.diskPath.trim() ? '10' : '30'))}
        {text('previewSeed', parseArgv(d.previewSeed) ? 'A command that runs once in each new preview with a database, before this service first starts there. For migrations and sample data. Written like the command above.' : <span className="bad">A quote is not closed.</span>, { className: 'mono', placeholder: 'npm run db:seed' })}
        {text('timeoutSeconds', `A run that takes longer than ${seconds(Number(d.timeoutSeconds) || 3600)} is ended.`, whole(1, 86400, '3600'))}
        {has.has('nextCacheRedis') && <NextCacheField project={project} service={service} value={d.nextCacheRedis} onChange={(nextCacheRedis) => set({ ...d, nextCacheRedis })} error={wrong('nextCacheRedis')} />}
      </Fold>
      {has.has('previews') && <label className="check"><input type="checkbox" checked={d.previews} onChange={(e) => set({ ...d, previews: e.target.checked })} /><span>Run it in previews too<br /><span className="muted">Every open preview then runs it on the same schedule.</span></span></label>}
    </>
  )
}

/** The app would take a REDIS_URL for its own data, which must not end up in the cache's Redis. */
const cacheKey = 'NEXT_CACHE_REDIS_URL'
/** service is missing while it is being created: it has no links then. */
function NextCacheField({ project, service, value, onChange, error }: { project: string; service?: string; value: string; onChange: (v: string) => void; error?: string }) {
  const dbs = useDatabases(project).data
  const redis = dbs?.filter((d) => d.engine === 'redis').map((d) => d.name)
  const gone = !!value && !!redis && !redis.includes(value)
  return (
    <div className="field">
      <label htmlFor="next-cache">Next.js cache</label>
      <select id="next-cache" name="nextCacheRedis" value={value} onChange={(e) => onChange(e.target.value)} aria-invalid={!!error || gone || undefined} aria-describedby="next-cache-note">
        <option value="">On disk</option>
        {value && !redis?.includes(value) && <option value={value}>{gone ? `In ${value}, which is not there` : `In ${value}`}</option>}
        {redis?.map((n) => <option key={n} value={n}>In the Redis {n}</option>)}
      </select>
      <div id="next-cache-note" className="stack">
        {error && <p className="note bad">{error}</p>}
        <p className="note">Only for Next.js apps. The cache on disk already survives deploys, so most apps need nothing else.</p>
        {value && <p className="note">A full Redis can push out your app’s own data, such as login sessions: use a separate Redis for the cache.</p>}
        {gone ? <p className="note bad">This project has no Redis called {value}, so the cache is on disk.</p>
          : value && (service ? <CacheLink project={project} service={service} redis={value} /> : <p className="note">It also needs a link to that Redis. You can make it on the service’s page, once the service is there.</p>)}
      </div>
    </div>
  )
}

/** Without a link the service has no password for the Redis, and the setting does nothing. */
function CacheLink({ project, service, redis }: { project: string; service: string; redis: string }) {
  const links = useLinks(project, service).data
  const env = useEnv(project, service).data
  const link = useAction(() => call('PUT', `/projects/${enc(project)}/services/${enc(service)}/links/${cacheKey}`, { database: redis }), { refresh: ['links'], done: `Linked ${service} to ${redis}. It counts from the next deploy.` })
  // A variable set by hand under the same name hides a link.
  const counts = (key: string) => !env?.some((v) => v.key === key && v.environment === 'production')
  if (!links || !env || links.some((l) => l.database.name === redis && (l.property === 'url' || l.property === 'password') && counts(l.key))) return null
  return (
    <>
      <p className="note bad">{service} has no link to {redis} with its URL or password, so the cache stays on disk.</p>
      <div className="row"><Button busy={link.isPending} onClick={() => link.mutate()}>Link {redis}</Button><span className="note">As <code translate="no">{cacheKey}</code>, so that your app does not take it for its own Redis.</span></div>
    </>
  )
}

const naps: Record<ServiceConfig['sleep'], string> = { '': 'In previews only', on: 'In production too', off: 'Never' }
function SleepField({ type, value, onChange }: { type: ServiceType; value: ServiceConfig['sleep']; onChange: (v: ServiceConfig['sleep']) => void }) {
  return (
    <div className="stack">
      <fieldset aria-describedby="sleep-note"><legend>Sleep when nobody visits</legend>
        <div className="row">{(['', 'on', 'off'] as const).map((v) => <button key={v} type="button" className="pill pick" aria-pressed={value === v} onClick={() => onChange(v)}>{naps[v]}</button>)}</div>
      </fieldset>
      <p id="sleep-note" className="note">{value === 'off' ? 'It keeps its memory and CPU all the time, in every preview too.'
        : type === 'private' ? 'It sleeps and wakes together with the web services of this project, but stays awake if a worker, a cron job or a service that never sleeps could call it.'
        : 'After 5 minutes without a visit it pauses, and after 30 it stops and frees its memory. Waking up rarely takes more than a second.'}</p>
      {value === 'on' && type === 'web' && <p className="note">Timers and queues inside it stop while it sleeps, and only a visit to its public address wakes it, not a call from another service.</p>}
    </div>
  )
}

/** CPU and memory together. Empty is hanrel's default, 1 CPU and 1 GB. */
const sizes: [cpu: string, memory: string, words: string][] = [['0.5', '512', '0.5 CPU, 512 MB'], ['', '', '1 CPU, 1 GB'], ['2', '4096', '2 CPU, 4 GB']]
export type Size = Pick<Draft, 'cpuMillis' | 'memoryMB'>
export function SizeField({ size: d, set, text }: { size: Size; set: (d: Size) => void; text: (f: keyof Size, hint: ReactNode, more: object) => ReactNode }) {
  const at = sizes.findIndex(([c, m]) => (d.cpuMillis || '1') === (c || '1') && (d.memoryMB || '1024') === (m || '1024'))
  const [picked, setPicked] = useState(false)
  const custom = picked || at < 0
  return (
    <div className="stack">
      <fieldset><legend>Size</legend>
        <div className="row">
          {sizes.map(([cpuMillis, memoryMB, words], i) => <button key={words} type="button" className="pill pick" aria-pressed={!custom && at === i} onClick={() => { setPicked(false); set({ cpuMillis, memoryMB }) }}>{words}</button>)}
          <button type="button" className="pill pick" aria-pressed={custom} onClick={() => setPicked(true)}>Custom</button>
        </div>
      </fieldset>
      {custom && (
        <div className="halves">
          {text('cpuMillis', 'CPUs, such as 0.25', { type: 'number', inputMode: 'decimal', min: 0.05, max: 256, step: 0.001, placeholder: '1' })}
          {text('memoryMB', Number(d.memoryMB) >= 1024 ? `MB, so ${megabytes(Number(d.memoryMB))}` : 'MB', { type: 'number', inputMode: 'numeric', min: 16, max: 1 << 20, step: 1, placeholder: '1024' })}
        </div>
      )}
    </div>
  )
}

const presets = ['*/15 * * * *', '0 * * * *', '0 6 * * *', '0 6 * * 1', '0 6 1 * *']
function ScheduleField({ value, onChange, error }: { value: string; onChange: (v: string) => void; error?: string }) {
  return (
    <div className="stack">
      <Field label={labels.schedule} name="schedule" className="mono" autoComplete="off" spellCheck={false} required value={value} onChange={(e) => onChange(e.target.value)} placeholder="0 6 * * *" error={error} hint={scheduleWords(value) ?? 'Minute, hour, day of month, month, day of week. In UTC.'} />
      <div className="row" role="group" aria-label="Common schedules">{presets.map((p) => <button key={p} type="button" className="pill pick" aria-pressed={value.trim() === p} onClick={() => onChange(p)}>{scheduleWords(p)}</button>)}</div>
    </div>
  )
}

function CommandField({ value, onChange, cron, error }: { value: string; onChange: (v: string) => void; cron: boolean; error?: string }) {
  const argv = parseArgv(value)
  const shell = argv?.find((a) => /^(&&|\|\|?|;|>>?|<|&)$/.test(a) || /^\$[A-Za-z_({]/.test(a))
  return (
    <div className="stack">
      <Field
        label={labels.command} name="command" className="mono" autoComplete="off" spellCheck={false} value={value} onChange={(e) => onChange(e.target.value)} placeholder={cron ? 'node digest.js' : 'node server.js'}
        error={argv ? error : 'A quote is not closed.'} hint={argv?.length ? <>Runs {argv.map((a, i) => <code key={i} className="arg" translate="no">{a || ' '}</code>)}</> : 'Empty: detected from your repo.'}
      />
      {shell && <p className="note bad">There is no shell, so <code>{shell}</code> is handed to the program as it is. To use one, write <code>sh -c '…'</code>.</p>}
    </div>
  )
}

function Settings({ project, service: s }: { project: Overview; service: Service }) {
  // Only what was edited here: everything else follows hanrel, so saving never
  // undoes a change someone else made meanwhile.
  const [edits, setEdits] = useState<Partial<Draft>>({})
  const { put } = usePutService(project.name)
  const base = draftOf(s.config)
  const draft = { ...base, ...edits }
  const set = (d: Draft) => {
    if (refusal && d[refusal.field as keyof Draft] !== draft[refusal.field as keyof Draft]) save.reset()
    setEdits(Object.fromEntries(Object.entries(d).filter(([k, v]) => v !== base[k as keyof Draft])))
  }
  const config = configOf(s.type, draft)
  const changed = config && Object.fromEntries(Object.entries(config).filter(([k, v]) => JSON.stringify(v) !== JSON.stringify(s.config[k as FieldName])))
  const dirty = !config || Object.keys(changed!).length > 0
  useUnsaved(dirty)
  const save = useAction(() => call<Service>('PATCH', `/projects/${enc(project.name)}/services/${enc(s.name)}`, changed), {
    inline: true, refresh: ['overview'], done: 'Saved. It applies at the next deploy.', onDone: (saved) => { put(saved); setEdits({}) },
  })
  const refusal = fieldProblem(save.error, fieldsOf(s.type))
  const form = useShowRefusal(refusal)
  // What runs keeps the settings it was deployed with.
  const waiting = !dirty && s.live && (Object.keys(s.config) as (keyof ServiceConfig)[]).some((f) => JSON.stringify(s.live!.config[f]) !== JSON.stringify(s.config[f]))
  return (
    <Section title="Settings">
      {s.leftBlueprint && <p className="muted" style={{ marginBottom: 14 }}><code>hanrel.yaml</code> stopped declaring this service at <code>{shortSha(s.leftBlueprint)}</code>. It runs on as it was, and is yours to change or delete here.</p>}
      {waiting && <p className="notice">What is running still has its old settings. Deploy to apply the saved ones.</p>}
      <form ref={form} className="narrow" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
        <Fields project={project.name} service={s.name} type={s.type} draft={draft} set={set} hadDisk={!!s.config.diskPath} refusal={refusal} />
        <Problem>{!refusal && problem(save.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={save.isPending} disabled={!config || !dirty} onClick={() => showInvalid(form.current)}>Save Settings</Button>{dirty && <Button onClick={() => { setEdits({}); save.reset() }}>Undo Changes</Button>}</div>
      </form>
    </Section>
  )
}

export function NewService({ project }: { project: Overview }) {
  useTitle(`New service · ${project.name}`)
  const [, go] = useLocation()
  const [type, setType] = useState<ServiceType>('web')
  const [name, setName] = useState('')
  const [draft, setDraft] = useState(() => draftOf())
  const { put } = usePutService(project.name)
  const config = configOf(type, draft)
  const create = useAction(() => call<Service>('POST', `/projects/${enc(project.name)}/services`, { name, type, config }), {
    inline: true, refresh: ['overview'], done: `Created ${name}. Set its variables if it needs any, then deploy it.`, onDone: (made) => { put(made); go(`/projects/${project.name}/services/${made.name}`) },
  })
  const refusal = fieldProblem(create.error, ['name', ...fieldsOf(type)])
  const form = useShowRefusal(refusal)
  const set = (d: Draft) => {
    if (refusal && refusal.field !== 'name' && d[refusal.field as keyof Draft] !== draft[refusal.field as keyof Draft]) create.reset()
    setDraft(d)
  }
  const domain = project.url.replace(/^https?:\/\/[^.]+/, '') // with its leading dot
  return (
    <>
      <div className="head"><p><Link href={`/projects/${project.name}`}>All services of {project.name}</Link></p><h2>New service</h2></div>
      <form ref={form} className="narrow" onSubmit={(e) => { e.preventDefault(); create.mutate() }}>
        <fieldset className="types"><legend>What is it?</legend>
          {(Object.keys(kinds) as ServiceType[]).map((t) => (
            <label key={t} className="check"><input type="radio" name="type" value={t} checked={type === t} onChange={() => setType(t)} /><span><strong>{kinds[t].name}</strong><br /><span className="muted">{kinds[t].what}</span></span></label>
          ))}
        </fieldset>
        <Field label="Name" name="service-name" autoComplete="off" spellCheck={false} required maxLength={40} pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" title="Lowercase letters, digits and hyphens" value={name} onChange={(e) => { if (refusal?.field === 'name') create.reset(); setName(e.target.value) }} error={refusal?.field === 'name' ? refusal.text : undefined}
          hint={!name ? 'Lowercase letters, digits and hyphens.' : type === 'web' || type === 'static' ? <>It will live at <strong translate="no">{project.name}-{name}{domain}</strong></> : type === 'private' ? <>The other services reach it at <strong translate="no">http://{name}:{draft.port || 3000}</strong></> : 'It has no address.'} />
        <Fields project={project.name} type={type} draft={draft} set={set} refusal={refusal} />
        <Problem>{!refusal && problem(create.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={create.isPending} disabled={!config} onClick={() => showInvalid(form.current)}>Create Service</Button><Link className="button" href={`/projects/${project.name}`}>Cancel</Link></div>
      </form>
    </>
  )
}

function Delete({ project, service: s }: { project: Overview; service: Service }) {
  const [, go] = useLocation()
  const [open, setOpen] = useState(false)
  const [disk, setDisk] = useState(!!s.config.diskPath)
  const { drop } = usePutService(project.name)
  const [typed, setTyped] = useState('')
  const remove = useAction(() => call('DELETE', `/projects/${enc(project.name)}/services/${enc(s.name)}${disk ? '?deleteDisk=true' : ''}`), {
    inline: true, refresh: ['overview', 'deploys'], done: `Deleted ${s.name}.`, onDone: () => { drop(s.id); go(`/projects/${project.name}`) },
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
          <p>This stops {s.name}, here and in every preview, and removes its {address && 'address, '}variables{s.type === 'cron' && ', run history'} and images. It cannot be undone.</p>
          {disk && <p className="problem">It has a disk. Everything on that disk is deleted for good. There is no backup.</p>}
          <Problem>{problem(remove.error)}</Problem>
          <Field label={`Type ${s.name} to confirm`} name="confirm" autoComplete="off" spellCheck={false} autoFocus required value={typed} onChange={(e) => setTyped(e.target.value)} />
          <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="danger" type="submit" busy={remove.isPending} disabled={typed !== s.name}>{disk ? 'Delete Service and Disk' : 'Delete Service'}</Button></div>
        </form>
      </Dialog>
    </Section>
  )
}
