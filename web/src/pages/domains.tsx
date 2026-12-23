import { useEffect, useState, type ReactNode } from 'react'
import { Link } from 'wouter'
import { ApiError, call, enc } from '../api.ts'
import { when } from '../format.ts'
import { fieldProblem, problem, useAction, useDomains, useDomainStatus, useNetwork } from '../queries.ts'
import type { Challenge, Domain, DomainStatus, Overview } from '../types.ts'
import { Button, Confirm, Copy, External, Field, Loaded, Problem, Section, useTitle } from '../ui.tsx'
import { useShowRefusal } from './service.tsx'

export function DomainsTab({ project }: { project: Overview }) {
  useTitle(`Domains · ${project.name}`)
  const q = useDomains(project.name)
  return (
    <>
      <Section title="Domains">
        <Loaded q={q} rows={2}>{(list) => (list.length
          ? <ul className="ledger">{list.map((d) => <li key={d.host}><DomainRow project={project} domain={d} /></li>)}</ul>
          : <p className="muted">None yet. {project.name} is at <span translate="no">{address(project)}</span>; add a domain of your own below.</p>)}
        </Loaded>
      </Section>
      <AddDomain project={project} />
    </>
  )
}

/** hanrel's own name for the project's main service. */
const address = (p: Overview) => p.url.replace(/^https?:\/\//, '').replace(/:\d+$/, '')

/** A domain is served like the project's own address: http on a box without TLS, and on the same port. */
const linkTo = (p: Overview, host: string) => p.url.replace(/^(https?:\/\/)[^:/]+/, `$1${host}`)

/** What people paste is often an address, not a name. */
const hostOf = (typed: string) => typed.trim().toLowerCase().replace(/^https?:\/\//, '').replace(/[/:?#].*$/, '')

function AddDomain({ project }: { project: Overview }) {
  const net = useNetwork().data
  const [typed, setTyped] = useState('')
  const [challenge, setChallenge] = useState<Challenge>('http-01')
  const add = useAction(() => call<Domain>('POST', `/projects/${enc(project.name)}/domains`, { host: hostOf(typed), ...(byDNS ? { challenge } : {}) }), {
    inline: true, refresh: ['domains'], done: (d) => `Added ${d.host}. Now prove that it is yours.`, onDone: () => setTyped(''),
  })
  const refusal = fieldProblem(add.error, ['domain'])
  const form = useShowRefusal(refusal)
  const internal = net?.mode === 'internal'
  const provider = !!net?.tls && !!net.dnsProvider
  const byDNS = !internal && provider // both ways work, so there is something to choose
  if (internal && !provider) {
    return <Section title="Add a domain"><p>This box is internal, so certificates come only through DNS, and it has no Cloudflare token for that yet. The box’s owner can add one in <Link href="/settings/box">Settings, Box</Link>.</p></Section>
  }
  return (
    <Section title="Add a domain">
      <form ref={form} className="narrow" onSubmit={(e) => { e.preventDefault(); add.mutate() }}>
        <Field label="Domain" name="domain" autoComplete="off" autoCapitalize="none" spellCheck={false} inputMode="url" required placeholder="www.example.com" value={typed}
          onChange={(e) => { add.reset(); setTyped(e.target.value) }} error={refusal?.text} hint="One you own. It will serve the main service of this project." />
        {byDNS && (
          <fieldset className="types"><legend>How to get its certificate</legend>
            <label className="check"><input type="radio" name="challenge" checked={challenge === 'http-01'} onChange={() => setChallenge('http-01')} /><span><strong>On the first visit</strong><br /><span className="muted">Works for any domain that points here.</span></span></label>
            <label className="check"><input type="radio" name="challenge" checked={challenge === 'dns-01'} onChange={() => setChallenge('dns-01')} /><span><strong>Through DNS, before the first visit</strong><br /><span className="muted">Only for a domain in the Cloudflare account of this box.</span></span></label>
          </fieldset>
        )}
        {internal && <p className="note">This box is internal, so the certificate comes through DNS. That works only for a domain that the box’s Cloudflare token can edit.</p>}
        <Problem>{!refusal && problem(add.error)}</Problem>
        <div><Button kind="main" type="submit" busy={add.isPending} disabled={!hostOf(typed)}>Add Domain</Button></div>
      </form>
    </Section>
  )
}

function DomainRow({ project, domain: d }: { project: Overview; domain: Domain }) {
  const [asking, setAsking] = useState(false)
  const verified = d.status === 'verified'
  // Not before someone says the record is there: resolvers remember for a
  // while that a name does not exist, so looking too early makes them wait.
  const [asked, setAsked] = useState(false)
  const status = useDomainStatus(project.name, d.host, verified || asked)
  const remove = useAction(() => call('DELETE', `/projects/${enc(project.name)}/domains/${enc(d.host)}`), { refresh: ['domains'], done: `Removed ${d.host}.`, onDone: () => setAsking(false) })
  const [look, word] = summary(d, status.data)
  return (
    <div className="stack domain">
      <div className="row between">
        <div className="row">
          <h3 className="clip" translate="no">{verified ? <External href={linkTo(project, d.host)}>{d.host}</External> : d.host}</h3>
          <span className={`status ${look}`} role="status"><i aria-hidden="true" />{word}</span>
        </div>
        <Button onClick={() => setAsking(true)} aria-label={`Remove ${d.host}`}>Remove</Button>
      </div>
      {verified ? <Serving project={project} domain={d} status={status.data} /> : <Prove project={project} domain={d} asked={asked} ask={() => setAsked(true)} status={status.data} seen={status.dataUpdatedAt} />}
      {asking && <Confirm title={`Remove ${d.host}?`} action="Remove Domain" busy={remove.isPending} onClose={() => setAsking(false)} onConfirm={() => remove.mutate()}>
        <p>{verified ? <>{d.host} stops serving {project.name} at once. Adding it again needs a new record.</> : <>Its record stops being valid. Adding it again makes a new one.</>}</p>
      </Confirm>}
    </div>
  )
}

function summary(d: Domain, s?: DomainStatus): [look: string, word: string] {
  if (d.status === 'pending') return ['superseded', 'Not verified yet']
  if (!s) return ['superseded', 'Verified']
  if (s.address === 'missing') return ['superseded', 'Verified, not pointing here yet']
  if (s.address === 'elsewhere' && s.certificate !== 'active') return ['superseded', 'Verified, points elsewhere']
  if (s.certificate === 'failed') return ['failed', 'No certificate']
  if (s.certificate === 'waiting') return ['starting', 'Waiting for its certificate']
  return ['live', 'Live']
}

/** One DNS record, each part ready to copy. */
function DNSRecord({ type, name, value }: { type: string; name: string; value: string }) {
  return (
    <dl className="record">
      <div><dt>Type</dt><dd><code>{type}</code></dd></div>
      <div><dt>Name</dt><dd><code translate="no">{name}</code><Copy text={name} label="Copy name" /></dd></div>
      <div><dt>Value</dt><dd><code translate="no">{value}</code><Copy text={value} label="Copy value" /></dd></div>
    </dl>
  )
}

const found: Record<NonNullable<DomainStatus['record']>, string> = {
  found: 'Found it.',
  missing: 'Not there yet. hanrel looks again every 10 seconds. New records take a few minutes as a rule, and up to an hour with some providers.',
  different: 'There is a TXT record with this name, but it has another value. Copy the value again: it is different for every project, and new each time a domain is added.',
  unknown: 'The lookup failed, which says nothing about your record. hanrel tries again every 10 seconds.',
}

/** Step 1: the TXT record that proves who owns the domain. */
function Prove({ project, domain: d, asked, ask, status, seen }: { project: Overview; domain: Domain; asked: boolean; ask: () => void; status?: DomainStatus; seen: number }) {
  const verify = useAction(() => call<Domain>('POST', `/projects/${enc(project.name)}/domains/${enc(d.host)}/verify`), {
    inline: true, refresh: ['domains', 'domain'], done: `${d.host} is yours. Now point it here.`,
  })
  // "Not there yet" is no error while hanrel keeps looking.
  const stopped = !!verify.error && !(verify.error instanceof ApiError && verify.error.status === 422)
  const { mutate, isPending } = verify
  const ready = asked && status?.record === 'found' && !stopped
  useEffect(() => { if (ready && !isPending) mutate() }, [ready, seen]) // once for each time it is seen
  return (
    <>
      <p>First prove that it is yours. Add this record where you manage its DNS. It changes nothing for your visitors.</p>
      <DNSRecord {...d.record} />
      <p className="note">Some providers add your domain to the name by themselves. Then enter only the part before it.</p>
      <Problem>{stopped && problem(verify.error)}</Problem>
      {asked && !stopped
        ? <p className="notice" role="status">{status?.record ? found[status.record] : 'Looking for the record…'}</p>
        : <div><Button kind="main" busy={isPending} onClick={() => { verify.reset(); ask(); if (asked) mutate() }}>{stopped ? 'Try Again' : 'I Added the Record'}</Button></div>}
    </>
  )
}

/** Why there is no certificate, and what to do about it. */
function advice(s: DomainStatus, host: string, byDNS: boolean): ReactNode {
  const again = byDNS ? ' hanrel tries again by itself.' : ' hanrel tries again on the next visit.'
  switch (s.failure) {
    case 'dns': return <>The certificate authority could not look up {host}. Check its records, also for a typo.{again}</>
    case 'connection': return <>The certificate authority could not reach this box. Ports 80 and 443 must be open to the internet, and the domain must point here.{again}</>
    case 'unauthorized': return <>The certificate authority reached something else at {host}. Point the domain here, and turn off any proxy in front of it until the certificate is there.{again}</>
    case 'caa': return <>A CAA record of this domain forbids it. Allow <code>letsencrypt.org</code> there, or remove the record.{again}</>
    case 'rateLimited': return <>There were too many attempts for now. Leave it alone for an hour.{again}</>
    default: return byDNS
      ? <>hanrel could not get it through DNS. The box’s Cloudflare token must be able to edit the zone of {host}: its owner can change the token in <Link href="/settings/box">Settings, Box</Link>. The log of hanrel has the details.{again}</>
      : <>The log of hanrel on the box has the details.{again}</>
  }
}

/** Step 2: where it points, and its certificate. */
function Serving({ project, domain: d, status: s }: { project: Overview; domain: Domain; status?: DomainStatus }) {
  const internal = useNetwork().data?.mode === 'internal'
  const byDNS = internal || d.challenge === 'dns-01'
  if (!s) return <p className="muted">Looking at its DNS…</p>
  const pointing = { here: 'It points here.', elsewhere: 'It points to another address. That is fine if a proxy, such as Cloudflare, stands in front of this box. If not, change its record.', missing: 'It does not point anywhere yet.', unknown: 'hanrel could not look up where it points.' }[s.address ?? 'unknown']
  return (
    <>
      <dl className="facts-list">
        <div><dt>DNS</dt><dd>{pointing}</dd></div>
        {s.address !== 'missing' && s.certificate && (
          <div><dt>Certificate</dt><dd>
            {s.certificate === 'active' ? <>Valid until {when(s.expiresAt!)}. hanrel renews it by itself.</>
              : s.certificate === 'off' ? 'None: this box serves plain HTTP.'
              : s.certificate === 'waiting' ? (byDNS ? 'On its way. Through DNS this takes a few minutes.' : s.address === 'elsewhere' ? 'hanrel gets it on the first visit, once the domain points here.' : <>hanrel gets it on the first visit, which takes a few seconds longer. <External href={linkTo(project, d.host)}>Open it now</External></>)
              : null}
            {s.failure && <span className="bad">{s.certificate === 'active' && 'The last renewal failed. '}{advice(s, d.host, byDNS)}</span>}
          </dd></div>
        )}
      </dl>
      {s.address !== 'here' && (
        <>
          <p>{s.address === 'missing' ? 'Now point it here with this record.' : 'The record that points it here:'}</p>
          <DNSRecord type="CNAME" name={d.host} value={address(project)} />
          {s.addresses.length > 0 && (
            <details>
              <summary>For a bare domain, such as example.com</summary>
              <div className="stack">
                <p className="note">Most providers allow no CNAME there. Use {s.addresses.length === 1 ? 'this record' : 'these records'} instead.</p>
                {s.addresses.map((a) => <DNSRecord key={a} type={a.includes(':') ? 'AAAA' : 'A'} name={d.host} value={a} />)}
              </div>
            </details>
          )}
        </>
      )}
    </>
  )
}
