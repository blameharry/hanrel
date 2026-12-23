import { useState, type ReactNode } from 'react'
import { Link, useLocation, useSearchParams } from 'wouter'
import { call, enc } from '../api.ts'
import { megabytes, when } from '../format.ts'
import { fieldProblem, problem, useAction, useAllLinks, useBackups, useDatabases, useEnv, useKeptBackups, useOverview, useOwner, useProject, usePutDatabase } from '../queries.ts'
import { useReachable } from '../reach.ts'
import type { Database, DatabaseConfig, DatabaseStatus, Engine, LinkProperty, Overview } from '../types.ts'
import { Ago, Button, Copy, Dialog, Empty, Field, Loaded, Problem, Section, toast, useTitle } from '../ui.tsx'
import { useUnsaved } from '../unsaved.ts'
import { Backups, Bucket, Leftovers, OldVolumes, PreviewData, PreviewServers, Retention } from './backups.tsx'
import { SizeField, useShowRefusal, type Size } from './service.tsx'

export const engines: Record<Engine, { name: string; what: string; versions: string[]; key: string; port: number; user: string; database: string }> = {
  postgres: { name: 'Postgres', what: 'For the data your app must never lose. If in doubt, this one.', versions: ['18', '17', '16'], key: 'DATABASE_URL', port: 5432, user: 'app', database: 'app' },
  redis: { name: 'Redis', what: 'For caches, sessions and queues. It is written to disk too.', versions: ['8', '7'], key: 'REDIS_URL', port: 6379, user: 'default', database: '0' },
}
export const properties: Record<LinkProperty, string> = { url: 'Connection URL', host: 'Host', port: 'Port', user: 'User', password: 'Password', database: 'Database name' }
const names = (list: string[]) => new Intl.ListFormat('en').format(list)
const at = (project: string, db = '') => `/projects/${enc(project)}/databases${db && `/${enc(db)}`}`

const statuses: Record<DatabaseStatus, [look: string, word: string]> = {
  creating: ['starting', 'Creating'], available: ['live', 'Available'], restoring: ['starting', 'Restoring'], failed: ['failed', 'Failed'], deleting: ['starting', 'Deleting'],
}
export function DatabaseState({ db }: { db: Database }) {
  const { down } = useReachable()
  const [look, word] = db.status === 'deleting' && db.error ? ['failed', 'Could not be deleted'] : statuses[db.status]
  return <span className={`status ${down ? 'stale' : look}`}><i aria-hidden="true" />{down ? `Was ${word.toLowerCase()}` : word}</span>
}

export function DatabasesTab({ project }: { project: Overview }) {
  useTitle(`Databases · ${project.name}`)
  const q = useDatabases(project.name)
  const links = useAllLinks(project.name, project.services)
  const add = <Link className="button" href={`/projects/${project.name}/new-database`}>New Database</Link>
  return (
    <>
    <Section title="Databases" side={!!q.data?.length && add}>
      <Loaded q={q} rows={2}>{(list) => (list.length
        ? <ul className="ledger plain-rows">{list.map((d) => {
            const used = links?.filter((l) => l.database.id === d.id)
            return (
              <li key={d.id}>
                <div>
                  <div className="row"><h3 translate="no"><Link href={`/projects/${project.name}/databases/${d.name}`}>{d.name}</Link></h3><DatabaseState db={d} />{d.managedBy && <span className="pill">From hanrel.yaml</span>}</div>
                  {d.error && <p className="note bad">{d.status === 'available' ? 'It runs, but there is something to know about it. Open it to see what.' : 'Open it to see what went wrong.'}</p>}
                  {used && <p className="muted">{used.length ? <>Used by <span translate="no">{names([...new Set(used.map((l) => l.service))])}</span></> : 'No service uses it yet'}</p>}
                </div>
                <div className="end"><span className="muted">{engines[d.engine].name} {d.version}</span></div>
              </li>
            )
          })}</ul>
        : <Empty title="No databases yet"><p>Create a Postgres or Redis next to your app. hanrel hands its address to the services you choose, and backs it up every night.</p>{add}</Empty>)}
      </Loaded>
    </Section>
    <Bucket project={project} />
    <PreviewServers project={project} />
    <Leftovers project={project} />
    </>
  )
}

/** One database, at /projects/NAME/databases/DB. */
export function ProjectDatabase({ name, db }: { name: string; db: string }) {
  const q = useOverview()
  const { data: p } = useProject(name)
  if (q.data && !p) return <Empty page title="No such project"><Link className="button" href="/">Go to projects</Link></Empty>
  return <Loaded q={{ ...q, data: p }}>{(project) => <DatabasePage project={project} name={db} />}</Loaded>
}

function DatabasePage({ project, name }: { project: Overview; name: string }) {
  useTitle(`${name} · ${project.name}`)
  const q = useDatabases(project.name)
  return (
    <Loaded q={q}>{(all) => {
      const db = all.find((d) => d.name === name)
      if (!db) return <Empty page title="No such database"><p>{project.name} has no database called {name}.</p><Link className="button" href={`/projects/${project.name}/databases`}>All databases of {project.name}</Link></Empty>
      const going = db.status === 'deleting'
      return (
        <>
          <div className="head">
            <p><Link href={`/projects/${project.name}/databases`}>All databases of {project.name}</Link></p>
            <div className="row"><h1 className="clip" translate="no">{db.name}</h1></div>
            <div className="row facts"><DatabaseState db={db} /><span className="muted">{engines[db.engine].name} {db.version}, created <Ago at={db.createdAt} /></span>{db.managedBy && <span className="pill">From hanrel.yaml</span>}</div>
          </div>
          <Trouble project={project} db={db} />
          {!going && <Connection project={project} db={db} />}
          {!going && <Backups key={`${db.id} backups`} project={project} db={db} />}
          {!going && <Retention key={`${db.id} kept`} project={project} db={db} />}
          {!going && <DatabaseSettings key={db.id} project={project} db={db} />}
          {!going && <PreviewData project={project} db={db} />}
          {!going && <OldVolumes project={project} db={db} />}
          <DeleteDatabase project={project} db={db} />
        </>
      )
    }}</Loaded>
  )
}

const sentence = (s: string) => s.charAt(0).toUpperCase() + s.slice(1).replace(/[.\s]*$/, '.')
/**
 * What is wrong, in the server's words. An available database can have a
 * notice too, and it need not be harmless: its backup may not have loaded.
 */
function Trouble({ project, db }: { project: Overview; db: Database }) {
  const put = usePutDatabase(project.name)
  const again = useAction(() => call<Database>('PATCH', at(project.name, db.name), {}), { refresh: ['databases'], done: 'Trying again.', onDone: put })
  if (!db.error) return null
  if (db.status === 'available') return <p className="notice">{sentence(db.error)}</p>
  return (
    <>
      <Problem>{sentence(db.error)}</Problem>
      {db.status === 'failed' && <div className="row" style={{ marginTop: 14 }}><Button busy={again.isPending} onClick={() => again.mutate()}>Try Again</Button><span className="muted">hanrel also tries when it restarts.</span></div>}
    </>
  )
}

function Connection({ project, db }: { project: Overview; db: Database }) {
  const e = engines[db.engine]
  const all = useAllLinks(project.name, project.services)
  const used = all?.filter((l) => l.database.id === db.id)
  const [adding, setAdding] = useState(false)
  const unlink = useAction((l: { service: string; key: string }) => call('DELETE', `/projects/${enc(project.name)}/services/${enc(l.service)}/links/${enc(l.key)}`), {
    refresh: ['links'], done: (_, l) => `${l.service} loses ${l.key} at its next deploy.`,
  })
  return (
    <>
      <Section title="Used by" side={<Button onClick={() => setAdding(true)}>Link a Service</Button>}>
        {used && (used.length
          ? <ul className="ledger plain-rows">{used.map((l) => (
              <li key={`${l.service} ${l.key}`}>
                <p><Link href={`/projects/${project.name}/variables?service=${enc(l.service)}`} translate="no">{l.service}</Link> <span className="muted">gets the {properties[l.property].replace(/^./, (c) => c.toLowerCase())} as</span> <code translate="no">{l.key}</code></p>
                <div className="end">{l.managed ? <span className="muted">Set in hanrel.yaml</span> : <Button busy={unlink.isPending} onClick={() => unlink.mutate(l)} aria-label={`Unlink ${l.key} from ${l.service}`}>Unlink</Button>}</div>
              </li>
            ))}</ul>
          : <p className="muted">No service gets its address yet.</p>)}
        <p className="note" style={{ marginTop: 14 }}>A change reaches a service at its next deploy.</p>
      </Section>
      <Section title="Connection">
        <p className="muted" style={{ marginBottom: 14 }}>Only the services of {project.name} can reach it, inside this box. Nothing is open to the internet.</p>
        <ul className="ledger plain-rows">
          {([['Host', db.name], ['Port', String(e.port)], ['User', e.user], ['Database', e.database]] as const).map(([k, v]) => (
            <li key={k}><p>{k}</p><div className="end"><code translate="no">{v}</code><Copy text={v} label={`Copy ${k.toLowerCase()}`} /></div></li>
          ))}
          <li><div><p>Password</p><p className="note">Random and sealed. hanrel shows it to nobody, and hands it only to the services you link.</p></div></li>
        </ul>
      </Section>
      <Dialog title={`Link a service to ${db.name}`} open={adding} onClose={() => setAdding(false)}>
        {adding && <LinkForm project={project} db={db} close={() => setAdding(false)} />}
      </Dialog>
    </>
  )
}

function LinkForm({ project, db, close }: { project: Overview; db: Database; close: () => void }) {
  const [service, setService] = useState(project.services[0]!.name)
  const [property, setProperty] = useState<LinkProperty>('url')
  const [key, setKey] = useState(engines[db.engine].key)
  const env = useEnv(project.name, service).data
  const taken = useAllLinks(project.name, project.services)?.find((l) => l.service === service && l.key === key && l.database.id !== db.id)
  const byHand = env?.some((v) => v.key === key && v.environment === 'production')
  const link = useAction(() => call('PUT', `/projects/${enc(project.name)}/services/${enc(service)}/links/${enc(key)}`, { database: db.name, property }), {
    inline: true, refresh: ['links'], done: `${service} gets ${key} at its next deploy.`, onDone: close,
  })
  const refusal = fieldProblem(link.error, ['key'])
  return (
    <form onSubmit={(e) => { e.preventDefault(); link.mutate() }}>
      <Problem>{!refusal && problem(link.error)}</Problem>
      <div className="field"><label htmlFor="link-service">Service</label><select id="link-service" value={service} onChange={(e) => setService(e.target.value)}>{project.services.map((s) => <option key={s.id}>{s.name}</option>)}</select></div>
      <div className="field"><label htmlFor="link-property">What it gets</label><select id="link-property" value={property} onChange={(e) => setProperty(e.target.value as LinkProperty)}>{(Object.keys(properties) as LinkProperty[]).map((p) => <option key={p} value={p}>{properties[p]}</option>)}</select></div>
      <Field label="In the variable" name="key" className="mono" autoComplete="off" spellCheck={false} required pattern="[A-Za-z_][A-Za-z0-9_]*" title="Letters, digits and _, not starting with a digit" value={key} onChange={(e) => { link.reset(); setKey(e.target.value) }} error={refusal?.text}
        hint={taken ? `This replaces its link to ${taken.database.name}.` : undefined} />
      {byHand && <p className="note bad">{service} has a {key} that was set by hand, and that one wins. Remove it under Variables first.</p>}
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={link.isPending}>Link</Button></div>
    </form>
  )
}

const sizeOf = (c?: DatabaseConfig): Size => ({ cpuMillis: c?.cpuMillis ? String(c.cpuMillis / 1000) : '', memoryMB: c?.memoryMB ? String(c.memoryMB) : '' })
const limitsOf = (s: Size) => ({ cpuMillis: Math.round(Number(s.cpuMillis) * 1000), memoryMB: Number(s.memoryMB) })

function DatabaseSize({ size, set, refusal }: { size: Size; set: (s: Size) => void; refusal: { field: string; text: string } | null }) {
  const least = { cpuMillis: 0.1, memoryMB: 128 }
  return <SizeField size={size} set={set} text={(f, hint: ReactNode, more) => <Field label={f === 'cpuMillis' ? 'CPU' : 'Memory'} name={f} autoComplete="off" value={size[f]} onChange={(e) => set({ ...size, [f]: e.target.value })} hint={hint} error={refusal?.field === f ? refusal.text : undefined} {...more} min={least[f]} />} />
}

function DatabaseSettings({ project, db }: { project: Overview; db: Database }) {
  const put = usePutDatabase(project.name)
  // Only what was edited here, as for a service: saving never undoes a change
  // someone else made meanwhile.
  const [edits, setEdits] = useState<Partial<Size>>({})
  const base = sizeOf(db.config)
  const size = { ...base, ...edits }
  const changed = Object.fromEntries(Object.entries(limitsOf(size)).filter(([k, v]) => k in edits && v !== db.config[k as keyof Size]))
  const dirty = Object.keys(changed).length > 0
  useUnsaved(dirty)
  const save = useAction(() => call<Database>('PATCH', at(project.name, db.name), changed), {
    inline: true, refresh: ['databases'], done: 'Saved. The database restarts with its new size.', onDone: (d) => { put(d); setEdits({}) },
  })
  const refusal = fieldProblem(save.error, ['cpuMillis', 'memoryMB'])
  const form = useShowRefusal(refusal)
  if (db.managedBy) {
    return <Section title="Settings"><p className="muted">These come from <code>hanrel.yaml</code>: {db.config.cpuMillis ? db.config.cpuMillis / 1000 : 1} CPU and {megabytes(db.config.memoryMB || 1024)}. Change them there: the next push to {project.branch} applies them.</p></Section>
  }
  return (
    <Section title="Settings">
      <form ref={form} className="narrow" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
        <DatabaseSize size={size} set={(s) => { save.reset(); setEdits(Object.fromEntries(Object.entries(s).filter(([k, v]) => v !== base[k as keyof Size]))) }} refusal={refusal} />
        <p className="note">{db.engine === 'redis' ? 'Its data may use half of the memory. ' : ''}A new size restarts the database: its connections are cut, and it is away for a few seconds.</p>
        <Problem>{!refusal && problem(save.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={save.isPending} disabled={!dirty}>Save and Restart</Button>{dirty && <Button onClick={() => { setEdits({}); save.reset() }}>Undo Changes</Button>}</div>
      </form>
    </Section>
  )
}

export function NewDatabase({ project }: { project: Overview }) {
  useTitle(`New database · ${project.name}`)
  const [, go] = useLocation()
  const put = usePutDatabase(project.name)
  const [params, setParams] = useSearchParams()
  const stored = useBackups(project.name)
  const backups = stored.data?.filter((b) => b.status === 'done')
  const wanted = params.get('from')
  const own = backups?.find((b) => b.id === wanted)
  // Not one of this project's: then it can be one of a deleted project's.
  const kept = useKeptBackups(!!wanted && !!backups && !own)
  const from = own ?? kept.data?.find((b) => b.id === wanted && b.status === 'done')
  const owner = useOwner()
  const refused = !!from && !own && !owner
  // Asked for, but not here. Going on would make an empty database for someone
  // who believes that their data is in it.
  const missing = !!wanted && !from
  const [picked, setEngine] = useState<Engine>('postgres')
  const engine = from?.engine ?? picked
  const [version, setVersion] = useState('')
  const [name, setName] = useState('')
  const [size, setSize] = useState(sizeOf())
  const [services, setServices] = useState(() => project.services.filter((s) => s.primary).map((s) => s.name))
  const create = useAction(() => call<Database & { notLinked: string[] }>('POST', at(project.name), { name, engine, version, config: limitsOf(size), services, ...(from ? { restoreFrom: from.id } : {}) }), {
    inline: true, refresh: ['databases', 'links'],
    done: from ? `Creating ${name} from the backup.` : `Creating ${name}.`,
    onDone: ({ notLinked, ...db }) => { put(db); for (const why of notLinked) toast(`Not linked to ${why}.`, true); go(`/projects/${project.name}/databases/${db.name}`) },
  })
  const refusal = fieldProblem(create.error, ['name', 'cpuMillis', 'memoryMB'])
  const form = useShowRefusal(refusal && refusal.field === 'name' ? { ...refusal, field: 'database-name' } : refusal)
  const e = engines[engine]
  const versions = e.versions.filter((v) => !from || Number(v) >= Number(from.version)) // never into an older one
  return (
    <>
      <div className="head"><p><Link href={`/projects/${project.name}/databases`}>All databases of {project.name}</Link></p><h2>New database</h2></div>
      <form ref={form} className="narrow" onSubmit={(x) => { x.preventDefault(); create.mutate() }}>
        <fieldset className="types"><legend>What is it?</legend>
          {(Object.keys(engines) as Engine[]).map((k) => (
            <label key={k} className="check"><input type="radio" name="engine" value={k} checked={engine === k} disabled={!!wanted} onChange={() => { setEngine(k); setVersion('') }} /><span><strong>{engines[k].name}</strong><br /><span className="muted">{engines[k].what}</span></span></label>
          ))}
        </fieldset>
        <Field label="Name" name="database-name" autoComplete="off" spellCheck={false} required maxLength={63} pattern="[a-z0-9]([a-z0-9\-]*[a-z0-9])?" title="Lowercase letters, digits and hyphens" value={name} onChange={(x) => { create.reset(); setName(x.target.value) }} error={refusal?.field === 'name' ? refusal.text : undefined}
          hint={name ? <>Your services reach it at <strong translate="no">{name}:{e.port}</strong>. The name cannot change later.</> : 'Lowercase letters, digits and hyphens. It cannot change later.'} />
        <div className="field"><label htmlFor="db-version">Version</label><select id="db-version" value={version || versions[0]} onChange={(x) => setVersion(x.target.value)} aria-describedby="db-version-note">{versions.map((v, i) => <option key={v} value={v}>{e.name} {v}{i ? '' : ', the newest'}</option>)}</select><p id="db-version-note" className="note">It stays on this major version. To move to a newer one, make a new database from a backup.</p></div>
        {(!!wanted || !!backups?.some((b) => b.engine === engine)) && <div className="field"><label htmlFor="db-from">Start with</label>
          <select id="db-from" value={wanted ?? ''} aria-invalid={missing || undefined} aria-describedby="db-from-note" onChange={(x) => { setVersion(''); setEngine(engine); setParams(x.target.value ? { from: x.target.value } : {}, { replace: true }) }}>
            <option value="">Nothing in it</option>
            {missing && <option value={wanted}>The backup you chose</option>}
            {from && !own && <option value={from.id}>The backup of {from.databaseName} of the deleted project {from.projectName} from {when(from.startedAt)}</option>}
            {backups?.filter((b) => b.engine === engine).map((b) => <option key={b.id} value={b.id}>The backup of {b.databaseName} from {when(b.startedAt)}</option>)}
          </select>
          <p id="db-from-note" className={missing || refused ? 'note bad' : 'note'} role="status">{refused ? 'Only an owner of this team can use the backup of a deleted project.' : !missing ? from && 'A backup loads only into the engine it came from.' : stored.data && kept.data ? 'That backup is not there any more. Choose another, or nothing.' : stored.error || kept.error ? 'The list of backups did not load, so hanrel cannot use the one you chose. Try again in a moment.' : 'Looking for the backup you chose…'}</p></div>}
        <DatabaseSize size={size} set={(s) => { create.reset(); setSize(s) }} refusal={refusal} />
        <fieldset><legend>Hand its address to</legend>
          {project.services.map((s) => <label key={s.id} className="check"><input type="checkbox" checked={services.includes(s.name)} onChange={(x) => setServices(x.target.checked ? [...services, s.name] : services.filter((y) => y !== s.name))} /><span translate="no">{s.name}</span></label>)}
          <p className="note">They get it as <code translate="no">{e.key}</code> at their next deploy.</p>
        </fieldset>
        <Problem>{!refusal && problem(create.error)}</Problem>
        <div className="row"><Button kind="main" type="submit" busy={create.isPending} disabled={missing || refused}>Create Database</Button><Link className="button" href={`/projects/${project.name}/databases`}>Cancel</Link></div>
      </form>
    </>
  )
}

/** Something only an owner may do: members see that it exists, and who to ask. */
export function OwnerOnly({ children }: { children: (owner: boolean) => ReactNode }) {
  const owner = useOwner()
  return <>{children(owner)}{!owner && <p className="note" style={{ marginTop: 10 }}>Only an owner of this team can do this.</p>}</>
}

function DeleteDatabase({ project, db }: { project: Overview; db: Database }) {
  const [open, setOpen] = useState(false)
  const [typed, setTyped] = useState('')
  const [skip, setSkip] = useState(false)
  const used = useAllLinks(project.name, project.services)?.filter((l) => l.database.id === db.id)
  const stuck = db.status === 'deleting' && !!db.error
  // Any later step can fail too, and then some of the data may be gone.
  const noBackup = stuck && db.error.includes('final backup')
  const close = () => { setOpen(false); setTyped(''); setSkip(false); remove.reset() }
  const remove = useAction(() => call('DELETE', `${at(project.name, db.name)}?confirm=${enc(db.name)}${skip ? '&skipFinalBackup=true' : ''}`), {
    inline: true, refresh: ['databases', 'links', 'backups'], done: skip ? `Deleting ${db.name}, without a last backup.` : `Backing up ${db.name}, then deleting it.`, onDone: close,
  })
  if (db.status === 'deleting' && !stuck) return <p className="muted">hanrel is deleting it. This page says so if something stops that.</p>
  if (db.managedBy) return <Section title="Delete this database"><p className="muted"><code>hanrel.yaml</code> declares it. Take it out of the file first: that deletes nothing, and then you can delete it here.</p></Section>
  return (
    <Section title={stuck ? 'Not finished' : 'Delete this database'}>
      <p style={{ marginBottom: 12 }}>{noBackup ? 'The last backup failed, so the data is still there, but its links to services are gone. hanrel tries again when it restarts. Try again now, or go on without a backup.' : stuck ? 'hanrel could not finish deleting it, and tries again when it restarts. You can also try again now, or go on without a backup if that is what stops it.' : 'Its data goes for good. hanrel takes a last backup first, and keeps that until you delete it.'}</p>
      <OwnerOnly>{(owner) => <Button kind="danger" disabled={!owner} onClick={() => setOpen(true)}>Delete {db.name}</Button>}</OwnerOnly>
      <Dialog title={`Delete ${db.name}?`} open={open} onClose={close}>
        <form onSubmit={(e) => { e.preventDefault(); remove.mutate() }}>
          <p>This deletes everything in <strong translate="no">{db.name}</strong>, and the old volumes it set aside. It cannot be undone.</p>
          {!used && <p><strong>hanrel could not tell yet which services use it.</strong> Look under Used by first.</p>}
          {!!used?.length && <p><strong translate="no">{names([...new Set(used.map((l) => l.service))])}</strong> {new Set(used.map((l) => l.service)).size === 1 ? 'uses' : 'use'} it. What is running loses its connection, and {names([...new Set(used.map((l) => l.key))])} at the next deploy.</p>}
          {stuck && <label className="check"><input type="checkbox" checked={skip} onChange={(e) => setSkip(e.target.checked)} /><span>Go on without a last backup<br /><span className="muted">Only the backups you already have are left then.</span></span></label>}
          <Problem>{problem(remove.error)}</Problem>
          <Field label={`Type ${db.name} to confirm`} name="confirm" autoComplete="off" spellCheck={false} autoFocus required value={typed} onChange={(e) => setTyped(e.target.value)} />
          <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="danger" type="submit" busy={remove.isPending} disabled={typed !== db.name}>{skip ? 'Delete Without a Backup' : 'Back Up and Delete'}</Button></div>
        </form>
      </Dialog>
    </Section>
  )
}
