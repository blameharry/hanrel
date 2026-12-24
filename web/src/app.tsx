import { useQueryClient } from '@tanstack/react-query'
import { Component, useEffect, useRef, useState, type ReactNode } from 'react'
import { Link, Redirect, Route, Switch, useLocation } from 'wouter'
import { ApiError, call, currentTeam, enc, hooks, setTeam } from './api.ts'
import { ago, bytes } from './format.ts'
import { passkeysWork, withPasskey } from './passkey.ts'
import { AccountPage } from './pages/account.tsx'
import { GitHubReturn, InvitePage, LoginPage, ResetPage, SetupPage } from './pages/auth.tsx'
import { ProjectDatabase } from './pages/databases.tsx'
import { DeployPage } from './pages/deploy.tsx'
import { NewPage } from './pages/new.tsx'
import { goesWithPreview } from './pages/previews.tsx'
import { ProjectPage, ProjectService } from './pages/project.tsx'
import { ProjectsPage } from './pages/projects.tsx'
import { goOn, useLeaveGuard } from './unsaved.ts'
import { RunPage } from './pages/run.tsx'
import { SettingsPage } from './pages/settings.tsx'
import { useBox, useNetwork, problem, useAction, useMe, useOverview, usePasskeys } from './queries.ts'
import { useReachable, useUpdating } from './reach.ts'
import type { Me, Network, Team } from './types.ts'
import { Copy, Button, Confirm, Dialog, Empty, Field, Loaded, Mark, Menu, Problem, Toasts, useNow } from './ui.tsx'

/** The last resort: a page that breaks says so instead of going blank. */
class Boundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false }
  static getDerivedStateFromError() { return { failed: true } }
  render() {
    if (!this.state.failed) return this.props.children
    return <main><Empty title="This page broke"><p>That is a bug in the dashboard. Your apps are not affected.</p><a className="button" href="/">Go to projects</a></Empty></main>
  }
}

export function App() {
  return (
    <Boundary>
      <Updating />
      <Switch>
        <Route path="/login" component={LoginPage} />
        <Route path="/setup" component={SetupPage} />
        <Route path="/invite" component={InvitePage} />
        <Route path="/reset" component={ResetPage} />
        <Route path="/auth/github" component={GitHubReturn} />
        <Route><SignedIn /></Route>
      </Switch>
      <Toasts />
    </Boundary>
  )
}

function SignedIn() {
  const me = useMe()
  const qc = useQueryClient()
  const [path, go] = useLocation()
  useEffect(() => {
    hooks.signedOut = () => {
      if (location.pathname === '/login') return // several requests can find out at once
      qc.clear()
      go(`/login?next=${encodeURIComponent(location.pathname)}`)
    }
    return () => { hooks.signedOut = () => {} }
  }, [qc, go])
  if (me.error instanceof ApiError && me.error.status === 401) return <Redirect to={`/login?next=${encodeURIComponent(path)}`} />
  return <Loaded q={me}>{(m) => <Frame me={m} />}</Loaded>
}

function Frame({ me }: { me: Me }) {
  const [, redraw] = useState(0)
  const [path, go] = useLocation()
  const main = useRef<HTMLElement>(null)
  const last = useRef(path)
  // Settled before any child asks for team data.
  const stored = currentTeam() || localStorage.getItem('team')
  const team = me.teams.find((t) => t.id === stored) ?? me.teams[0]
  if (team && team.id !== currentTeam()) setTeam(team.id)

  // A new page starts at its top, and a screen reader starts reading there.
  useEffect(() => {
    if (last.current === path) return
    last.current = path
    scrollTo(0, 0)
    main.current?.focus({ preventScroll: true })
  }, [path])
  useLeaveGuard()

  if (!team) {
    return (
      <main><Empty page title="You are not in a team"><p>Ask an owner to invite {me.user.email}, then open the link they send you.</p><SignOut /></Empty></main>
    )
  }
  const choose = (t: Team) => { if (!goOn()) return; setTeam(t.id); redraw((n) => n + 1); go('/') }
  return (
    <>
      <a className="skip" href="#main">Skip to content</a>
      <Top me={me} team={team} choose={choose} />
      <Down />
      <Paused />
      <main id="main" ref={main} tabIndex={-1} key={team.id}>
        <Switch>
          <Route path="/" component={ProjectsPage} />
          <Route path="/new" component={NewPage} />
          <Route path="/projects/:name/deploys/:id">{(p) => <DeployPage name={p.name} id={p.id} />}</Route>
          <Route path="/projects/:name/runs/:id">{(p) => <RunPage name={p.name} id={p.id} />}</Route>
          <Route path="/projects/:name/databases/:db">{(p) => <ProjectDatabase name={p.name} db={p.db} />}</Route>
          <Route path="/projects/:name/services/:service">{(p) => <ProjectService name={p.name} service={p.service} />}</Route>
          <Route path="/projects/:name/:tab?">{(p) => <ProjectPage name={p.name} tab={p.tab ?? ''} />}</Route>
          <Route path="/settings/:tab?">{(p) => <SettingsPage tab={p.tab ?? ''} team={team} me={me} />}</Route>
          <Route path="/account"><AccountPage me={me} /></Route>
          <Route><Empty page title="Nothing at this address"><Link className="button" href="/">Go to projects</Link></Empty></Route>
        </Switch>
      </main>
      <Reauth user={me.user} />
      <Palette owner={team.role === 'owner'} />
    </>
  )
}

function decoded(s: string) {
  try { return decodeURIComponent(s) } catch { return s }
}

function Top({ me, team, choose }: { me: Me; team: Team; choose: (t: Team) => void }) {
  const [path] = useLocation()
  const project = /^\/projects\/([^/]+)/.exec(path)?.[1]
  return (
    <header className="top">
      <Link href="/" className="home" aria-label="Projects"><Mark /></Link>
      {me.teams.length > 1
        ? <Menu name={`Team: ${team.name}. Switch team`} label={<>{team.name}<span aria-hidden="true">▾</span></>}>
            {me.teams.map((t) => <button key={t.id} type="button" aria-current={t.id === team.id || undefined} onClick={() => choose(t)}>{t.name}<span className="muted">{t.id === team.id ? 'current' : t.role}</span></button>)}
          </Menu>
        : <Link href="/" className="crumb wide clip">{team.name}</Link>}
      {project && <><span className="slash" aria-hidden="true">/</span><Link href={`/projects/${project}`} className="crumb clip" translate="no">{decoded(project)}</Link></>}
      <span className="spacer" />
      <Button kind="quiet" className="wide" onClick={openPalette}>Go to… <kbd>{/Mac|iPhone|iPad/.test(navigator.userAgent) ? '⌘K' : 'Ctrl K'}</kbd></Button>
      <Link href="/settings" className="button quiet">Settings</Link>
      <Menu name={`Account: ${me.user.name}`} label={<span className="clip">{me.user.name}</span>}>
        <p translate="no">{me.user.email}</p>
        <Link href="/account">Account and security</Link>
        <hr />
        <Theme />
        <hr />
        <SignOut />
      </Menu>
    </header>
  )
}

/** Why a button takes so long right after an update, signing in included. */
function Updating() {
  const now = useUpdating()
  return <div role="status">{now && <p className="down">An update of hanrel is finishing. What you did goes through by itself once it is done, in a minute or two at most. Keep this page open.</p>}</div>
}

/** Says so when hanrel stops answering, and keeps asking until it is back. */
function Down() {
  const { down, at } = useReachable()
  const qc = useQueryClient()
  useNow(down) // the age below ticks
  useEffect(() => {
    if (!down) return
    const t = setInterval(() => void qc.refetchQueries({ type: 'active' }), 5_000)
    return () => { clearInterval(t); void qc.refetchQueries({ type: 'active' }) }
  }, [down, qc])
  return <div role="status">{down && <p className="down">hanrel is not answering. This page shows what it said {ago(new Date(at).toISOString())}; your apps may still be running. Trying again…</p>}</div>
}

/** Why hanrel starts nothing new: its network protection is not in place, or the disk is nearly full. Or both. */
function Paused() {
  const net = useNetwork().data
  const box = useBox().data
  // The first team is the box's. Its owners see the repair there.
  const own = useMe().data?.teams.find((t) => t.id === 'default' && t.role === 'owner')
  const { down } = useReachable()
  if (down) return <div role="status" />
  const repair = /run: (.+)$/.exec(net?.egressError ?? '')?.[1]
  const log = /journalctl [\w -]+?(?= on the server|$)/.exec(net?.egressError ?? '')?.[0]
  return (
    <div role="status">
      {net?.egress === 'failing' && <Pause command={box?.boxOwner && (repair ?? log)}>
        <strong>Deploys are paused.</strong> Apps that are running stay up. {!box ? null : box.boxOwner
          ? <>The network protection of this server is not in place, so hanrel starts nothing new until it is repaired. {repair ? 'Run this on the server:' : log ? 'The reason is in its log. On the server, run:' : net.egressError}</>
          : own ? <>The server needs a repair first. Switch to the team {own.name} to see how.</> : 'The server needs a repair first: ask an owner of this box.'}
      </Pause>}
      {net?.disk === 'low' && <Pause command={box?.boxOwner && 'hanrel leftovers'} more={box?.boxOwner && !!net.diskPreviews?.length && <BigPreviews list={net.diskPreviews} />}>
        <strong>Deploys are paused</strong>{box?.boxOwner && net.diskError ? '. ' : ' because this server is low on disk space. '}{!box ? null : box.boxOwner
          ? <>{net.diskError} Production stays up. This command lists the volumes that no project has any more:</>
          : own ? <>Switch to the team {own.name} to see what to do.</> : 'Ask the server owner to free some.'}
      </Pause>}
    </div>
  )
}

function Pause({ command, more, children }: { command?: string | false; more?: ReactNode; children: ReactNode }) {
  return <div className="paused"><p>{children}</p>{command && <div className="row"><code translate="no">{command}</code><Copy text={command} label="Copy command" /></div>}{more}</div>
}

/** The previews that use the most disk space, of any team. hanrel measures once a minute, so one that was closed stays listed for a while. */
function BigPreviews({ list }: { list: NonNullable<Network['diskPreviews']> }) {
  const mine = useOverview().data
  const [asking, ask] = useState<string | null>(null)
  const [closed, setClosed] = useState<string[]>([])
  const drop = useAction((label: string) => call('DELETE', `/box/previews/${enc(label)}`).then(() => label), { refresh: ['network', 'previews', 'deploys', 'overview'], done: (label) => `Closing the preview ${label}.`, onDone: (label) => { setClosed((c) => [...c, label]); ask(null) } })
  return (
    <div className="big">
      <p>These previews use the most:</p>
      <ul>{list.map(({ project, preview, bytes: n }) => (
        <li key={preview}><span translate="no">{mine?.some((p) => p.name === project) ? <Link href={`/projects/${project}/previews`}>{preview}</Link> : preview}</span> <span className="muted">of {project}, {bytes(n)}</span> {closed.includes(preview) ? <span className="muted">Closing…</span> : <Button onClick={() => ask(preview)} aria-label={`Close the preview ${preview}`}>Close</Button>}</li>
      ))}</ul>
      {asking && <Confirm title={`Close the preview ${asking}?`} action="Close Preview" busy={drop.isPending} onClose={() => ask(null)} onConfirm={() => drop.mutate(asking)}>
        {goesWithPreview}
        <p>It can belong to another team. A new push to its branch, or a new upload, makes it again, empty.</p>
      </Confirm>}
    </div>
  )
}

function Theme() {
  const [theme, set] = useState(() => localStorage.getItem('theme') ?? 'system')
  const pick = (t: string) => {
    if (t === 'system') { localStorage.removeItem('theme'); delete document.documentElement.dataset.theme }
    else { localStorage.setItem('theme', t); document.documentElement.dataset.theme = t }
    set(t)
  }
  return <>{(['system', 'light', 'dark'] as const).map((t) => (
    <button key={t} type="button" aria-pressed={theme === t} onClick={() => pick(t)}>{{ system: 'Match system', light: 'Light', dark: 'Dark' }[t]}{theme === t && <span aria-hidden="true">✓</span>}</button>
  ))}</>
}

function SignOut() {
  const qc = useQueryClient()
  const [, go] = useLocation()
  const out = useAction(() => call('POST', '/auth/logout'), { onDone: () => { qc.clear(); go('/login') } })
  return <button type="button" className="button quiet" onClick={() => out.mutate()}>Sign out</button>
}

/** The "confirm it is you" dialog. api.ts opens it when a request needs one. */
function Reauth({ user }: { user: Me['user'] }) {
  const [open, setOpen] = useState(false)
  const answer = useRef<((ok: boolean) => void) | null>(null)
  const finish = (ok: boolean) => { answer.current?.(ok); answer.current = null; setOpen(false) }
  useEffect(() => {
    hooks.reauth = () => new Promise<boolean>((resolve) => { answer.current = resolve; setOpen(true) })
    return () => {
      hooks.reauth = async () => false
      // Signed out meanwhile: whoever still waits must hear it, or every later
      // re-auth would wait with them.
      answer.current?.(false)
      answer.current = null
    }
  }, [])
  return (
    <Dialog title="Confirm it is you" open={open} onClose={() => finish(false)}>
      <ReauthForm user={user} done={() => finish(true)} />
    </Dialog>
  )
}

function ReauthForm({ user, done }: { user: Me['user']; done: () => void }) {
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const keys = usePasskeys()
  const check = useAction(() => call('POST', '/auth/reauth', { password, code }), { inline: true, onDone: done })
  const key = useAction(() => withPasskey('/auth/reauth/passkey'), { inline: true, onDone: done })
  return (
    <form onSubmit={(e) => { e.preventDefault(); check.mutate() }}>
      <p className="muted">This keeps a session left open from being used against you. It lasts five minutes.</p>
      <Problem>{problem(check.error) || problem(key.error)}</Problem>
      <input type="text" name="username" autoComplete="username" value={user.email} readOnly hidden />
      <Field label="Password" type="password" name="password" autoComplete="current-password" required autoFocus value={password} onChange={(e) => setPassword(e.target.value)} />
      {user.totp && <CodeField value={code} onChange={setCode} />}
      <div className="actions">
        {passkeysWork() && !!keys.data?.length && <Button busy={key.isPending} onClick={() => key.mutate()}>Use a Passkey</Button>}
        <Button kind="main" type="submit" busy={check.isPending}>Confirm</Button>
      </div>
    </form>
  )
}

export function CodeField({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  return <Field label="Code from your authenticator app" name="code" inputMode="numeric" autoComplete="one-time-code" pattern="[0-9]{6}" maxLength={6} spellCheck={false} required value={value} onChange={(e) => onChange(e.target.value.replace(/\D/g, ''))} />
}

let openPalette = () => {}
/** Cmd or Ctrl K: jump to any project or page from the keyboard. */
function Palette({ owner }: { owner: boolean }) {
  const [open, setOpen] = useState(false)
  useEffect(() => {
    openPalette = () => setOpen(true)
    const press = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 'k') { e.preventDefault(); setOpen((o) => !o) }
    }
    addEventListener('keydown', press)
    return () => removeEventListener('keydown', press)
  }, [])
  return <PaletteDialog open={open} close={() => setOpen(false)} owner={owner} />
}

function PaletteDialog({ open, close, owner }: { open: boolean; close: () => void; owner: boolean }) {
  return <div className="palette-host"><Dialog title="Go to" open={open} onClose={close}><PaletteList close={close} owner={owner} /></Dialog></div>
}

function PaletteList({ close, owner }: { close: () => void; owner: boolean }) {
  const [, go] = useLocation()
  const [text, setText] = useState('')
  const [at, setAt] = useState(0)
  const projects = useOverview().data ?? []
  const all: [string, string, string][] = [
    ...projects.flatMap((p): [string, string, string][] => [[p.name, 'Project', `/projects/${p.name}`], [`${p.name} variables`, 'Project', `/projects/${p.name}/variables`], [`${p.name} previews`, 'Project', `/projects/${p.name}/previews`], [`${p.name} databases`, 'Project', `/projects/${p.name}/databases`], [`${p.name} domains`, 'Project', `/projects/${p.name}/domains`], ...(p.services.length > 1 ? p.services.map((s): [string, string, string] => [`${p.name} ${s.name}`, 'Service', `/projects/${p.name}/services/${s.name}`]) : [])]),
    ['Projects', 'Page', '/'], ['New project', 'Page', '/new'], ['Members', 'Settings', '/settings'], ['API tokens', 'Settings', '/settings/tokens'],
    ...(owner ? [['Audit log', 'Settings', '/settings/audit'] as [string, string, string]] : []),
    ['GitHub', 'Settings', '/settings/github'], ['Account and security', 'Account', '/account'],
  ]
  const words = text.toLowerCase().split(/\s+/)
  const found = all.filter(([n]) => words.every((w) => n.toLowerCase().includes(w))).slice(0, 8)
  const pick = Math.min(at, found.length - 1)
  const open = (i: number) => { const f = found[i]; if (f && goOn()) { close(); go(f[2]) } }
  return (
    <>
      <input
        role="combobox" aria-label="Go to a project or page" aria-expanded="true" aria-controls="palette-list" aria-activedescendant={found.length ? `palette-${pick}` : undefined}
        placeholder="Project or page…" autoFocus autoComplete="off" spellCheck={false} value={text} onChange={(e) => { setText(e.target.value); setAt(0) }}
        onKeyDown={(e) => {
          if (e.key === 'ArrowDown') { e.preventDefault(); setAt((pick + 1) % Math.max(found.length, 1)) }
          if (e.key === 'ArrowUp') { e.preventDefault(); setAt((pick - 1 + found.length) % Math.max(found.length, 1)) }
          if (e.key === 'Enter') { e.preventDefault(); open(pick) }
        }}
      />
      <ul id="palette-list" role="listbox" aria-label="Results">
        {found.map(([name, kind], i) => <li key={name + kind} id={`palette-${i}`} role="option" aria-selected={i === pick} onPointerMove={() => setAt(i)} onClick={() => open(i)}>{name}<span className="muted">{kind}</span></li>)}
      </ul>
      {!found.length && <p className="note" role="status">Nothing matches “{text}”.</p>}
    </>
  )
}

export function Page({ title, children }: { title: ReactNode; children: ReactNode }) {
  return <><div className="head"><h1>{title}</h1></div>{children}</>
}
