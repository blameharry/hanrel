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

export interface Env { pairs: { key: string; value: string }[]; bad: number[] }

const assignment = /^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]{0,255})\s*=/
const escapes: Record<string, string> = { n: '\n', r: '\r', t: '\t' }

/**
 * Parses pasted .env text by dotenv's rules: quoted values may span lines,
 * double quotes know \n, and a # after a space ends an unquoted value. bad
 * lists the lines (from 1) that are not part of any assignment. A paste with
 * any must not be saved: it was cut or misquoted, and its lines may be
 * secrets, so callers show their numbers only. A repeated key keeps its last value.
 */
export function parseEnv(text: string): Env {
  const src = text.replace(/\r\n?/g, '\n')
  const found = new Map<string, string>()
  const bad: number[] = []
  let at = 0
  let line = 1
  while (at < src.length) {
    const eol = src.indexOf('\n', at)
    const end = eol < 0 ? src.length : eol
    const text = src.slice(at, end)
    const m = assignment.exec(text)
    if (!m) {
      if (/\S/.test(text) && !/^\s*#/.test(text)) bad.push(line)
      at = end + 1
      line++
      continue
    }
    const raw = text.slice(m[0].length)
    const start = end - raw.trimStart().length
    const quote = src[start]
    if (quote === '"' || quote === "'" || quote === '`') {
      let close = start + 1
      while (close < src.length && src[close] !== quote) close += quote === '"' && src[close] === '\\' ? 2 : 1
      const after = src.indexOf('\n', close)
      const rest = src.slice(close + 1, after < 0 ? src.length : after)
      if (close >= src.length || !/^\s*(#.*)?$/.test(rest)) { // never closed, or text after the quote
        bad.push(line)
        at = end + 1
        line++
        continue
      }
      const inside = src.slice(start + 1, close)
      found.set(m[1]!, quote === '"' ? inside.replace(/\\(.)/gs, (all, c: string) => escapes[c] ?? (c === '"' || c === '\\' ? c : all)) : inside)
      line += src.slice(at, close).split('\n').length
      at = after < 0 ? src.length : after + 1
      continue
    }
    const value = raw.replace(/\s#.*$/, '').trim()
    // The start of an unquoted key block, or the end of one (base64 padding).
    if (value.startsWith('-----BEGIN') || value === '=') bad.push(line)
    else found.set(m[1]!, value)
    at = end + 1
    line++
  }
  return { pairs: [...found].map(([key, value]) => ({ key, value })), bad }
}

/** A project name hanrel accepts, from a repo name. */
export function projectName(repo: string) {
  return (repo.split('/').pop() ?? '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 48).replace(/-+$/, '')
}

// eslint-disable-next-line no-control-regex
const ansi = /\x1b\[[0-9;?]*[A-Za-z]/g
export const plain = (s: string) => s.replace(ansi, '')

/**
 * Splits a command as typed into its arguments, with a shell's quotes and
 * backslashes but nothing else of a shell. null if a quote is not closed.
 */
export function parseArgv(text: string): string[] | null {
  const out: string[] = []
  let word: string | null = null // null between words, so '' can be one
  let quote = ''
  for (let i = 0; i < text.length; i++) {
    const c = text[i]!
    if (quote) {
      if (c === quote) quote = ''
      else if (c === '\\' && quote === '"' && /["\\]/.test(text[i + 1] ?? '')) word = (word ?? '') + text[++i]!
      else word = (word ?? '') + c
    } else if (c === '"' || c === "'") {
      quote = c
      word ??= ''
    } else if (c === '\\' && i + 1 < text.length) {
      word = (word ?? '') + text[++i]!
    } else if (/\s/.test(c)) {
      if (word !== null) out.push(word)
      word = null
    } else {
      word = (word ?? '') + c
    }
  }
  if (quote) return null
  if (word !== null) out.push(word)
  return out
}

/** Writes arguments so that parseArgv reads the same ones back. */
export const joinArgv = (argv: string[]) => argv.map((a) => (/^[\w@%+=:,./-]+$/.test(a) ? a : `'${a.replaceAll("'", `'\\''`)}'`)).join(' ')
