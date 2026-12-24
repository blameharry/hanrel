import { Link } from 'wouter'
import { useFunctions } from '../queries.ts'
import type { Deploy, ServiceType } from '../types.ts'
import { Ago, External, Section } from '../ui.tsx'

/** What sleeping means for a deploy, in one line. Nothing while it is awake. */
export function Napping({ deploy: d, type }: { deploy: Deploy | null; type: ServiceType }) {
  if (!d) return null
  const own = d.served ? 'A newer push replaced this deploy. Its own address still serves it' : ''
  const words = d.sleep === 'parked' ? `hanrel stopped this preview to free memory for production. It comes back by itself once there is room${type === 'web' || type === 'static' ? ', or on the next visit' : ''}.`
    : d.sleep === 'waking' ? 'Someone asked for it. It is starting.'
    : d.sleep === 'failed' ? 'It did not start when someone asked for it. Its runtime log says why. hanrel tries again on the next visit.'
    : d.sleep === 'asleep' ? (type === 'private' ? 'Nobody has visited this project for a while. It wakes together with the web services.' : own ? `${own}, and wakes on the next visit.` : 'Nobody has visited for a while. The next visit wakes it, usually within a second.')
    : own && `${own}.`
  return words ? <p className="muted">{words}</p> : null
}

/** Why a live app was last started again after it ended by itself. Nothing if it never did. */
export function Restarted({ deploy: d }: { deploy: Deploy | null }) {
  if (d?.status !== 'live' || !d.restarts) return null
  const { count, outOfMemory, killed, at, reason } = d.restarts
  return <p className="note bad">Restarted {count === 1 ? 'once' : `${count} times`}{outOfMemory > 0 && ` (${outOfMemory} for memory)`}{killed > 0 && ` (${killed} killed, probably for memory)`} since it went live, last <Ago at={at} />: {reason}.</p>
}

/** Why a live app that is served does not pass its health check. Nothing if it does. */
export function Unhealthy({ deploy: d }: { deploy: Deploy | null }) {
  if (d?.status !== 'live' || !d.unhealthy) return null
  return <p className="note bad">It is served, but did not pass its health check, last asked <Ago at={d.unhealthy.at} />: {d.unhealthy.reason}.</p>
}

/** The files under api/ and the paths they answer. Nothing for an app without any. */
export function FunctionList({ deploy: d, logs }: { deploy: Deploy; logs?: string }) {
  const { data } = useFunctions(d.id, d.status === 'live' || d.status === 'superseded')
  if (!data?.functions.length) return null
  const open = d.url && (d.status === 'live' || d.served)
  const more = data.total - data.functions.length
  return (
    <Section title="Functions" side={logs && <Link className="button" href={logs}>View Logs</Link>}>
      <ul className="ledger plain-rows">
        {data.functions.map((f) => (
          <li key={f.file}>
            <p translate="no">{open && !f.path.includes('[') ? <External href={d.url + f.path}><code>{f.path}</code></External> : <code>{f.path}</code>}</p>
            <div className="end"><span className="muted" translate="no">{f.file}</span></div>
          </li>
        ))}
      </ul>
      <p className="note" style={{ marginTop: 14 }}>{more > 0 && `And ${more} more. `}What they print is in the runtime log{logs ? '' : ' below'}, all of them together.</p>
    </Section>
  )
}
