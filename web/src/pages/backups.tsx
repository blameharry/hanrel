import { useState, type ReactNode } from 'react'
import { Link } from 'wouter'
import { ApiError, call, enc } from '../api.ts'
import { bytes, when } from '../format.ts'
import { fieldProblem, problem, unfinished, useAction, useBackups, useBackupTarget, useDatabases, useKeptBackups, useOverview, useOwner, usePreviewServers, usePutDatabase, useRestores, useVolumes } from '../queries.ts'
import type { AsideVolume, Backup, BackupTarget, Database, Overview } from '../types.ts'
import { Button, Confirm, Dialog, Field, Loaded, Problem, Section } from '../ui.tsx'
import { useUnsaved } from '../unsaved.ts'
import { useShowRefusal } from './service.tsx'

const base = (project: string) => `/projects/${enc(project)}`
const ownersOnly = 'Only an owner of this team can'

/** Asks for a name before something that cannot be undone. children say what is lost. */
export function Irreversible({ title, name, action, busy, error, onClose, onConfirm, children }: {
  title: string; name: string; action: string; busy: boolean; error: Error | null; onClose: () => void; onConfirm: () => void; children: ReactNode
}) {
  const [typed, setTyped] = useState('')
  return (
    <Dialog title={title} open onClose={onClose}>
      <form onSubmit={(e) => { e.preventDefault(); onConfirm() }}>
        {children}
        <Problem>{problem(error)}</Problem>
        <Field label={`Type ${name} to confirm`} name="confirm" autoComplete="off" spellCheck={false} autoFocus required value={typed} onChange={(e) => setTyped(e.target.value)} />
        <div className="actions"><Button onClick={onClose}>Cancel</Button><Button kind="danger" type="submit" busy={busy} disabled={typed !== name}>{action}</Button></div>
      </form>
    </Dialog>
  )
}

const kinds: Record<Backup['kind'], string> = { scheduled: 'Nightly', manual: 'Taken by hand', final: 'Taken before the database was deleted', restore: 'Taken before a restore' }
const looks: Record<Backup['status'], [look: string, word: string]> = { running: ['starting', 'Running'], done: ['live', 'Complete'], failed: ['failed', 'Failed'] }
const sentence = (s: string) => s.charAt(0).toUpperCase() + s.slice(1).replace(/[.\s]*$/, '.')

/** project is missing for those of deleted projects, which belong to the team. */
function BackupList({ project, list, actions }: { project?: Overview; list: Backup[]; actions: (b: Backup) => ReactNode }) {
  const [all, showAll] = useState(false)
  const owner = useOwner()
  const [deleting, setDeleting] = useState<Backup | null>(null)
  const [keepCopy, setKeepCopy] = useState(false)
  const remove = useAction((b: Backup) => call('DELETE', `${project ? base(project.name) : ''}/backups/${enc(b.id)}${keepCopy ? '?keepCopy=true' : ''}`), {
    inline: true, refresh: ['backups', 'kept'], done: keepCopy ? 'Deleted the backup here. A copy may still be in the bucket.' : 'Deleted the backup.', onDone: () => setDeleting(null),
  })
  // Only then, and only for these: a project that is there can change its bucket.
  const noBucket = !project && remove.error instanceof ApiError && remove.error.status === 502
  // The rest of that sentence is for the API; the checkbox says it here.
  const refusal = noBucket ? new ApiError(502, remove.error!.message.replace(/ Repeat with keepCopy.*$/, '')) : remove.error
  const shown = all ? list : list.slice(0, 10)
  return (
    <>
      <ul className="ledger plain-rows">{shown.map((b) => (
        <li key={b.id}>
          <div>
            <div className="row"><span className={`status ${looks[b.status][0]}`}><i aria-hidden="true" />{looks[b.status][1]}</span><strong>{when(b.startedAt)}</strong></div>
            <p className="muted">{kinds[b.kind]}{b.status === 'done' && <>, {bytes(b.size)}, {b.local && b.remote ? 'on this box and in the bucket' : b.remote ? 'only in the bucket' : 'only on this box'}</>}</p>
            {b.error && <p className="note bad">{b.status === 'done' ? 'Not copied to the bucket: ' : ''}{sentence(b.error)}</p>}
          </div>
          {b.status !== 'running' && <div className="end">{b.status === 'done' && actions(b)}<Button disabled={!owner} onClick={() => { remove.reset(); setKeepCopy(false); setDeleting(b) }} aria-label={`Delete the backup of ${when(b.startedAt)}`}>Delete</Button></div>}
        </li>
      ))}</ul>
      {list.length > shown.length && <div style={{ marginTop: 14 }}><Button onClick={() => showAll(true)}>Show All {list.length}</Button></div>}
      {deleting && <Irreversible title="Delete this backup?" name={deleting.databaseName} action="Delete Backup" busy={remove.isPending} error={refusal} onClose={() => setDeleting(null)} onConfirm={() => remove.mutate(deleting)}>
        <p>This deletes the backup of <strong translate="no">{deleting.databaseName}</strong> from {when(deleting.startedAt)}{deleting.remote && deleting.local ? ', here and in the bucket' : deleting.remote ? ' from the bucket' : ''}. You can never go back to that moment again.</p>
        {(noBucket || keepCopy) && <label className="check"><input type="checkbox" checked={keepCopy} onChange={(e) => setKeepCopy(e.target.checked)} /><span>Delete it here anyway<br /><span className="muted">The bucket cannot be reached, so a copy may stay there. hanrel forgets it then: delete it in the bucket yourself.</span></span></label>}
      </Irreversible>}
    </>
  )
}

/** The backups of one database, taking one now, and going back to one. */
export function Backups({ project, db }: { project: Overview; db: Database }) {
  const q = useBackups(project.name)
  const target = useBackupTarget(project.name).data
  const restores = useRestores(project.name, db.name).data
  const owner = useOwner()
  const [restoring, setRestoring] = useState<Backup | null>(null)
  const take = useAction(() => call('POST', `${base(project.name)}/databases/${enc(db.name)}/backups`), { refresh: ['backups'], done: `Backing up ${db.name}.` })
  const restore = useAction((b: Backup) => call('POST', `${base(project.name)}/databases/${enc(db.name)}/restore`, { backup: b.id, confirm: db.name }), {
    inline: true, refresh: ['databases', 'restores', 'backups'], done: `Restoring ${db.name}. What it holds now is backed up first.`, onDone: () => setRestoring(null),
  })
  const list = q.data?.filter((b) => b.databaseId === db.id)
  const running = !!list?.some((b) => b.status === 'running')
  const last = restores?.[0]
  const of = (id: string) => { const b = q.data?.find((x) => x.id === id); return b ? ` from ${when(b.startedAt)}` : '' }
  const works = db.status === 'available' || db.status === 'failed'
  return (
    <Section title="Backups" side={<Button busy={take.isPending} disabled={db.status !== 'available' || running} onClick={() => take.mutate()}>Back Up Now</Button>}>
      <p className="muted" style={{ marginBottom: 14 }}>
        hanrel takes one every night after 03:00 UTC. {target === null ? <>They are only on this box, on the same disk as the database: set a <Link href={`/projects/${project.name}/databases`}>bucket</Link> to survive losing it.</> : target && <>Each is copied to the bucket <span translate="no">{target.bucket}</span>.</>}
      </p>
      {last && unfinished(last) && <p className="notice" role="status">{last.fresh ? <>Loading the backup{of(last.backupId)} into it. It is ready when that is done.</> : <>Restoring the backup{of(last.backupId)}. If the database was available, it keeps answering with its old data until that is done, and <strong>what is written to it now is lost</strong>.</>}</p>}
      {last?.status === 'failed' && !db.error && <p className="note bad" style={{ marginBottom: 14 }}>The last restore{of(last.backupId)} did not work: {sentence(last.error)}</p>}
      {last?.status === 'done' && !last.fresh && <p className="note" style={{ marginBottom: 14 }}>Last restored {last.finishedAt && when(last.finishedAt)}, to the backup{of(last.backupId)}.</p>}
      <Loaded q={{ ...q, data: list }} rows={3}>{(mine) => (mine.length
        ? <BackupList project={project} list={mine} actions={(b) => <Button disabled={!owner || !works} onClick={() => { restore.reset(); setRestoring(b) }} aria-label={`Restore the backup of ${when(b.startedAt)}`}>Restore</Button>} />
        : <p className="muted">None yet.</p>)}
      </Loaded>
      {!owner && !!list?.length && <p className="note" style={{ marginTop: 14 }}>{ownersOnly} restore over a database or delete a backup. Anyone here can make a new database from a backup.</p>}
      {restoring && <Irreversible title={`Restore ${db.name}?`} name={db.name} action="Replace Its Data" busy={restore.isPending} error={restore.error} onClose={() => setRestoring(null)} onConfirm={() => restore.mutate(restoring)}>
        <p>This puts <strong translate="no">{db.name}</strong> back to {when(restoring.startedAt)}. Everything written to it since then is gone from it.</p>
        <p>hanrel backs up what it holds now first, and changes nothing if the restore fails. Its connections are cut at the end, and what your services write until then is lost.</p>
        <p>To look at the backup without touching {db.name}, <Link href={`/projects/${project.name}/new-database?from=${enc(restoring.id)}`}>make a new database from it</Link> instead.</p>
      </Irreversible>}
    </Section>
  )
}

/** How many nightly backups are kept. Keeping fewer deletes the oldest. */
export function Retention({ project, db }: { project: Overview; db: Database }) {
  const put = usePutDatabase(project.name)
  const owner = useOwner()
  const kept = db.config.backups || 7
  const [typed, setTyped] = useState<string | null>(null)
  const [asking, setAsking] = useState(false)
  const next = Number(typed ?? kept)
  const fewer = next < kept
  useUnsaved(next !== kept)
  const old = useBackups(project.name).data?.filter((b) => b.databaseId === db.id && b.status === 'done')
  const lost = old && (['scheduled', 'restore'] as const).reduce((n, k) => n + Math.max(old.filter((b) => b.kind === k).length - next, 0), 0)
  const save = useAction(() => call<Database>('PATCH', `${base(project.name)}/databases/${enc(db.name)}`, { backups: next }), {
    inline: true, refresh: ['databases'], done: `Keeping the newest ${next}.`, onDone: (d) => { put(d); setTyped(null); setAsking(false) },
  })
  const refusal = fieldProblem(save.error, ['backups'])
  return (
    <Section title="How many to keep">
      <form className="narrow" onSubmit={(e) => { e.preventDefault(); if (fewer) setAsking(true); else save.mutate() }}>
        <Field label="Nightly backups" name="backups" type="number" inputMode="numeric" min={1} max={365} required value={typed ?? String(kept)} onChange={(e) => { save.reset(); setTyped(e.target.value) }} error={refusal?.text}
          hint="Older ones are deleted. As many of those taken before a restore are kept. What you take by hand stays until you delete it." />
        <Problem>{!refusal && !asking && problem(save.error)}</Problem>
        {fewer && !owner && <p className="note bad">{ownersOnly} keep fewer, because that deletes backups.</p>}
        <div><Button type="submit" busy={save.isPending} disabled={next === kept || (fewer && !owner)}>Save</Button></div>
      </form>
      {asking && <Irreversible title={`Keep only ${next}?`} name={db.name} action="Keep Fewer" busy={save.isPending} error={save.error} onClose={() => { setAsking(false); save.reset() }} onConfirm={() => save.mutate()}>
        <p>From the next night on, hanrel keeps the newest {next} instead of {kept}. {lost === undefined ? 'What is older is deleted then, here and in the bucket, and cannot be brought back.' : lost ? <><strong>{lost === 1 ? 'The oldest backup is' : `The ${lost} oldest backups are`} deleted then</strong>, here and in the bucket, and cannot be brought back.</> : 'Nothing is deleted right away, but older days are no longer there to go back to.'}</p>
      </Irreversible>}
    </Section>
  )
}

/** What a new preview finds in its own copy of this database. */
export function PreviewData({ project, db }: { project: Overview; db: Database }) {
  const put = usePutDatabase(project.name)
  const owner = useOwner()
  const [asking, setAsking] = useState(false)
  const on = db.config.previewCopy
  const change = useAction((previewCopy: boolean) => call<Database>('PATCH', `${base(project.name)}/databases/${enc(db.name)}`, { previewCopy }), {
    refresh: ['databases'], done: (_, v) => (v ? 'New previews start with a copy of production.' : 'New previews start empty.'), onDone: (d) => { put(d); setAsking(false) },
  })
  if (db.engine === 'redis') return <Section title="In previews"><p className="muted">Each preview gets a small Redis of its own. It starts empty, and never sees this one.</p></Section>
  return (
    <Section title="In previews">
      <p className="muted" style={{ marginBottom: 14 }}>A preview never touches this database. It gets one of its own, on a small Postgres that the previews of {project.name} share.</p>
      <ul className="ledger plain-rows"><li>
        <div><p>A new preview starts {on ? 'with a copy of production, from the newest backup' : 'empty'}</p><p className="note">{on ? 'The code of every branch can read that copy. Previews of forks still start empty. Turning this off leaves the copies that are there until their previews close.' : 'Fill it with migrations and sample data: set a Preview setup command on the service that uses it, under Advanced.'}</p></div>
        <div className="end">{db.managedBy ? <span className="muted">Set in hanrel.yaml</span> : on
          ? <Button busy={change.isPending} onClick={() => change.mutate(false)}>Start Empty</Button>
          : <Button disabled={!owner} onClick={() => setAsking(true)}>Copy Production</Button>}</div>
      </li></ul>
      {!on && !owner && !db.managedBy && <p className="note" style={{ marginTop: 14 }}>{ownersOnly} give previews production’s data.</p>}
      {asking && <Confirm title="Give previews production’s data?" action="Copy Production" busy={change.isPending} onClose={() => setAsking(false)} onConfirm={() => change.mutate(true)}>
        <p>Every new preview of {project.name} then holds a copy of what is in <strong translate="no">{db.name}</strong>: your users’ data too. Whoever can push a branch can run code that reads it, and can send it anywhere.</p>
        <p>Previews of pull requests from forks never get it. The copy comes from the newest backup, so there has to be one.</p>
      </Confirm>}
    </Section>
  )
}

const reasons: Record<AsideVolume['reason'], string> = {
  replaced: 'What the database held before the last restore. The next restore deletes it.',
  unfinished: 'Left over from a first start that did not finish.',
  data: 'It holds data of this database, but is not the one in use.',
}
const unsure = 'It holds data of this database. hanrel cannot tell whether it is the current one.'
/** Disk space the database no longer uses. Nothing when there is none. */
export function OldVolumes({ project, db }: { project: Overview; db: Database }) {
  const { data } = useVolumes(project.name, db.name)
  const owner = useOwner()
  const [deleting, setDeleting] = useState<AsideVolume | null>(null)
  const remove = useAction((v: AsideVolume) => call('DELETE', `${base(project.name)}/databases/${enc(db.name)}/volumes/${enc(v.name)}`), { inline: true, refresh: ['volumes', 'databases'], done: 'Deleted the volume.', onDone: () => setDeleting(null) })
  if (!data?.length) return null
  // Only a database that runs has a volume that is surely the current one.
  const sure = db.status === 'available'
  const what = (v: AsideVolume) => (v.reason === 'data' && !sure ? unsure : reasons[v.reason])
  const size = (v: AsideVolume) => (v.sizeBytes === null ? 'size unknown' : bytes(v.sizeBytes))
  return (
    <Section title={sure ? 'Old volumes' : 'Volumes'}>
      <p className="muted" style={{ marginBottom: 14 }}>{sure ? 'Disk space that this database no longer uses. It is freed when the database is deleted, or here.' : 'What is on the disk for this database. One of these can hold its live data: do not delete one unless you know what is in it.'}</p>
      <ul className="ledger plain-rows">{data.map((v) => (
        <li key={v.name}>
          <div><p>{what(v)}</p><p className="muted"><code translate="no">{v.name}</code>, {size(v)}{/* Go's zero time: Docker does not know */ !v.createdAt.startsWith('0001') && `, from ${when(v.createdAt)}`}</p></div>
          <div className="end"><Button disabled={!owner} onClick={() => { remove.reset(); setDeleting(v) }} aria-label={`Delete the volume ${v.name}`}>Delete</Button></div>
        </li>
      ))}</ul>
      {!owner && <p className="note" style={{ marginTop: 14 }}>{ownersOnly} delete one.</p>}
      {deleting && <Irreversible title="Delete this volume?" name={db.name} action="Delete Volume" busy={remove.isPending} error={remove.error} onClose={() => setDeleting(null)} onConfirm={() => remove.mutate(deleting)}>
        <p>This deletes <code translate="no">{deleting.name}</code> ({size(deleting)}) with everything in it. {deleting.reason === 'unfinished' ? 'It never held data of yours.' : deleting.reason === 'data' && !sure ? <><strong>hanrel cannot tell whether this is the current data of {db.name}.</strong> If it is, you lose everything since the last backup.</> : 'It is not a backup, and there may be no other copy of what only it holds.'} It cannot be undone.</p>
      </Irreversible>}
    </Section>
  )
}

/** Where the backups of a project are copied to. */
export function Bucket({ project }: { project: Overview }) {
  const q = useBackupTarget(project.name)
  const owner = useOwner()
  const [editing, setEditing] = useState(false)
  const [removing, setRemoving] = useState(false)
  const remove = useAction(() => call('DELETE', `${base(project.name)}/backup-target`), { refresh: ['backup-target'], done: 'New backups stay on this box only.', onDone: () => setRemoving(false) })
  return (
    <Section title="Bucket for backups" side={q.data !== undefined && <Button disabled={!owner} onClick={() => setEditing(true)}>{q.data ? 'Change Bucket' : 'Set a Bucket'}</Button>}>
      <Loaded q={q} rows={1}>{(t) => (t
        ? <ul className="ledger plain-rows"><li><div><p translate="no">{t.bucket}{t.prefix && `/${t.prefix}`}</p><p className="muted">Every backup of {project.name} is copied to <span translate="no">{t.endpoint.replace('https://', '')}</span>, with the key <code translate="no">{t.accessKey}</code></p></div><div className="end"><Button disabled={!owner} onClick={() => setRemoving(true)}>Remove</Button></div></li></ul>
        : <p className="muted">None, so backups are only on this box, on the same disk as the databases. Set an S3 bucket, and they survive losing it.</p>)}
      </Loaded>
      {!owner && <p className="note" style={{ marginTop: 14 }}>{ownersOnly} choose the bucket: it receives all of the project’s data.</p>}
      <Dialog title={q.data ? 'Change the bucket' : 'Set a bucket'} open={editing} onClose={() => setEditing(false)}>
        {editing && <BucketForm project={project} was={q.data ?? null} close={() => setEditing(false)} />}
      </Dialog>
      {removing && <Confirm title="Stop copying backups?" action="Remove Bucket" busy={remove.isPending} onClose={() => setRemoving(false)} onConfirm={() => remove.mutate()}>
        <p>New backups are then only on this box. The copies in the bucket stay there, but hanrel forgets its key: it cannot restore from them or delete them until you set the bucket again.</p>
      </Confirm>}
    </Section>
  )
}

function BucketForm({ project, was, close }: { project: Overview; was: BackupTarget | null; close: () => void }) {
  const [f, set] = useState({ endpoint: was?.endpoint ?? '', region: was?.region ?? '', bucket: was?.bucket ?? '', prefix: was?.prefix ?? '', accessKey: was?.accessKey ?? '', secretKey: '' })
  const save = useAction(() => call('PUT', `${base(project.name)}/backup-target`, { ...f, endpoint: f.endpoint.trim().replace(/\/+$/, '') }), { inline: true, refresh: ['backup-target', 'backups'], done: 'hanrel could write to the bucket. Backups are copied there from now on.', onDone: close })
  const refusal = fieldProblem(save.error, Object.keys(f))
  const form = useShowRefusal(refusal)
  const field = (k: keyof typeof f, label: string, hint: string | undefined, more: object = {}) =>
    <Field label={label} name={k} autoComplete="off" spellCheck={false} required value={f[k]} onChange={(e) => { save.reset(); set({ ...f, [k]: e.target.value }) }} hint={hint} error={refusal?.field === k ? refusal.text : undefined} {...more} />
  return (
    <form ref={form} onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
      <p>Whoever can read this bucket can read all of the project’s data: the backups are not encrypted. Use a private one, and a key for nothing else.</p>
      {field('endpoint', 'Endpoint', 'https, at a public address.', { placeholder: 'https://s3.eu-central-1.amazonaws.com', inputMode: 'url' })}
      {field('region', 'Region', undefined, { placeholder: 'eu-central-1' })}
      {field('bucket', 'Bucket', undefined, { placeholder: 'acme-backups' })}
      {field('prefix', 'Folder in it', 'Empty: the top of the bucket.', { required: false, placeholder: 'hanrel' })}
      {field('accessKey', 'Access key', undefined)}
      {field('secretKey', 'Secret key', 'Sealed on this box, and never shown again.', { type: 'password', autoComplete: 'new-password' })}
      <Problem>{!refusal && problem(save.error)}</Problem>
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={save.isPending}>Check and Save</Button></div>
    </form>
  )
}

/** Backups outlive their database. Nothing when there are none of those. */
export function Leftovers({ project }: { project: Overview }) {
  const all = useBackups(project.name).data
  const dbs = useDatabases(project.name).data
  const list = dbs && all?.filter((b) => !dbs.some((d) => d.id === b.databaseId))
  if (!list?.length) return null
  return (
    <Section title="Backups of deleted databases">
      <p className="muted" style={{ marginBottom: 14 }}>They stay until an owner deletes them.</p>
      {[...new Set(list.map((b) => b.databaseId))].map((id) => {
        const mine = list.filter((b) => b.databaseId === id)
        return (
          <div key={id} className="stack" style={{ marginBottom: 20 }}>
            <h3 translate="no">{mine[0]!.databaseName}</h3>
            <BackupList project={project} list={mine} actions={(b) => <Link className="button" href={`/projects/${project.name}/new-database?from=${enc(b.id)}`} aria-label={`New database from the backup of ${when(b.startedAt)}`}>New Database</Link>} />
          </div>
        )
      })}
    </Section>
  )
}

/** The Postgres that previews share, once one of them needed it. */
export function PreviewServers({ project }: { project: Overview }) {
  const { data } = usePreviewServers(project.name)
  if (!data?.length) return null
  return (
    <Section title="Databases of previews">
      <p className="muted" style={{ marginBottom: 14 }}>The previews of {project.name} share a small Postgres of their own, never production’s. It goes with the last preview.</p>
      <ul className="ledger plain-rows">{data.map((s) => (
        <li key={s.version}>
          <div><p>Postgres {s.version}</p>{s.error && <p className="note bad">{sentence(s.error)} Close a preview that holds much data; the next push or visit tries again.</p>}</div>
          <div className="end"><span className="muted">{s.sizeBytes === null ? 'Up to' : `${bytes(s.sizeBytes)} of`} {bytes(s.limitBytes)}</span></div>
        </li>
      ))}</ul>
    </Section>
  )
}

/** Backups outlive their project too, for the team, until an owner deletes them. */
export function KeptBackups() {
  const q = useKeptBackups()
  const owner = useOwner()
  const projects = useOverview().data?.filter((p) => !p.deleting)
  const [picked, pick] = useState<Backup | null>(null)
  return (
    <Section title="Backups of deleted projects">
      <Loaded q={q} rows={3}>{(list) => {
        if (!list.length) return <p className="muted">None. When a project with a database is deleted, its backups are listed here.</p>
        // Two projects can have had the same name, one after the other.
        const groups = [...new Set(list.map((b) => b.databaseId))].map((id) => list.filter((b) => b.databaseId === id))
        return (
          <>
            <p className="muted" style={{ marginBottom: 14 }}>They stay until an owner deletes them. An owner can make a new database from one, in any project of this team.</p>
            {groups.map((mine) => (
              <div key={mine[0]!.databaseId} className="stack" style={{ marginBottom: 20 }}>
                <h3><span translate="no">{mine[0]!.databaseName}</span> <span className="muted">of <span translate="no">{mine[0]!.projectName}</span>, {mine[0]!.engine === 'redis' ? 'Redis' : 'Postgres'} {mine[0]!.version}</span></h3>
                <BackupList list={mine} actions={(b) => <Button disabled={!owner} onClick={() => pick(b)} aria-label={`New database from the backup of ${when(b.startedAt)}`}>New Database</Button>} />
              </div>
            ))}
            {!owner && <p className="note">{ownersOnly} use or delete one of these.</p>}
          </>
        )
      }}</Loaded>
      <Dialog title="In which project?" open={!!picked} onClose={() => pick(null)}>
        {picked && (projects?.length
          ? <ul className="ledger plain-rows">{projects.map((p) => <li key={p.id}><p translate="no">{p.name}</p><div className="end"><Link className="button" href={`/projects/${p.name}/new-database?from=${enc(picked.id)}`} aria-label={`Use It Here, in ${p.name}`}>Use It Here</Link></div></li>)}</ul>
          : <p>This team has no project to put it in. Make one first.</p>)}
      </Dialog>
    </Section>
  )
}
