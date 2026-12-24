import { useEffect, useId, useRef, useState, useSyncExternalStore, type ButtonHTMLAttributes, type InputHTMLAttributes, type ReactNode } from 'react'
import { Link, useLocation } from 'wouter'
import { ago, duration, running, spans, when } from './format.ts'
import { useReachable } from './reach.ts'
import type { Deploy, DeployStatus, RunStatus, Sleep } from './types.ts'

/** The h with eyes. look moves the pupils: it watches builds and looks away from errors. */
export function Mark({ size = 28, look = 'ahead' }: { size?: number; look?: 'ahead' | 'down' | 'up' }) {
  const [dx, dy] = { ahead: [26, -20], down: [-10, 30], up: [0, -34] }[look]
  return (
    <svg className="mark" width={size} height={size} viewBox="240 140 544 744" aria-hidden="true">
      <path fill="var(--harry)" d="M256 244a88 88 0 0 1 176 0v137a256 256 0 0 1 336 243v160a88 88 0 0 1-176 0V624a80 80 0 0 0-160 0v160a88 88 0 0 1-176 0z" />
      <g fill="#faf8f2"><circle cx="444" cy="492" r="66" /><circle cx="596" cy="492" r="66" /></g>
      <g className="pupils" fill="#1c1b17" style={{ transform: `translate(${dx}px, ${dy}px)` }}><circle cx="444" cy="492" r="32" /><circle cx="596" cy="492" r="32" /></g>
    </svg>
  )
}

export function Button({ kind = 'plain', busy, children, ...p }: ButtonHTMLAttributes<HTMLButtonElement> & { kind?: 'main' | 'plain' | 'quiet' | 'danger'; busy?: boolean }) {
  return (
    <button type="button" {...p} className={`button ${kind} ${p.className ?? ''}`} aria-busy={busy || undefined} disabled={p.disabled || busy}>
      {children}
    </button>
  )
}

export function Field({ label, hint, error, children, ...p }: InputHTMLAttributes<HTMLInputElement> & { label: string; hint?: ReactNode; error?: string; children?: ReactNode }) {
  const id = useId()
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children ?? <input id={id} {...p} aria-invalid={error ? true : undefined} aria-describedby={hint || error ? `${id}-note` : undefined} />}
      {(error || hint) && <p id={`${id}-note`} className={error ? 'note bad' : 'note'}>{error || hint}</p>}
    </div>
  )
}

export function Problem({ children }: { children?: ReactNode }) {
  return <div role="alert">{children && <p className="problem">{children}</p>}</div>
}

/**
 * A modal on the native dialog element, with its focus trap and Escape. A
 * click on the backdrop closes it, if it also started there: a text selection
 * that ends outside does not. While it shows a one-time secret (Once), only
 * its own button closes it.
 */
export function Dialog({ title, open, onClose, children }: { title: string; open: boolean; onClose: () => void; children: ReactNode }) {
  const ref = useRef<HTMLDialogElement>(null)
  const id = useId()
  const pressed = useRef(false)
  const holdsSecret = () => !!ref.current?.querySelector('.once')
  useEffect(() => {
    const d = ref.current
    if (open && d && !d.open) d.showModal()
    if (!open && d?.open) d.close()
  }, [open])
  return (
    <dialog
      ref={ref} aria-labelledby={id} onClose={onClose}
      onCancel={(e) => { if (holdsSecret()) e.preventDefault() }}
      onPointerDown={(e) => { pressed.current = e.target === ref.current }}
      onClick={(e) => { if (pressed.current && e.target === ref.current && !holdsSecret()) ref.current?.close() }}
    >
      {open && <div className="dialog"><h2 id={id}>{title}</h2>{children}</div>}
    </dialog>
  )
}

/** Asks before something that cannot be undone. */
export function Confirm({ title, action, kind = 'danger', busy, onConfirm, onClose, children }: { title: string; action: string; kind?: 'danger' | 'main'; busy?: boolean; onConfirm: () => void; onClose: () => void; children: ReactNode }) {
  return (
    <Dialog title={title} open onClose={onClose}>
      <div className="stack">{children}</div>
      <div className="actions"><Button onClick={onClose}>Cancel</Button><Button kind={kind} busy={busy} onClick={onConfirm}>{action}</Button></div>
    </Dialog>
  )
}

/** A menu on the native popover: closes on Escape and outside clicks. */
export function Menu({ label, name, children }: { label: ReactNode; name: string; children: ReactNode }) {
  const id = useId()
  const ref = useRef<HTMLDivElement>(null)
  return (
    <div className="menu">
      <button type="button" className="button quiet" popoverTarget={id} aria-label={name}>{label}</button>
      <div ref={ref} id={id} popover="auto" className="popover" onClick={() => ref.current?.hidePopover()}>{children}</div>
    </div>
  )
}

const naps: Record<Sleep, [look: string, word: string]> = { asleep: ['asleep', 'Asleep'], waking: ['starting', 'Waking up'], failed: ['failed', 'Could not wake up'], parked: ['asleep', 'Stopped for now'] }
const words: Record<DeployStatus | RunStatus, string> = { running: 'Running', succeeded: 'Succeeded', building: 'Building', starting: 'Starting', live: 'Live', failed: 'Failed', superseded: 'Replaced' }
/**
 * Shape and word as well as color, so status never depends on color alone.
 * Without a connection it says what the status was, not what it is. sleep is
 * the state of a live one that nobody requests.
 */
export function Status({ status, sleep }: { status: DeployStatus | RunStatus; sleep?: Sleep }) {
  const { down } = useReachable()
  if (sleep && status === 'live' && !down) return <span className={`status ${naps[sleep][0]}`}><i aria-hidden="true" />{naps[sleep][1]}</span>
  if (down && status !== 'failed' && status !== 'superseded' && status !== 'succeeded') return <span className="status stale"><i aria-hidden="true" />Was {words[status].toLowerCase()}</span>
  return <span className={`status ${status}`}><i aria-hidden="true" />{words[status]}</span>
}

const ticks = new Set<() => void>()
let clock = 0
let now = Date.now()
// These keep one identity: React subscribes again whenever the function
// changes, and subscribing sets the time, which renders again.
function tick(f: () => void) {
  ticks.add(f)
  if (ticks.size === 1) {
    now = Date.now()
    clock = window.setInterval(() => { now = Date.now(); ticks.forEach((t) => t()) }, 200)
  }
  return () => { ticks.delete(f); if (!ticks.size) clearInterval(clock) }
}
const still = () => () => {}
/** One shared clock for every ticking label. 0 while not active. */
export function useNow(active: boolean) {
  return useSyncExternalStore(active ? tick : still, () => (active ? now : 0))
}

export const Ago = ({ at }: { at: string }) => <time dateTime={at} title={when(at)}>{ago(at)}</time>

/** The seconds marks for a tape that is max ms long: at most four, so that their labels fit. */
export function marks(max: number) {
  const step = [5, 10, 15, 30, 60, 120, 300, 600, 1200].find((s) => max / 1000 / s <= 4) ?? Math.ceil(max / 1000 / 4 / 1800) * 1800
  return Array.from({ length: Math.floor(max / 1000 / step) }, (_, i) => (i + 1) * step)
}

/**
 * The deploy tape: a deploy drawn to scale, build then start, against marks
 * in seconds. Rows that share max can be compared at a glance.
 */
export function Tape({ deploy, max }: { deploy: Deploy; max: number }) {
  const { down } = useReachable()
  const t = useNow(running(deploy) && !down)
  const s = spans(deploy, t || undefined)
  if (!s) return <span className="tape none" />
  const pct = (ms: number) => `${Math.min((ms / max) * 100, 100)}%`
  const text = s.reused ? `Reused an image, live in ${duration(s.total)}` : `Build ${duration(s.build)}, start ${duration(s.start)}`
  return (
    <span className={`tape ${deploy.status}`} role="img" aria-label={text} title={text}>
      <span className="bar build" style={{ width: pct(s.build) }} />
      {s.start > 0 && <span className="bar start" style={{ width: pct(s.start) }} />}
      <span className="length">{duration(s.total)}</span>
    </span>
  )
}

/** A mark as people say it: "45s", "1m", "1m 30s". */
export const markLabel = (s: number) => [s >= 60 && `${Math.floor(s / 60)}m`, s % 60 > 0 && `${s % 60}s`].filter(Boolean).join(' ')

export function Ruler({ max }: { max: number }) {
  return <span className="ruler" aria-hidden="true">{marks(max).map((m) => <span key={m} style={{ left: `${(m * 1000 / max) * 100}%` }}>{markLabel(m)}</span>)}</span>
}

export function Tabs({ label, items }: { label: string; items: [href: string, text: string][] }) {
  const [path] = useLocation()
  return (
    <nav className="tabs" aria-label={label}>
      {items.map(([href, text]) => <Link key={href} href={href} aria-current={path === href ? 'page' : undefined}>{text}</Link>)}
    </nav>
  )
}

export function Section({ title, side, children }: { title: string; side?: ReactNode; children: ReactNode }) {
  const id = useId()
  return (
    <section aria-labelledby={id}>
      <header className="section-head"><h2 id={id}>{title}</h2>{side}</header>
      {children}
    </section>
  )
}

/** page: it is all there is on the page, so its title is the page's heading. */
export function Empty({ title, page, children }: { title: string; page?: boolean; children?: ReactNode }) {
  const Heading = page ? 'h1' : 'h2'
  return <div className="empty"><Mark size={56} look="down" /><Heading>{title}</Heading>{children}</div>
}

/** Placeholder rows, for a first load only. They appear after a moment, so a fast one shows nothing. */
export function Waiting({ rows = 4 }: { rows?: number }) {
  return <div className="waiting" role="status" aria-label="Loading">{Array.from({ length: rows }, (_, i) => <span key={i} />)}</div>
}

/** Shows cached data, a first load, or an error with a way to retry. */
export function Loaded<T>({ q, rows, children }: { q: { data: T | undefined; error: Error | null; refetch: () => unknown }; rows?: number; children: (data: T) => ReactNode }) {
  if (q.data !== undefined) return <>{children(q.data)}</>
  if (q.error) return <div className="empty"><Mark size={56} look="up" /><h2>That did not load</h2><p>{q.error.message}</p><Button onClick={() => void q.refetch()}>Try again</Button></div>
  return <Waiting rows={rows} />
}

export function Copy({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [done, setDone] = useState(false)
  return (
    <Button onClick={() => void navigator.clipboard.writeText(text).then(() => { setDone(true); setTimeout(() => setDone(false), 1500) })}>
      <span aria-live="polite">{done ? 'Copied' : label}</span>
    </Button>
  )
}

/** A one-time secret or link, shown once. */
export function Once({ value, children }: { value: string; children: ReactNode }) {
  return <div className="once"><p>{children}</p><code translate="no">{value}</code><Copy text={value} /></div>
}

export const External = ({ href, children, ...p }: { href: string; children: ReactNode; 'aria-label'?: string }) =>
  <a href={href} target="_blank" rel="noreferrer" {...p}>{children}<span className="out" aria-hidden="true"> ↗</span></a>

export function useTitle(title: string) {
  useEffect(() => { document.title = title ? `${title} · hanrel` : 'hanrel' }, [title])
}

// ---- toasts ----

interface Note { id: number; text: string; bad: boolean }
let notes: Note[] = []
const listeners = new Set<() => void>()
const publish = (n: Note[]) => { notes = n; listeners.forEach((f) => f()) }
let next = 1
export function toast(text: string, bad = false) {
  const id = next++
  publish([...notes.slice(-2), { id, text, bad }])
  setTimeout(() => publish(notes.filter((n) => n.id !== id)), bad ? 9000 : 5000)
}
const onNotes = (f: () => void) => { listeners.add(f); return () => listeners.delete(f) }
export function Toasts() {
  const list = useSyncExternalStore(onNotes, () => notes)
  return (
    <div className="toasts" role="status" aria-live="polite">
      {list.map((n) => (
        <div key={n.id} className={n.bad ? 'toast bad' : 'toast'}>{n.text}
          <button type="button" aria-label="Dismiss" onClick={() => publish(notes.filter((x) => x.id !== n.id))}>×</button>
        </div>
      ))}
    </div>
  )
}
