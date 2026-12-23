import { expect, test } from 'vitest'
import { ago, commitUrl, duration, parseEnv, plain, projectName, spans } from './format.ts'
import { nextPage } from './pages/auth.tsx'
import type { Deploy, Project } from './types.ts'
import { marks } from './ui.tsx'

const deploy = (o: Partial<Deploy>): Deploy => ({ id: 'd', projectId: 'p', serviceId: 's', ref: 'main', commit: '', status: 'live', error: '', createdAt: '2026-12-23T10:00:00Z', builtAt: null, finishedAt: null, previewId: '', url: '', canRollback: false, ...o })
const at = (s: number) => new Date(Date.parse('2026-12-23T10:00:00Z') + s * 1000).toISOString()

test('spans', () => {
  expect(spans(deploy({ builtAt: at(12), finishedAt: at(14) }))).toEqual({ build: 12000, start: 2000, total: 14000, reused: false })
  expect(spans(deploy({ finishedAt: at(1) }))).toMatchObject({ build: 0, start: 1000, reused: true }) // a rollback builds nothing
  expect(spans(deploy({ status: 'failed', finishedAt: at(7) }))).toMatchObject({ build: 7000, start: 0, reused: false })
  expect(spans(deploy({ status: 'building' }), Date.parse(at(3)))).toMatchObject({ build: 3000, start: 0, total: 3000 })
  expect(spans(deploy({}))).toBeNull() // from before times were recorded
})

test('durations and times', () => {
  expect([400, 13400, 61000, -5].map(duration)).toEqual(['0.4s', '13s', '1m 1s', '0.0s'])
  const now = Date.parse(at(0))
  expect(ago(at(-10), now)).toBe('just now')
  expect(ago(at(-7200), now)).toMatch(/2/)
})

test('marks never crowd the ruler', () => {
  for (const s of [20, 45, 90, 400, 3000, 9000]) expect(marks(s * 1000).length).toBeLessThanOrEqual(7)
  expect(marks(20_000)).toEqual([5, 10, 15, 20])
})

test('parseEnv', () => {
  expect(parseEnv('# c\nA=1\nexport B="two words"\n\nC=x=y\nbad line\nD=')).toEqual([{ key: 'A', value: '1' }, { key: 'B', value: 'two words' }, { key: 'C', value: 'x=y' }, { key: 'D', value: '' }])
  expect(parseEnv('DATABASE_URL')).toEqual([])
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
