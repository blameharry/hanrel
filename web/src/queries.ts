import { QueryClient, useMutation, useQueries, useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query'
import { useEffect, useRef } from 'react'
import { ApiError, Cancelled, currentTeam, enc, get } from './api.ts'
import { running } from './format.ts'
import type { AsideVolume, AuditEntry, Backup, BackupTarget, Box, Database, DatabaseLink, Deploy, Domain, DomainStatus, EnvKey, Environment, Functions, Invite, Me, Member, Network, Overview, Passkey, Preview, PreviewServer, Project, Repo, Restore, Run, Service, ServiceLink, Token, Webhook } from './types.ts'
import { toast } from './ui.tsx'

/** Cached data shows at once and refreshes behind it, so navigation never waits. */
export const makeClient = () => new QueryClient({
  defaultOptions: {
    queries: {
      networkMode: 'always', // the browser's idea of offline says nothing about hanrel
      staleTime: 4_000,
      gcTime: 60 * 60_000,
      retry: (n, e) => n < 2 && (!(e instanceof ApiError) || e.status === 0 || e.status >= 500),
    },
  },
})

const key = (...k: unknown[]): QueryKey => [currentTeam(), ...k]

export const useMe = () => useQuery({ queryKey: ['me'], queryFn: get<Me>('/me'), retry: false, staleTime: 60_000 })
export const useBox = () => useQuery({ queryKey: key('box'), queryFn: get<Box>('/box'), staleTime: 60_000 })
export const useNetwork = () => useQuery({ queryKey: key('network'), queryFn: get<Network>('/network'), staleTime: 60_000, refetchInterval: (q) => (q.state.data?.egress === 'failing' || q.state.data?.disk === 'low' ? 10_000 : 30_000) })

const overview = () => ({ queryKey: key('overview'), queryFn: get<Overview[]>('/overview') })
export const useOverview = () => useQuery({
  ...overview(),
  refetchInterval: (q) => (q.state.data?.some((p) => (p.deleting && !p.deleteError) || p.services.some((s) => (s.latest && running(s.latest)) || s.live?.sleep === 'waking')) ? 2_000 : 20_000),
})
export function useProject(name: string) {
  const q = useOverview()
  return { ...q, data: q.data?.find((p) => p.name === name) }
}

/**
 * Whether projectId is known to be another project than the one called name.
 * One that is not in the list, as after its first deploy, is not judged.
 */
export function useElsewhere(name: string, projectId: string | undefined) {
  const home = useOverview().data?.find((p) => p.id === projectId)
  return !!home && home.name !== name
}

const deploys = (name: string) => ({ queryKey: key('deploys', name), queryFn: get<Deploy[]>(`/projects/${enc(name)}/deploys`) })
export const useDeploys = (name: string) => useQuery({
  ...deploys(name), refetchInterval: (q) => (q.state.data?.some(running) ? 1_500 : 15_000),
})
export const useDeploy = (id: string, name: string) => {
  const qc = useQueryClient()
  return useQuery({
    queryKey: key('deploy', id), queryFn: get<Deploy>(`/deploys/${enc(id)}`),
    placeholderData: () => qc.getQueryData<Deploy[]>(key('deploys', name))?.find((d) => d.id === id),
    refetchInterval: (q) => (q.state.data && (running(q.state.data) || q.state.data.sleep === 'waking') ? 1_000 : q.state.data?.status === 'live' || q.state.data?.served ? 15_000 : false),
  })
}
export const useRuns = (name: string, service: string, env: Environment) => useQuery({
  queryKey: key('runs', name, service, env), queryFn: get<Run[]>(`/projects/${enc(name)}/services/${enc(service)}/runs?environment=${env}`),
  refetchInterval: (q) => (q.state.data?.some((r) => r.status === 'running') ? 1_500 : 15_000),
})
export const useRun = (id: string) => useQuery({
  queryKey: key('run', id), queryFn: get<Run>(`/runs/${enc(id)}`), refetchInterval: (q) => (q.state.data?.status === 'running' ? 1_000 : false),
})
export const useDomains = (name: string) => useQuery({ queryKey: key('domains', name), queryFn: get<Domain[]>(`/projects/${enc(name)}/domains`) })
/** Looks again while something is still to happen, more often while someone waits for it. */
export const useDomainStatus = (name: string, host: string, enabled: boolean) => useQuery({
  queryKey: key('domain', name, host), queryFn: get<DomainStatus>(`/projects/${enc(name)}/domains/${enc(host)}/status`), enabled,
  refetchInterval: (q) => (q.state.data?.address === 'here' && ['active', 'off'].includes(q.state.data.certificate ?? '') ? 300_000 : 10_000),
})
export const useFunctions = (deploy: string, enabled: boolean) => useQuery({ queryKey: key('functions', deploy), queryFn: get<Functions>(`/deploys/${enc(deploy)}/functions`), enabled, staleTime: Infinity })
const settling = (d: Database) => ['creating', 'restoring', 'deleting'].includes(d.status) && !d.error
export const useDatabases = (name: string) => useQuery({
  queryKey: key('databases', name), queryFn: get<Database[]>(`/projects/${enc(name)}/databases`), refetchInterval: (q) => (q.state.data?.some(settling) ? 1_500 : 15_000),
})
/** Puts a database hanrel just returned into the loaded list, as usePutService does. */
export function usePutDatabase(project: string) {
  const qc = useQueryClient()
  return (d: Database) => qc.setQueryData<Database[]>(key('databases', project), (all) => all && [...all.filter((x) => x.id !== d.id), d].sort((a, b) => a.name.localeCompare(b.name)))
}
/** The backups of a project, those of deleted databases included; newest first. */
export const useBackups = (name: string) => useQuery({
  queryKey: key('backups', name), queryFn: get<Backup[]>(`/projects/${enc(name)}/backups`), refetchInterval: (q) => (q.state.data?.some((b) => b.status === 'running') ? 1_500 : 30_000),
})
/** The backups of the team's deleted projects. Looks again: they appear when a deletion ends, minutes after someone asked for it. */
export const useKeptBackups = (enabled = true) => useQuery({ queryKey: key('kept'), queryFn: get<Backup[]>('/backups'), enabled, refetchInterval: 5_000 })
export const unfinished = (r: Restore) => ['pending', 'running', 'switched'].includes(r.status)
export const useRestores = (name: string, db: string) => useQuery({
  queryKey: key('restores', name, db), queryFn: get<Restore[]>(`/projects/${enc(name)}/databases/${enc(db)}/restores`), refetchInterval: (q) => (q.state.data?.some(unfinished) ? 1_500 : false),
})
export const useVolumes = (name: string, db: string) => useQuery({ queryKey: key('volumes', name, db), queryFn: get<AsideVolume[]>(`/projects/${enc(name)}/databases/${enc(db)}/volumes`) })
export const usePreviewServers = (name: string) => useQuery({ queryKey: key('preview-servers', name), queryFn: get<PreviewServer[]>(`/projects/${enc(name)}/preview-servers`), refetchInterval: 30_000 })
/** null when the project has no bucket. */
export const useBackupTarget = (name: string) => useQuery({
  queryKey: key('backup-target', name),
  queryFn: (c) => get<BackupTarget>(`/projects/${enc(name)}/backup-target`)(c).catch((e: Error) => { if (e instanceof ApiError && e.status === 404) return null; throw e }),
})
const links = (project: string, service: string) => ({ queryKey: key('links', project, service), queryFn: get<DatabaseLink[]>(`/projects/${enc(project)}/services/${enc(service)}/links`) })
export const useServiceLinks = (project: string, service: string) => useQuery({ queryKey: key('service-links', project, service), queryFn: get<ServiceLink[]>(`/projects/${enc(project)}/services/${enc(service)}/service-links`) })
export const useLinks = (project: string, service: string) => useQuery(links(project, service))
/** Every link of a project, with the service it belongs to. undefined until all are loaded. */
export function useAllLinks(project: string, services: { name: string }[]) {
  const all = useQueries({ queries: services.map((s) => links(project, s.name)) })
  return all.every((q) => q.data) ? all.flatMap((q, i) => q.data!.map((l) => ({ ...l, service: services[i]!.name }))) : undefined
}
/** Whether the signed in user owns the team on screen. The server decides; this only explains. */
export function useOwner() {
  const teams = useMe().data?.teams
  return (teams?.find((t) => t.id === currentTeam()) ?? teams?.[0])?.role === 'owner'
}
export const usePreviews = (name: string) => useQuery({ queryKey: key('previews', name), queryFn: get<Preview[]>(`/projects/${enc(name)}/previews`), refetchInterval: 15_000 })
export const useEnv = (name: string, service: string) => useQuery({ queryKey: key('env', name, service), queryFn: get<EnvKey[]>(`/projects/${enc(name)}/services/${enc(service)}/env`) })
export const useRepos = (enabled: boolean) => useQuery({ queryKey: key('repos'), queryFn: get<Repo[]>('/github/repos'), enabled, refetchOnWindowFocus: 'always' })
export const useMembers = () => useQuery({ queryKey: key('members'), queryFn: get<Member[]>('/members') })
export const useInvites = (enabled: boolean) => useQuery({ queryKey: key('invites'), queryFn: get<Invite[]>('/invites'), enabled })
export const useTokens = () => useQuery({ queryKey: key('tokens'), queryFn: get<Token[]>('/tokens') })
export const useAudit = (before: number) => useQuery({ queryKey: key('audit', before), queryFn: get<AuditEntry[]>(`/audit${before ? `?before=${before}` : ''}`), placeholderData: (d) => d })
export const useWebhooks = () => useQuery({ queryKey: key('webhooks'), queryFn: get<Webhook[]>('/alerts/webhooks'), refetchInterval: 15_000 })
export const usePasskeys = () => useQuery({ queryKey: ['passkeys'], queryFn: get<Passkey[]>('/me/passkeys') })

/**
 * When one view sees a deploy change state, the others refresh at once
 * instead of at their next poll, so two views never disagree for long.
 */
export function useOnChange(state: string | undefined, ...refresh: string[]) {
  const qc = useQueryClient()
  const last = useRef(state)
  const names = refresh.join()
  useEffect(() => {
    if (last.current !== undefined && state !== last.current) {
      for (const name of names.split(',')) void qc.invalidateQueries({ queryKey: key(name) })
    }
    last.current = state
  }, [qc, state, names])
}

/**
 * Puts a service hanrel just returned into the loaded overview, or takes a
 * deleted one out, so the next page never shows what was before the change.
 */
export function usePutService(project: string) {
  const qc = useQueryClient()
  const put = (change: (p: Overview) => Service[]) => qc.setQueryData<Overview[]>(key('overview'), (all) => all?.map((p) => (p.name === project ? { ...p, services: change(p) } : p)))
  return {
    put: (s: Service) => put((p) => (p.services.some((x) => x.id === s.id)
      ? p.services.map((x) => (x.id === s.id ? { ...x, ...s } : x))
      : [...p.services, { ...s, live: null, latest: null, url: s.host && p.url.replace(/^(https?:\/\/)[^.]+/, `$1${s.host}`) }])),
    drop: (id: string) => put((p) => p.services.filter((x) => x.id !== id)),
  }
}

/** Takes a deleted team out of what is loaded, so that nothing is asked for as that team again. */
export function useDropTeam() {
  const qc = useQueryClient()
  return (id: string) => qc.setQueryData<Me>(['me'], (me) => me && { ...me, teams: me.teams.filter((t) => t.id !== id) })
}
/** Puts a project hanrel just returned into the loaded overview, as usePutService does. */
export function usePutProject() {
  const qc = useQueryClient()
  return (p: Project) => qc.setQueryData<Overview[]>(key('overview'), (all) => all?.map((x) => (x.id === p.id ? { ...x, ...p } : x)))
}

/** Loads a project's deploys on hover or focus, before the click. */
export function usePrefetchProject() {
  const qc = useQueryClient()
  return (name: string) => ({
    onPointerEnter: () => void qc.prefetchQuery(deploys(name)),
    onFocus: () => void qc.prefetchQuery(deploys(name)),
  })
}

/**
 * A change: runs it, refreshes what it touched, and announces the result. A
 * cancelled re-auth is silent. Pass inline to show the error in a form instead.
 * Calls while one is under way are ignored: isPending turns a button off only
 * at the next render, and the second click of a double click comes before that.
 */
export function useAction<A = void, R = unknown>(run: (arg: A) => Promise<R>, o: {
  done?: string | ((r: R, a: A) => string); refresh?: string[]; onDone?: (r: R, a: A) => void; inline?: boolean
} = {}) {
  const qc = useQueryClient()
  const busy = useRef(false)
  const action = useMutation<R, Error, A>({
    mutationFn: async (a) => { try { return await run(a) } finally { busy.current = false } },
    networkMode: 'always',
    gcTime: 0, // an answer can be a secret: it goes with the page that asked
    // After a failure too: part of it may have happened.
    onSettled: () => {
      for (const name of o.refresh ?? []) void qc.invalidateQueries({ predicate: (q) => q.queryKey[0] === name || q.queryKey[1] === name })
    },
    onSuccess: (r, a) => {
      if (o.done) toast(typeof o.done === 'string' ? o.done : o.done(r, a))
      o.onDone?.(r, a)
    },
    onError: (e) => { if (!(e instanceof Cancelled) && !o.inline) toast(e.message, true) },
  })
  const mutate = (a: A) => {
    if (busy.current) return
    busy.current = true
    action.mutate(a)
  }
  return { ...action, mutate }
}

/** The message of a failed action, for a form. */
export const problem = (e: Error | null) => (e && !(e instanceof Cancelled) ? e.message : '')

/**
 * The field a refused change is about, and why in plain words. hanrel names it
 * as in "Config: invalid input: healthPath: must be ...". null for an error
 * that is about no field of the form.
 */
export function fieldProblem(e: Error | null, fields: string[]): { field: string; text: string } | null {
  const parts = problem(e).split(': ')
  const at = parts.findIndex((p) => fields.some((f) => f.toLowerCase() === p.toLowerCase()))
  if (at < 0 || at > 2 || at === parts.length - 1) return null
  const text = parts.slice(at + 1).join(': ').replace(/^(invalid input|service name|mount path|repo path|path|ref): /i, '').replace(/^(service name|mount path|repo path|path|ref): /i, '')
  return { field: fields.find((f) => f.toLowerCase() === parts[at]!.toLowerCase())!, text: text.charAt(0).toUpperCase() + text.slice(1) }
}
