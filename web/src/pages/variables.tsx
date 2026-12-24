import { useState } from 'react'
import { Link, useSearchParams } from 'wouter'
import { ApiError, call, enc } from '../api.ts'
import { parseEnv } from '../format.ts'
import { problem, useAction, useEnv, useLinks, useServiceLinks } from '../queries.ts'
import type { Environment, Overview, ServiceLink } from '../types.ts'
import { properties } from './databases.tsx'
import { Button, Confirm, Dialog, Loaded, Problem, Section, useTitle } from '../ui.tsx'

/** The service variables belong to. */
interface Of { project: string; service: string }
const environments: Environment[] = ['production', 'preview']
const label = { production: 'Production', preview: 'Preview' }
const path = (of: Of, key: string, e: Environment, more = '') => `/projects/${enc(of.project)}/services/${enc(of.service)}/env/${enc(key)}${more}?environment=${e}`

export function VariablesTab({ project }: { project: Overview }) {
  useTitle(`Variables · ${project.name}`)
  const [params, setParams] = useSearchParams()
  const wanted = params.get('service')
  const service = (project.services.find((s) => s.name === wanted) ?? project.services[0]!).name
  const of = { project: project.name, service }
  const q = useEnv(project.name, service)
  const [adding, setAdding] = useState<{ key: string; env: Environment } | null>(null)
  const redeploy = useAction(() => call('POST', `/projects/${enc(project.name)}/services/${enc(service)}/deploys`, {}), { refresh: ['overview', 'deploys'], done: 'Deploying with the new variables.' })
  return (
    <Section title="Variables" side={<div className="row"><Button busy={redeploy.isPending} onClick={() => redeploy.mutate()}>Redeploy</Button><Button kind="main" onClick={() => setAdding({ key: '', env: 'production' })}>Add Variable</Button></div>}>
      {project.services.length > 1 && <div className="field narrow" style={{ marginBottom: 14 }}>
        <label htmlFor="env-service">Service</label>
        <select id="env-service" value={service} onChange={(e) => setParams({ service: e.target.value }, { replace: true })}>{project.services.map((s) => <option key={s.id}>{s.name}</option>)}</select>
      </div>}
      <p className="muted" style={{ marginBottom: 14 }}>Encrypted on this box. A change reaches your app on its next deploy.</p>
      <Loaded q={q}>{(list) => {
        const keys = [...new Set(list.map((v) => v.key))]
        if (!keys.length) return <p>No variables yet. Add an API key, a URL, anything your app reads from its environment.</p>
        return (
          <ul className="ledger vars">{keys.map((k) => (
            <li key={k}>
              <h3 className="mono" translate="no">{k}</h3>
              {environments.map((e) => (
                <div key={e} className="var">
                  <span className="muted">{label[e]}</span>
                  {list.some((v) => v.key === k && v.environment === e)
                    ? <Value key={service} of={of} name={k} env={e} fromFile={list.some((v) => v.key === k && v.environment === e && v.managedBy === 'blueprint')} edit={() => setAdding({ key: k, env: e })} />
                    : <Button kind="quiet" onClick={() => setAdding({ key: k, env: e })} aria-label={`Set ${k} for ${label[e]}`}>Set</Button>}
                </div>
              ))}
            </li>
          ))}</ul>
        )
      }}</Loaded>
      <Linked project={project.name} service={service} />
      <Addresses project={project.name} service={service} />
      <Dialog title={adding?.key ? `Set ${adding.key}` : 'Add variables'} open={!!adding} onClose={() => setAdding(null)}>
        {adding && <Editor of={of} start={adding} close={() => setAdding(null)} />}
      </Dialog>
    </Section>
  )
}

/** What the service gets from databases: no value to see or set here. */
function Linked({ project, service }: Of) {
  const list = useLinks(project, service).data
  if (!list?.length) return null
  return (
    <div className="stack" style={{ marginTop: 28 }}>
      <h3>From databases</h3>
      <ul className="ledger plain-rows">{list.map((l) => (
        <li key={l.key}><p className="mono" translate="no">{l.key}</p><div className="end"><Link href={`/projects/${project}/databases/${l.database.name}`}>{properties[l.property]} of {l.database.name}</Link></div></li>
      ))}</ul>
      <p className="note">In a preview these lead to the preview’s own databases. A variable of the same name that you set above wins.</p>
    </div>
  )
}

const parts: Record<ServiceLink['property'], string> = { url: 'Public URL', host: 'Host', port: 'Port', hostport: 'Host and port' }
/** What the service gets from the addresses of others: made in hanrel.yaml or with the CLI. */
function Addresses({ project, service }: Of) {
  const list = useServiceLinks(project, service).data
  if (!list?.length) return null
  return (
    <div className="stack" style={{ marginTop: 28 }}>
      <h3>From services</h3>
      <ul className="ledger plain-rows">{list.map((l) => (
        <li key={l.key}><p className="mono" translate="no">{l.key}</p><div className="end"><span>{parts[l.property]} of <Link href={`/projects/${project}/variables?service=${enc(l.service)}`} translate="no">{l.service}</Link>{l.managed && <span className="muted">, set in hanrel.yaml</span>}</span></div></li>
      ))}</ul>
      <p className="note">In a preview these are the addresses of the preview’s own services. A variable of the same name that you set above wins.</p>
    </div>
  )
}

function Value({ of: where, name, env, fromFile, edit }: { of: Of; name: string; env: Environment; fromFile: boolean; edit: () => void }) {
  const [shown, setShown] = useState<string | null>(null)
  const [removing, setRemoving] = useState(false)
  const reveal = useAction(() => call<{ value: string }>('POST', path(where, name, env, '/reveal')), {
    onDone: (r) => { setShown(r.value); setTimeout(() => setShown(null), 30_000) },
  })
  const remove = useAction(() => call('DELETE', path(where, name, env)), { refresh: ['env'], done: `Removed ${name} from ${label[env]}.`, onDone: () => setRemoving(false) })
  const of = `${name} for ${label[env]}`
  return (
    <div className="value">
      <code translate="no">{shown ?? <span aria-label="Hidden">••••••••</span>}</code>
      <Button kind="quiet" busy={reveal.isPending} onClick={() => (shown === null ? reveal.mutate() : setShown(null))} aria-label={`${shown === null ? 'Reveal' : 'Hide'} ${of}`}>{shown === null ? 'Reveal' : 'Hide'}</Button>
      {fromFile ? <span className="muted">Set in hanrel.yaml</span> : <>
        <Button kind="quiet" onClick={edit} aria-label={`Change ${of}`}>Change</Button>
        <Button kind="quiet" onClick={() => setRemoving(true)} aria-label={`Remove ${of}`}>Remove</Button>
      </>}
      {removing && <Confirm title={`Remove ${name}?`} action="Remove Variable" busy={remove.isPending} onConfirm={() => remove.mutate()} onClose={() => setRemoving(false)}><p>The next {label[env].toLowerCase()} deploy starts without it. hanrel does not keep a copy of the value.</p></Confirm>}
    </div>
  )
}

function Editor({ of, start, close }: { of: Of; start: { key: string; env: Environment }; close: () => void }) {
  const [key, setKey] = useState(start.key)
  const [value, setValue] = useState('')
  const [envs, setEnvs] = useState<Environment[]>([start.env])
  const paste = !start.key && /[=\n]/.test(key)
  const { pairs, bad } = parseEnv(paste ? key : '')
  const count = (n: number) => `${n} ${n === 1 ? 'variable' : 'variables'}`
  const save = useAction(async () => {
    const list = envs.flatMap((e) => (paste ? pairs : [{ key: key.trim(), value }]).map((p) => ({ ...p, e })))
    let saved = 0
    for (const p of list) {
      try {
        await call('PUT', path(of, p.key, p.e), { value: p.value })
      } catch (e) {
        if (e instanceof ApiError && list.length > 1) throw new ApiError(e.status, `Saved ${saved} of ${list.length}, then ${p.key} for ${label[p.e]} failed: ${e.message} Saving again is safe.`)
        throw e
      }
      saved++
    }
    return paste ? pairs.length : 1
  }, { inline: true, refresh: ['env'], done: (n) => `Saved ${count(n)}.`, onDone: close })
  const lines = `Line${bad.length === 1 ? '' : 's'} ${bad.slice(0, 5).join(', ')}${bad.length > 5 ? ` and ${bad.length - 5} more` : ''}`
  return (
    <form onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
      <Problem>{bad.length > 0 ? `${lines} cannot be read as NAME=value, so nothing will be saved. If a value spans several lines, put it in quotes.` : problem(save.error)}</Problem>
      {!start.key && <div className="field">
        <label htmlFor="env-key">Name</label>
        <textarea id="env-key" name="key" rows={paste ? Math.min(key.split('\n').length + 1, 10) : 1} autoComplete="off" spellCheck={false} required autoFocus placeholder="DATABASE_URL" value={key} onChange={(e) => setKey(e.target.value)} aria-describedby="env-key-note" aria-invalid={bad.length > 0 || undefined} />
        <p className="note" id="env-key-note" role="status">{!paste ? 'Or paste a whole .env file here.' : !bad.length && `${count(pairs.length)} found${pairs.length ? `: ${pairs.map((p) => p.key).join(', ')}` : ''}`}</p>
      </div>}
      {!paste && <div className="field"><label htmlFor="env-value">Value</label><textarea id="env-value" name="value" rows={3} autoComplete="off" spellCheck={false} autoFocus={!!start.key} value={value} onChange={(e) => setValue(e.target.value)} /></div>}
      <fieldset><legend>Use it in</legend>
        {environments.map((e) => <label key={e} className="check"><input type="checkbox" checked={envs.includes(e)} onChange={(x) => setEnvs(x.target.checked ? [...envs, e] : envs.filter((y) => y !== e))} /><span>{label[e]}</span></label>)}
      </fieldset>
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={save.isPending} disabled={!envs.length || (paste ? !pairs.length || bad.length > 0 : !value)}>Save</Button></div>
    </form>
  )
}
