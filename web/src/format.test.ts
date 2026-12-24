import { expect, test } from 'vitest'
import { ago, bytes, commitUrl, duration, joinArgv, parseArgv, parseEnv, plain, projectName, scheduleWords, seconds, spans, when } from './format.ts'
import { nextPage } from './pages/auth.tsx'
import type { Deploy, Project } from './types.ts'
import { markLabel, marks } from './ui.tsx'

const deploy = (o: Partial<Deploy>): Deploy => ({ id: 'd', projectId: 'p', serviceId: 's', ref: 'main', commit: '', status: 'live', error: '', createdAt: '2026-12-23T10:00:00Z', builtAt: null, finishedAt: null, previewId: '', url: '', canRollback: false, config: {} as Deploy['config'], ...o })
const at = (s: number) => new Date(Date.parse('2026-12-23T10:00:00Z') + s * 1000).toISOString()

test('spans', () => {
  expect(spans(deploy({ builtAt: at(12), finishedAt: at(14) }))).toEqual({ build: 12000, start: 2000, total: 14000, reused: false })
  expect(spans(deploy({ finishedAt: at(1) }))).toMatchObject({ build: 0, start: 1000, reused: true }) // a rollback builds nothing
  expect(spans(deploy({ status: 'failed', finishedAt: at(7) }))).toMatchObject({ build: 7000, start: 0, reused: false })
  expect(spans(deploy({ status: 'building' }), Date.parse(at(3)))).toMatchObject({ build: 3000, start: 0, total: 3000 })
  expect(spans(deploy({}))).toBeNull() // from before times were recorded
})

test('durations and times', () => {
  expect([400, 13400, 61000, 59700, 119700, -5].map(duration)).toEqual(['0.4s', '13s', '1m 1s', '1m 0s', '2m 0s', '0.0s'])
  const now = Date.parse(at(0))
  expect(ago(at(-10), now)).toBe('just now')
  expect(ago(at(-7200), now)).toMatch(/2/)
})

test('marks never crowd the ruler', () => {
  for (const s of [20, 45, 86, 90, 400, 3000, 9000, 86400]) {
    expect(marks(s * 1000).length).toBeGreaterThan(1)
    expect(marks(s * 1000).length).toBeLessThanOrEqual(4)
  }
  const labels = (s: number) => marks(s * 1000).map(markLabel)
  expect(labels(20)).toEqual(['5s', '10s', '15s', '20s'])
  expect(labels(86)).toEqual(['30s', '1m'])
  expect(labels(110)).toEqual(['30s', '1m', '1m 30s'])
  expect(labels(5 * 60)).toEqual(['2m', '4m'])
  expect(labels(40 * 60)).toEqual(['10m', '20m', '30m', '40m'])
})

const parsed = (text: string) => { const { pairs, bad } = parseEnv(text); return bad.length ? { bad } : Object.fromEntries(pairs.map((p) => [p.key, p.value])) }

test('parseEnv reads .env files', () => {
  expect(parsed('# c\nA=1\nexport B="two words"\n\nC=x=y\nD=\nE = spaced \r\nF=\'#no $EXPANSION\\n\'')).toEqual({ A: '1', B: 'two words', C: 'x=y', D: '', E: 'spaced', F: '#no $EXPANSION\\n' })
  expect(parsed('A=1 # note\nB=#fff\nC=a#b\nD="x" # note\nE= # empty')).toEqual({ A: '1', B: '#fff', C: 'a#b', D: 'x', E: '' })
  expect(parsed('A="say \\"hi\\"\\n\\tbye \\\\ \\d"')).toEqual({ A: 'say "hi"\n\tbye \\ \\d' })
  expect(parsed('A=1\nA=2')).toEqual({ A: '2' })
  expect(parsed('')).toEqual({})
})

// Put together here so that no commit holds anything that looks like a key.
const pemLine = (word: string) => ['-----', word, ' PRIVATE', ' KEY', '-----'].join('')
const pem = [pemLine('BEGIN'), 'bm90IGEga2V5LCBqdXN0IGE=', 'bG9uZyB2YWx1ZSBmb3I==', 'abcd=', pemLine('END')].join('\n')

test('parseEnv keeps values that span lines whole', () => {
  for (const q of ['"', "'", '`']) expect(parsed(`BEFORE=1\nKEY=${q}${pem}${q}\nAFTER=2`)).toEqual({ BEFORE: '1', KEY: pem, AFTER: '2' })
  expect(parsed(`KEY="${pem.replaceAll('\n', '\r\n')}"\r\nAFTER=2`)).toEqual({ KEY: pem, AFTER: '2' })
})

test('parseEnv refuses what it cannot read, by line number', () => {
  expect(parsed(`A=1\nKEY=${pem}\nB=2`)).toMatchObject({ bad: expect.arrayContaining([2, 6]) }) // no quotes
  expect(parsed(pem)).toMatchObject({ bad: expect.arrayContaining([1, 5]) }) // no name
  expect(parsed('A="never closed\nB=2')).toEqual({ bad: [1] })
  expect(parsed('A="x"y\nB=2')).toEqual({ bad: [1] })
  expect(parsed('A=1\n\nnot a variable\n1BAD=x')).toEqual({ bad: [3, 4] })
  expect(parsed('Zm9vYmFyCg==')).toEqual({ bad: [1] }) // base64 padding is no assignment
  expect(parsed('A="x\ny"\noops')).toEqual({ bad: [3] }) // lines still count after a long value
})

test('projectName makes a name hanrel accepts', () => {
  expect(['acme/My_Site.js', 'acme/--x--', 'a/' + 'b'.repeat(80)].map(projectName)).toEqual(['my-site-js', 'x', 'b'.repeat(48)])
})

test('commit links only go to GitHub repos', () => {
  const p = (repoUrl: string) => ({ repoUrl }) as Project
  expect(commitUrl(p('https://github.com/a/b.git'), 'abc')).toBe('https://github.com/a/b/commit/abc')
  expect(commitUrl(p('https://github.com/a/b.js'), 'abc')).toBe('https://github.com/a/b.js/commit/abc')
  expect(commitUrl(p('https://git.example.com/a/b'), 'abc')).toBeNull()
})

test('terminal colors are stripped from logs', () => expect(plain('\x1b[32mok\x1b[0m')).toBe('ok'))

test('signing in never leads off the dashboard', () => {
  for (const bad of ['https://evil.test', '//evil.test', '/\\evil.test', 'javascript:alert(1)', '']) expect(nextPage(`?next=${encodeURIComponent(bad)}`)).toBe('/')
  expect(nextPage('?next=%2Fprojects%2Fweb')).toBe('/projects/web')
})

test('parseArgv splits like a shell and does nothing else of one', () => {
  expect(parseArgv(String.raw`node server.js --name 'two words' "a \"b\" \\ $HOME" x\ y ''`)).toEqual(['node', 'server.js', '--name', 'two words', 'a "b" \\ $HOME', 'x y', ''])
  expect(parseArgv('  ')).toEqual([])
  expect(parseArgv('a && b')).toEqual(['a', '&&', 'b'])
  for (const open of ["sh -c 'x", 'say "x', `'a" `]) expect(parseArgv(open)).toBeNull()
})

test('joinArgv writes what parseArgv reads back', () => {
  for (const argv of [[], ['node', 'server.js'], ['sh', '-c', `echo "it's $HOME" && ls \\ *`], ['', ' ', "'", '"', '\\', 'a\nb', 'é', '--x=y']]) expect(parseArgv(joinArgv(argv))).toEqual(argv)
})

test('scheduleWords', () => {
  for (const [expr, words] of [
    ['0 6 * * *', 'Every day at 06:00 UTC'], ['* * * * *', 'Every minute'], ['*/15 * * * *', 'Every 15 minutes'], ['0 * * * *', 'Every hour'], ['5 * * * *', 'Every hour, at 5 past'],
    ['0 */6 * * *', 'Every 6 hours'], ['30 6 * * 1', 'Every Monday at 06:30 UTC'], ['0 0 * * 7', 'Every Sunday at 00:00 UTC'], ['0 9 * * 1-5', 'Monday to Friday at 09:00 UTC'],
    ['0 6 1 * *', 'The 1st of each month at 06:00 UTC'], ['0 6 12 * *', 'The 12th of each month at 06:00 UTC'], ['0 6 23 * *', 'The 23rd of each month at 06:00 UTC'],
    // Not what they look like, or not common: no words.
    ['*/7 * * * *', null], ['0 */5 * * *', null], ['0 6 1 * 1', null], ['0 6 1 1 *', null], ['0 6,18 * * *', null], ['99 6 * * *', null], ['0 6 * *', null], ['0 6 * * * *', null], ['', null],
  ] as const) expect(scheduleWords(expr), expr).toBe(words)
})

test('seconds', () => {
  expect([1, 30, 90, 120, 3600, 5400, 86400].map(seconds)).toEqual(['1 second', '30 seconds', '90 seconds', '2 minutes', '1 hour', '90 minutes', '24 hours'])
})

test('when names the time zone', () => {
  expect(when('2026-12-23T06:00:00Z')).toMatch(/(UTC|GMT|[A-Z]{3,4})([+-][\d:]+)?$/)
})

test('bytes', () => {
  expect([0, 999, 2048, 1_500_000, 5 * 1024 ** 3, 12 * 1024 ** 3].map(bytes)).toEqual(['0 B', '999 B', '2.0 KB', '1.4 MB', '5.0 GB', '12 GB'])
})

test('logs lose every escape and direction code, and keep their text', () => {
  for (const [raw, shown] of [
    ['\x1b[1;38;5;196mred\x1b[0m', 'red'], ['\x1b[?25l\x1b[2K done', ' done'],
    ['\x1b]0;a title\x07build', 'build'], ['\x1b]8;;https://evil.test\x1b\\link\x1b]8;;\x1b\\ after', 'link after'], ['\x1bPq#0\x1b\\x', 'x'],
    ['ok \x1b]0;never closed', 'ok '], ['\x1b(Bplain\x1b7', 'plain'], ['\x9b31mred', 'red'],
    ['invoice\u202efdp.exe', 'invoicefdp.exe'], ['a\u2066b\u2069\u200fc', 'abc'], ['bell\x07\x00', 'bell'],
    ['tab\tand é 日本 👍 [0m ]0;', 'tab\tand é 日本 👍 [0m ]0;'],
  ] as const) expect(plain(raw), JSON.stringify(raw)).toBe(shown)
})
