import { useState } from 'react'
import { Link, useLocation } from 'wouter'
import { call, enc } from '../api.ts'
import { when } from '../format.ts'
import { problem, useAction, useAudit, useBox, useDropTeam, useInvites, useKeptBackups, useMembers, useNetwork, useOverview, useTokens } from '../queries.ts'
import type { AuditEntry, Me, Member, Team } from '../types.ts'
import { Ago, Button, Confirm, Copy, Dialog, Empty, Field, Loaded, Once, Problem, Section, Tabs, useTitle } from '../ui.tsx'
import { Alerts } from './alerts.tsx'
import { Irreversible, KeptBackups } from './backups.tsx'
import { OwnerOnly } from './databases.tsx'
import { GitHubSettings } from './github.tsx'

export function SettingsPage({ tab, team, me }: { tab: string; team: Team; me: Me }) {
  useTitle('Settings')
  const owner = team.role === 'owner'
  const box = useBox().data
  const kept = useKeptBackups().data
  const items: [string, string][] = [['/settings', 'Team'], ['/settings/tokens', 'API tokens'], ...(owner ? [['/settings/audit', 'Audit log'] as [string, string]] : []), ['/settings/alerts', 'Alerts'], ['/settings/github', 'GitHub'], ...(tab === 'backups' || kept?.length ? [['/settings/backups', 'Backups'] as [string, string]] : []), ...(box?.boxOwner ? [['/settings/box', 'Box'] as [string, string]] : [])]
  return (
    <>
      <div className="head"><h1>Settings</h1><Tabs label="Settings" items={items} /></div>
      {tab === '' && <TeamSettings team={team} me={me} />}
      {tab === 'tokens' && <Tokens />}
      {tab === 'audit' && (owner ? <Audit /> : <p>Only owners of this team can read its audit log.</p>)}
      {tab === 'alerts' && <Alerts team={team} />}
      {tab === 'github' && <Section title="GitHub"><GitHubSettings /></Section>}
      {tab === 'box' && <BoxSettings me={me} />}
      {tab === 'backups' && <KeptBackups />}
      {!['', 'tokens', 'audit', 'alerts', 'github', 'box', 'backups'].includes(tab) && <Empty title="Nothing at this address" />}
    </>
  )
}

function TeamSettings({ team, me }: { team: Team; me: Me }) {
  const owner = team.role === 'owner'
  const members = useMembers()
  const invites = useInvites(owner)
  const [inviting, setInviting] = useState(false)
  const [removing, setRemoving] = useState<Member | null>(null)
  const [name, setName] = useState(team.name)
  const role = useAction((m: { id: string; role: string }) => call('PATCH', `/members/${enc(m.id)}`, { role: m.role }), { refresh: ['members', 'invites', 'me'], done: 'Role changed.' })
  const remove = useAction((m: Member) => call('DELETE', `/members/${enc(m.id)}`), { refresh: ['members', 'invites', 'tokens', 'me'], done: (_, m) => (m.id === me.user.id ? `You left ${team.name}.` : `Removed ${m.name}.`), onDone: () => setRemoving(null) })
  const revoke = useAction((id: string) => call('DELETE', `/invites/${enc(id)}`), { refresh: ['invites'], done: 'Invite cancelled.' })
  const rename = useAction(() => call('PATCH', '/team', { name }), { refresh: ['me'], done: 'Team renamed.' })
  return (
    <>
      <Section title="Members" side={owner && <Button kind="main" onClick={() => setInviting(true)}>Invite Someone</Button>}>
        <Loaded q={members}>{(list) => (
          <ul className="ledger people">
            {list.map((m) => (
              <li key={m.id}>
                <div><p className="clip">{m.name}{m.id === me.user.id && <span className="muted"> (you)</span>}</p><p className="muted clip" translate="no">{m.email}</p></div>
                <div className="end">
                  {owner
                    ? <select aria-label={`Role of ${m.name}`} style={{ width: 'auto' }} value={m.role} disabled={role.isPending} onChange={(e) => role.mutate({ id: m.id, role: e.target.value })}><option value="owner">Owner</option><option value="member">Member</option></select>
                    : <span className="muted">{m.role === 'owner' ? 'Owner' : 'Member'}</span>}
                  {(owner || m.id === me.user.id) && <Button onClick={() => setRemoving(m)} aria-label={m.id === me.user.id ? 'Leave this team' : `Remove ${m.name}`}>{m.id === me.user.id ? 'Leave' : 'Remove'}</Button>}
                </div>
              </li>
            ))}
          </ul>
        )}</Loaded>
        <p className="note" style={{ marginTop: 12 }}>Members can do everything in projects. Owners also manage people and read the audit log.</p>
      </Section>
      {!!invites.data?.length && <Section title="Waiting to join">
        <ul className="ledger people">{invites.data.map((i) => <li key={i.id}><div><p className="clip" translate="no">{i.email}</p><p className="muted">As {i.role === 'owner' ? 'an owner' : 'a member'}. The link works until {when(i.expiresAt)}</p></div><div className="end"><Button busy={revoke.isPending} onClick={() => revoke.mutate(i.id)} aria-label={`Cancel the invite for ${i.email}`}>Cancel Invite</Button></div></li>)}</ul>
      </Section>}
      {owner && <Section title="Team name"><form className="narrow" onSubmit={(e) => { e.preventDefault(); rename.mutate() }}><Field label="Name" name="team" autoComplete="off" required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} /><div><Button type="submit" busy={rename.isPending} disabled={name.trim() === team.name}>Rename</Button></div></form></Section>}
      <DeleteTeam team={team} />
      <Dialog title="Invite someone" open={inviting} onClose={() => setInviting(false)}>{inviting && <InviteForm close={() => setInviting(false)} />}</Dialog>
      {removing && <Confirm title={removing.id === me.user.id ? `Leave ${team.name}?` : `Remove ${removing.name}?`} action={removing.id === me.user.id ? 'Leave Team' : 'Remove Member'} busy={remove.isPending} onConfirm={() => remove.mutate(removing)} onClose={() => setRemoving(null)}><p>{removing.id === me.user.id ? 'You lose' : 'They lose'} access at once, and every API token {removing.id === me.user.id ? 'you' : 'they'} made in this team stops working.</p></Confirm>}
    </>
  )
}

function DeleteTeam({ team }: { team: Team }) {
  const [, go] = useLocation()
  const drop = useDropTeam()
  const [asking, setAsking] = useState(false)
  const projects = useOverview().data
  const kept = useKeptBackups().data
  const remove = useAction(() => call('DELETE', `/teams/${enc(team.id)}?confirm=${enc(team.name)}`), { inline: true, refresh: ['me'], done: `Deleted the team ${team.name}.`, onDone: () => { drop(team.id); go('/') } })
  if (team.id === 'default') return <Section title="Delete this team"><p className="muted">This is the first team of the box, and its owners look after the box itself. It cannot be deleted.</p></Section>
  return (
    <Section title="Delete this team">
      {projects?.length
        ? <p className="muted">It still has {projects.length === 1 ? 'a project' : `${projects.length} projects`}: <span translate="no">{new Intl.ListFormat('en').format(projects.map((p) => p.name))}</span>. Delete {projects.length === 1 ? 'that' : 'those'} first.</p>
        : <p style={{ marginBottom: 12 }}>Only a team without projects can be deleted, and only once no backup of a deleted project is left in it.{!!kept?.length && <> There {kept.length === 1 ? 'is one' : `are ${kept.length}`}, <Link href="/settings/backups">under Backups</Link>.</>}</p>}
      {!projects?.length && <OwnerOnly>{(owner) => <Button kind="danger" disabled={!owner || !projects || !!kept?.length} onClick={() => setAsking(true)}>Delete {team.name}</Button>}</OwnerOnly>}
      {asking && <Irreversible title={`Delete the team ${team.name}?`} name={team.name} action="Delete Team" busy={remove.isPending} error={remove.error} onClose={() => { setAsking(false); remove.reset() }} onConfirm={() => remove.mutate()}>
        <p>Everyone loses access to <strong translate="no">{team.name}</strong>. Its open invites and API tokens stop working, and nobody can open its audit log any more. It cannot be undone.</p>
        <p>People keep their accounts, also those who are in no other team. If a GitHub App installation belongs to it, that stays on GitHub, and an owner of the box can give it to another team.</p>
      </Irreversible>}
    </Section>
  )
}

function InviteForm({ close }: { close: () => void }) {
  const [email, setEmail] = useState('')
  const [role, setRole] = useState('member')
  const invite = useAction(() => call<{ url: string }>('POST', '/invites', { email, role }), { inline: true, refresh: ['invites'] })
  if (invite.data) return <><Once value={invite.data.url}>Send this link to {email}. It works once, for 7 days, and is not shown again. hanrel does not send email.</Once><div className="actions"><Button kind="main" onClick={close}>Done</Button></div></>
  return (
    <form onSubmit={(e) => { e.preventDefault(); invite.mutate() }}>
      <Problem>{problem(invite.error)}</Problem>
      <Field label="Email" type="email" name="invite-email" autoComplete="off" spellCheck={false} required autoFocus value={email} onChange={(e) => setEmail(e.target.value)} />
      <div className="field"><label htmlFor="invite-role">Role</label><select id="invite-role" value={role} onChange={(e) => setRole(e.target.value)}><option value="member">Member: works on projects</option><option value="owner">Owner: also manages people</option></select></div>
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={invite.isPending}>Create Invite Link</Button></div>
    </form>
  )
}

const actionGroups: [string, [string, string][]][] = [
  ['Projects', [['projects:read', 'See projects'], ['projects:create', 'Create projects'], ['projects:update', 'Change project settings'], ['projects:branch', 'Change the production branch'], ['projects:delete', 'Delete projects']]],
  ['Deploys', [['deploys:read', 'See deploys'], ['deploys:create', 'Deploy'], ['deploys:upload', 'Deploy a local directory, and so run any code with the variables'], ['deploys:rollback', 'Roll back'], ['logs:read', 'Read logs'], ['previews:read', 'See previews'], ['previews:approve', 'Approve fork previews']]],
  ['Databases', [['databases:read', 'See databases and backups'], ['databases:write', 'Create, change and link databases, and back them up'], ['databases:delete', 'Delete databases and backups, and restore over a database'], ['backups:target', 'Choose the bucket backups are copied to']]],
  ['Variables', [['env:read', 'See variable names'], ['env:write', 'Set and remove variables']]],
  ['Team', [['tokens:create', 'Create and revoke tokens'], ['audit:read', 'Read the audit log'], ['alerts:read', 'See where alerts go'], ['alerts:write', 'Choose where alerts go, and send a test'], ['settings:admin', 'Change box settings']]],
]
const ownerOnly = ['alerts:write', 'audit:read', 'settings:admin', 'databases:delete', 'backups:target', 'projects:branch', 'projects:delete']

function Tokens() {
  const q = useTokens()
  const projects = useOverview().data
  const [making, setMaking] = useState(false)
  const [revoking, setRevoking] = useState<{ id: string; name: string } | null>(null)
  const revoke = useAction((id: string) => call('DELETE', `/tokens/${enc(id)}`), { refresh: ['tokens'], done: 'Token revoked.', onDone: () => setRevoking(null) })
  return (
    <Section title="API tokens" side={<Button kind="main" onClick={() => setMaking(true)}>Create Token</Button>}>
      <p className="muted" style={{ marginBottom: 14 }}>For the CLI and for CI. A token can never do more than the person who made it.</p>
      <Loaded q={q}>{(list) => list.length
        ? <ul className="ledger people">{list.map((t) => {
            const name = t.name || (t.userName ? 'Unnamed token' : 'Admin token')
            return (
              <li key={t.id}>
                <div>
                  <p className="row"><strong className="clip">{name}</strong><span className="pill">{t.projectId ? projects?.find((p) => p.id === t.projectId)?.name ?? 'One project' : 'Whole team'}</span></p>
                  <p className="muted" title={t.actions.join(', ')}>{t.actions.includes('*') ? 'Can do everything' : t.actions.length > 3 ? `${t.actions.slice(0, 3).join(', ')} and ${t.actions.length - 3} more` : t.actions.join(', ')}. {t.userName && `Made by ${t.userName}. `}Expires <Ago at={t.expiresAt} /></p>
                </div>
                <div className="end"><Button onClick={() => setRevoking({ id: t.id, name })} aria-label={`Revoke ${name}`}>Revoke</Button></div>
              </li>
            )
          })}</ul>
        : <p>No tokens yet.</p>}</Loaded>
      <Dialog title="Create an API token" open={making} onClose={() => setMaking(false)}>{making && <TokenForm close={() => setMaking(false)} />}</Dialog>
      {revoking && <Confirm title={`Revoke ${revoking.name}?`} action="Revoke Token" busy={revoke.isPending} onConfirm={() => revoke.mutate(revoking.id)} onClose={() => setRevoking(null)}><p>Whatever uses it stops working at once. This cannot be undone.</p></Confirm>}
    </Section>
  )
}

function TokenForm({ close }: { close: () => void }) {
  const projects = useOverview().data ?? []
  const members = useMembers().data
  const [f, set] = useState({ name: '', projectId: '', ttlDays: '90', actions: ['projects:read', 'deploys:read', 'deploys:create', 'logs:read'] })
  const make = useAction(() => call<{ token: string }>('POST', '/tokens', { ...f, ttlDays: Number(f.ttlDays) }), { inline: true, refresh: ['tokens'] })
  if (make.data) return <><Once value={make.data.token}>Copy the token now. hanrel keeps only a hash of it and cannot show it again.</Once><div className="actions"><Button kind="main" onClick={close}>Done</Button></div></>
  return (
    <form onSubmit={(e) => { e.preventDefault(); make.mutate() }}>
      <Problem>{problem(make.error)}</Problem>
      <Field label="Name" name="token-name" autoComplete="off" required autoFocus maxLength={100} placeholder="GitHub Actions…" value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} />
      <div className="field"><label htmlFor="token-project">Works on</label><select id="token-project" value={f.projectId} onChange={(e) => set({ ...f, projectId: e.target.value })}><option value="">Every project in this team</option>{projects.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></div>
      <div className="field"><label htmlFor="token-ttl">Expires after</label><select id="token-ttl" value={f.ttlDays} onChange={(e) => set({ ...f, ttlDays: e.target.value })}><option value="7">7 days</option><option value="30">30 days</option><option value="90">90 days</option><option value="365">A year</option></select></div>
      {actionGroups.map(([group, actions]) => (
        <fieldset key={group}><legend>{group}</legend>{actions.map(([a, text]) => <label key={a} className="check"><input type="checkbox" checked={f.actions.includes(a)} onChange={(e) => set({ ...f, actions: e.target.checked ? [...f.actions, a] : f.actions.filter((x) => x !== a) })} /><span>{text}{ownerOnly.includes(a) && members && <span className="muted"> (owners only)</span>}</span></label>)}</fieldset>
      ))}
      <div className="actions"><Button onClick={close}>Cancel</Button><Button kind="main" type="submit" busy={make.isPending} disabled={!f.actions.length}>Create Token</Button></div>
    </form>
  )
}

const actionWords: Record<string, string> = {
  'auth:login': 'Signed in', 'auth:logout': 'Signed out', 'auth:logout_others': 'Signed out other sessions', 'auth:failed': 'Failed a sign in', 'auth:reauth': 'Confirmed identity', 'auth:setup': 'Set up the box', 'auth:password': 'Changed password', 'auth:reset_link': 'Got a reset link', 'auth:reset': 'Reset password',
  'auth:totp_on': 'Added an authenticator app', 'auth:totp_off': 'Removed the authenticator app', 'auth:passkey_add': 'Added a passkey', 'auth:passkey_remove': 'Removed a passkey', 'auth:github_link': 'Linked GitHub', 'auth:github_unlink': 'Unlinked GitHub',
  'projects:create': 'Created a project', 'projects:update': 'Changed a project', 'projects:github': 'Linked a repo', 'deploys:create': 'Deployed', 'deploys:upload': 'Deployed a local directory', 'deploys:rollback': 'Rolled back', 'env:write': 'Set a variable', 'env:delete': 'Removed a variable', 'env:reveal': 'Revealed a variable',
  'services:create': 'Added a service', 'services:update': 'Changed a service', 'services:delete': 'Deleted a service', 'releases:create': 'Deployed all services', 'runs:create': 'Ran a cron job',
  'projects:branch': 'Changed the production branch', 'projects:delete': 'Asked to delete a project', 'projects:deleted': 'Finished deleting a project', 'teams:delete': 'Asked to delete a team', 'teams:deleted': 'Deleted a team',
  'databases:create': 'Created a database', 'databases:update': 'Changed a database', 'databases:delete': 'Deleted a database', 'databases:link': 'Linked a database', 'databases:unlink': 'Unlinked a database', 'databases:delete-volume': 'Deleted an old volume',
  'databases:backup': 'Backed up a database', 'databases:restore': 'Restored a database', 'backups:delete': 'Deleted a backup', 'backups:target': 'Changed the backup bucket',
  'domains:add': 'Added a domain', 'domains:verify': 'Asked to verify a domain', 'domains:remove': 'Removed a domain', 'domains:release': 'Released a domain',
  'alerts:create': 'Added an alert webhook', 'alerts:update': 'Changed an alert webhook', 'alerts:delete': 'Removed an alert webhook', 'alerts:test': 'Sent a test alert',
  'tokens:create': 'Created a token', 'tokens:bootstrap': 'Made an admin token on the box', 'tokens:revoke': 'Revoked a token', 'members:join': 'Joined', 'members:role': 'Changed a role', 'members:remove': 'Removed a member', 'invites:create': 'Invited', 'invites:revoke': 'Cancelled an invite', 'teams:create': 'Created a team', 'teams:rename': 'Renamed the team', 'resets:create': 'Made a reset link',
  'github:app': 'Connected GitHub', 'github:assign': 'Assigned an installation', 'settings:dns': 'Set the DNS token', 'previews:approve': 'Approved a fork preview',
  'deploys:push': 'Deployed by a push', 'previews:deploy': 'Deployed a preview by a push', 'previews:teardown': 'Removed a preview', 'previews:stop': 'Stopped a preview', 'blueprint:apply': 'Applied hanrel.yaml', 'github:unlink': 'Unlinked a repo', 'github:suspend': 'Suspended the installation', 'github:unsuspend': 'Resumed the installation',
  'server:update': 'Updated hanrel', 'server:settings': 'Changed how hanrel runs',
}

function Audit() {
  const [pages, setPages] = useState([0])
  const before = pages[pages.length - 1]!
  const q = useAudit(before)
  return (
    <Section title="Audit log">
      <p className="muted" style={{ marginBottom: 14 }}>Everything sensitive that happened in this team. Nobody can edit or delete it.</p>
      <Loaded q={q} rows={10}>{(list) => (
        <>
          <div className="scroll"><table>
            <thead><tr><th scope="col">When</th><th scope="col">Who</th><th scope="col">What</th><th scope="col">Details</th><th scope="col">Address</th></tr></thead>
            <tbody>{list.map((e) => <tr key={e.id}><td className="nowrap num">{when(e.at)}</td><td>{who(e)}</td><td>{what(e)}</td><td className="mono" translate="no" style={{ overflowWrap: 'anywhere' }}>{e.target}</td><td className="mono nowrap">{e.ip}</td></tr>)}</tbody>
          </table></div>
          <div className="actions">{pages.length > 1 && <Button onClick={() => setPages(pages.slice(0, -1))}>Newer</Button>}{list.length === 100 && <Button onClick={() => setPages([...pages, list[99]!.id])}>Older</Button>}</div>
        </>
      )}</Loaded>
    </Section>
  )
}

const what = (e: AuditEntry) => e.action === 'previews:approve' && e.target.includes(' refused: ') ? 'Refused a fork preview' : actionWords[e.action] ?? e.action

const who = (e: AuditEntry) => e.actorName || (e.action === 'auth:failed' && !e.actor ? 'Unknown account' : '') || (e.actor.startsWith('t_') ? 'API token' : e.actor === 'local' ? 'Someone on the box' : e.actor === 'github:unknown' ? 'Someone on GitHub' : e.actor || 'hanrel')

/** The installed release and how the box is reached. Updating is for the box's admin, in a shell: hanrel cannot do it for them. */
function About() {
  const net = useNetwork()
  const update = 'sudo hanrel update'
  return (
    <Section title="This box">
      <Loaded q={net} rows={3}>{(n) => (
        <ul className="ledger plain-rows">
          <li><p>Version</p><div className="end"><code translate="no">{n.version || 'Unknown'}</code></div></li>
          <li><div><p>Update</p><p className="note">Run this on the box. It installs the newest release, and goes back by itself if that one is not healthy.</p></div><div className="end row"><code translate="no">{update}</code><Copy text={update} /></div></li>
          <li><div><p>Network</p><p className="note">{n.mode === 'internal' ? 'For a box that the internet cannot reach. Certificates come through DNS.' : 'For a box that the internet can reach.'}</p></div><div className="end">{n.mode === 'internal' ? 'Internal' : 'Public'}</div></li>
          <li><div><p>GitHub</p><p className="note">{n.github === 'poll' ? 'hanrel asks GitHub for new pushes, so a deploy can start a little later.' : 'GitHub tells hanrel about each push.'}</p></div><div className="end">{n.github === 'poll' ? 'Polling' : 'Webhooks'}</div></li>
          <li><p>HTTPS</p><div className="end">{n.tls ? 'On' : 'Off'}</div></li>
        </ul>
      )}</Loaded>
    </Section>
  )
}

function BoxSettings({ me }: { me: Me }) {
  const box = useBox()
  const [token, setToken] = useState('')
  const [email, setEmail] = useState('')
  const [team, setTeam] = useState('')
  const dns = useAction(() => call('PUT', '/settings/dns', { provider: 'cloudflare', token }), { refresh: ['box'], done: 'Saved. Restart hanrel serve to use it.', onDone: () => setToken('') })
  const reset = useAction(() => call<{ url: string }>('POST', '/resets', { email }), { inline: true })
  const make = useAction(() => call('POST', '/teams', { name: team }), { refresh: ['me'], done: `Created ${team}. Switch to it at the top.`, onDone: () => setTeam('') })
  if (box.data && !box.data.boxOwner) return <p>Only owners of the box’s first team can change these, from that team.</p>
  return (
    <>
      <About />
      <Section title="Certificates">
        <form className="narrow" onSubmit={(e) => { e.preventDefault(); dns.mutate() }}>
          <p>{box.data?.dns ? 'A Cloudflare token is set, so previews get HTTPS.' : 'Previews need a Cloudflare token to get HTTPS.'} It must be able to edit DNS for <strong translate="no">{box.data?.baseDomain}</strong>.</p>
          <Field label={box.data?.dns ? 'New Cloudflare API token' : 'Cloudflare API token'} type="password" name="dns" autoComplete="off" required minLength={20} value={token} onChange={(e) => setToken(e.target.value)} />
          <div><Button type="submit" busy={dns.isPending}>Save Token</Button></div>
        </form>
      </Section>
      <Section title="Someone is locked out">
        {reset.data
          ? <div className="narrow"><Once value={reset.data.url}>Give this link to {email}. It works once, for 24 hours.</Once></div>
          : <form className="narrow" onSubmit={(e) => { e.preventDefault(); reset.mutate() }}>
              <Problem>{problem(reset.error)}</Problem>
              <Field label="Their email" type="email" name="reset-email" autoComplete="off" spellCheck={false} required value={email} onChange={(e) => setEmail(e.target.value)} hint="The link lets them pick a new password. It signs them out everywhere and removes their other sign in methods." />
              <div><Button type="submit" busy={reset.isPending}>Make Reset Link</Button></div>
            </form>}
      </Section>
      <Section title="New team">
        <form className="narrow" onSubmit={(e) => { e.preventDefault(); make.mutate() }}>
          <Field label="Team name" name="new-team" autoComplete="off" required maxLength={100} value={team} onChange={(e) => setTeam(e.target.value)} hint={`Teams never see each other’s projects. You are in ${me.teams.length === 1 ? 'one' : me.teams.length} now.`} />
          <div><Button type="submit" busy={make.isPending}>Create Team</Button></div>
        </form>
      </Section>
    </>
  )
}
