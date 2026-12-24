import { useState } from 'react'
import { call, enc } from '../api.ts'
import { problem, useAction, useWebhooks } from '../queries.ts'
import type { AlertKind, Team, Webhook } from '../types.ts'
import { Ago, Button, Confirm, Dialog, Field, Loaded, Problem, Section, toast } from '../ui.tsx'

const kinds: [AlertKind, string, string][] = [
  ['deploy', 'Deploys', 'A production deploy fails'],
  ['app', 'Apps', 'A live app crashes, runs out of memory or does not answer'],
  ['database', 'Databases', 'A database crashes or does not start'],
  ['backup', 'Backups', 'A nightly backup fails, or its copy to the bucket'],
  ['cron', 'Cron jobs', 'A cron run fails'],
  ['disk', 'Server disk', 'This server is low on disk space'],
]
const formats = { discord: 'Discord', slack: 'Slack', json: 'Plain JSON' }

const told = (w: Webhook) => (w.kinds.length === 0 ? 'Nothing is switched on' : new Intl.ListFormat('en').format(kinds.filter(([k]) => w.kinds.includes(k)).map(([, name], i) => (i ? name.toLowerCase() : name)))) + (w.previews ? ', also of previews' : '')

export function Alerts({ team }: { team: Team }) {
  const owner = team.role === 'owner'
  const q = useWebhooks()
  const [editing, setEditing] = useState<Webhook | 'new' | null>(null)
  const [removing, setRemoving] = useState<Webhook | null>(null)
  const test = useAction((w: Webhook) => call('POST', `/alerts/webhooks/${enc(w.id)}/test`), { refresh: ['webhooks'], done: (_, w) => `${w.name} took the test. Look for it there.` })
  const remove = useAction((w: Webhook) => call('DELETE', `/alerts/webhooks/${enc(w.id)}`), { refresh: ['webhooks'], done: (_, w) => `Removed ${w.name}.`, onDone: () => setRemoving(null) })
  return (
    <Section title="Alerts" side={owner && <Button kind="main" onClick={() => setEditing('new')}>Add Webhook</Button>}>
      <p className="muted" style={{ marginBottom: 14 }}>hanrel writes to a chat when something of this team breaks, and once more when it is fine again. If this server itself is down, nothing can be sent: let a service elsewhere watch it.</p>
      <Loaded q={q}>{(list) => list.length
        ? <ul className="ledger people">{list.map((w) => (
            <li key={w.id}>
              <div>
                <p className="row"><strong className="clip">{w.name}</strong><span className="pill">{formats[w.format]}</span></p>
                <p className="muted"><span translate="no">{w.host}</span>. {told(w)}. {!w.error && (w.sentAt ? <>Last message <Ago at={w.sentAt} />.</> : 'No message yet.')}</p>
                {w.error && <p className="note bad" style={{ overflowWrap: 'anywhere' }}>The last message{w.failedAt && <>, <Ago at={w.failedAt} />,</>} did not arrive: {w.error}</p>}
              </div>
              {owner && <div className="end">
                <Button busy={test.isPending && test.variables?.id === w.id} onClick={() => test.mutate(w)} aria-label={`Send a test to ${w.name}`}>Send Test</Button>
                <Button onClick={() => setEditing(w)} aria-label={`Edit ${w.name}`}>Edit</Button>
                <Button onClick={() => setRemoving(w)} aria-label={`Remove ${w.name}`}>Remove</Button>
              </div>}
            </li>
          ))}</ul>
        : <p>No webhooks yet, so nobody is told.{!owner && ' An owner of this team can add one.'}</p>}</Loaded>
      <Dialog title={editing === 'new' ? 'Add a webhook' : 'Edit the webhook'} open={!!editing} onClose={() => setEditing(null)}>{editing && <WebhookForm team={team} webhook={editing === 'new' ? null : editing} close={() => setEditing(null)} />}</Dialog>
      {removing && <Confirm title={`Remove ${removing.name}?`} action="Remove Webhook" busy={remove.isPending} onConfirm={() => remove.mutate(removing)} onClose={() => setRemoving(null)}><p>It gets no more alerts. hanrel forgets its address.</p></Confirm>}
    </Section>
  )
}

function WebhookForm({ team, webhook, close }: { team: Team; webhook: Webhook | null; close: () => void }) {
  const offered = kinds.filter(([k]) => k !== 'disk' || team.id === 'default')
  const [f, set] = useState({ name: webhook?.name ?? '', url: '', format: webhook?.format ?? '', kinds: webhook?.kinds ?? offered.map(([k]) => k), previews: webhook?.previews ?? false })
  // A new address can be of another service, so its format is picked anew, unless someone chose one.
  const [chosen, setChosen] = useState(false)
  const setUrl = (url: string) => set({ ...f, url, format: chosen ? f.format : url ? '' : webhook?.format ?? '' })
  const save = useAction(() => {
    const { url, format, name, ...rest } = f
    const body = { ...rest, ...(name.trim() && { name: name.trim() }), ...(url && { url: url.trim() }), ...(format && { format }) }
    return call<{ alreadyOpen: number }>(webhook ? 'PATCH' : 'POST', `/alerts/webhooks${webhook ? `/${enc(webhook.id)}` : ''}`, body)
  }, {
    inline: true, refresh: ['webhooks'],
    onDone: (r) => {
      const n = r.alreadyOpen
      toast((webhook ? 'Saved.' : 'Added. Send a test to see that it arrives.') + (n ? ` ${n === 1 ? 'One problem was' : `${n} problems were`} there before and will not be sent.` : ''))
      close()
    },
  })
  const pick = (k: AlertKind, on: boolean) => set({ ...f, kinds: on ? [...f.kinds, k] : f.kinds.filter((x) => x !== k) })
  return (
    <form onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
      <Problem>{problem(save.error)}</Problem>
      <Field label={webhook ? 'New webhook URL' : 'Webhook URL'} type="password" name="webhook-url" autoComplete="off" spellCheck={false} required={!webhook} autoFocus={!webhook} value={f.url} onChange={(e) => setUrl(e.target.value)}
        hint={webhook ? `Leave it empty to keep the one at ${webhook.host}.` : 'From the settings of your Discord or Slack channel, or any https address. It is a secret: hanrel never shows it again.'} />
      <Field label="Name" name="webhook-name" autoComplete="off" maxLength={100} placeholder="Ops channel…" value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} />
      <div className="field"><label htmlFor="webhook-format">Format</label><select id="webhook-format" value={f.format} onChange={(e) => { setChosen(e.target.value !== ''); set({ ...f, format: e.target.value as Webhook['format'] }) }}>{(!webhook || f.url) && <option value="">Pick by the address</option>}{Object.entries(formats).map(([v, text]) => <option key={v} value={v}>{text}</option>)}</select></div>
      <fieldset><legend>Tell it when</legend>
        {offered.map(([k, , text]) => <label key={k} className="check"><input type="checkbox" checked={f.kinds.includes(k)} onChange={(e) => pick(k, e.target.checked)} /><span>{text}</span></label>)}
      </fieldset>
      <fieldset><legend>Previews</legend>
        <label className="check"><input type="checkbox" checked={f.previews} onChange={(e) => set({ ...f, previews: e.target.checked })} /><span>Also deploys, apps and cron jobs of previews</span></label>
      </fieldset>
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={save.isPending}>{webhook ? 'Save' : 'Add Webhook'}</Button></div>
    </form>
  )
}
