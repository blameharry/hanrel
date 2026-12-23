import type { Deploy, Project } from './types.ts'

const relative = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto', style: 'narrow' })
const steps: [Intl.RelativeTimeFormatUnit, number][] = [['day', 86400], ['hour', 3600], ['minute', 60]]

export function ago(iso: string, now = Date.now()) {
  const s = (new Date(iso).getTime() - now) / 1000
  for (const [unit, size] of steps) {
    if (Math.abs(s) >= size) return relative.format(Math.trunc(s / size), unit)
  }
  return s > 0 ? relative.format(Math.ceil(s), 'second') : 'just now'
}

const full = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' })
export const when = (iso: string) => full.format(new Date(iso))

export function duration(ms: number) {
  const s = ms / 1000
  if (s < 10) return `${Math.max(s, 0).toFixed(1)}s`
  if (s < 60) return `${Math.round(s)}s`
  const m = Math.floor(s / 60)
  return `${m}m ${Math.round(s - m * 60)}s`
}

export const shortSha = (sha: string) => sha.slice(0, 7)

export const running = (d: Deploy) => d.status === 'building' || d.status === 'starting'

/** How long a deploy spent building and starting, in ms, up to now while it runs. */
export function spans(d: Deploy, now = Date.now()) {
  const at = (s: string | null) => (s ? new Date(s).getTime() : null)
  const start = at(d.createdAt)!
  const built = at(d.builtAt)
  const end = at(d.finishedAt) ?? (running(d) ? now : null)
  if (end === null) return null // from before hanrel recorded times
  // Nothing was built when the deploy was created straight in "starting"
  // (a rollback) and never passed through a build.
  const reused = built === null && (d.status === 'live' || d.status === 'superseded' || d.status === 'starting')
  const buildEnd = built ?? (reused ? start : end)
  return { build: Math.max(buildEnd - start, 0), start: Math.max(end - buildEnd, 0), total: Math.max(end - start, 0), reused }
}

/** A link to a commit, for repos on GitHub. */
export function commitUrl(p: Project, sha: string) {
  const m = /^https:\/\/github\.com\/[^/]+\/[^/]+?(?=\.git$|$)/.exec(p.repoUrl)
  return m && sha ? `${m[0]}/commit/${sha}` : null
}

/** Parses pasted .env text into pairs. */
export function parseEnv(text: string) {
  const out: { key: string; value: string }[] = []
  for (const line of text.split(/\r?\n/)) {
    const m = /^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$/.exec(line)
    if (!m) continue
    const value = m[2]!
    const quoted = /^(["'])(.*)\1$/.exec(value)
    out.push({ key: m[1]!, value: quoted ? quoted[2]! : value })
  }
  return out
}

/** A project name hanrel accepts, from a repo name. */
export function projectName(repo: string) {
  return (repo.split('/').pop() ?? '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 48).replace(/-+$/, '')
}

// eslint-disable-next-line no-control-regex
const ansi = /\x1b\[[0-9;?]*[A-Za-z]/g
export const plain = (s: string) => s.replace(ansi, '')
