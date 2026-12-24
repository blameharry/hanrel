export interface User { id: string; email: string; name: string; totp: boolean; githubLogin: string }
export interface Team { id: string; name: string; role: 'owner' | 'member' }
export interface Me { user: User; teams: Team[] }
export interface AuthState { setup: boolean; github: boolean }
export interface Box {
  baseDomain: string; previewDomain: string; boxOwner: boolean; githubPoll: boolean; dns?: boolean
  github: { slug: string; installUrl: string } | null
}
export interface Network {
  mode: 'public' | 'internal'; tls: boolean; dnsProvider: string; github: 'webhook' | 'poll'; version?: string
  /** 'failing' while hanrel refuses builds and deploys; egressError says what to do on the server. */
  egress?: 'enforced' | 'failing' | 'off'; egressError?: string
  /** 'low' while hanrel refuses builds and stops previews. diskError, for the box owner, has the numbers: a free space of 0 can also mean that it could not be read. */
  disk?: 'ok' | 'low'; diskError?: string
  /** For the box owner, while the disk is low: the previews of any team that use the most, largest first. preview is a label, unique on the box. */
  diskPreviews?: { project: string; preview: string; bytes: number }[]
}
/** Of something that sleeps while nobody requests it. failed: the last request could not wake it. parked: stopped to free memory. */
export type Sleep = 'asleep' | 'waking' | 'failed' | 'parked'
export type DeployStatus = 'building' | 'starting' | 'live' | 'failed' | 'superseded'
export interface Deploy {
  id: string; projectId: string; serviceId: string; ref: string; commit: string; status: DeployStatus; error: string
  createdAt: string; builtAt: string | null; finishedAt: string | null
  previewId: string; url: string; canRollback: boolean; runtimeLog?: boolean; config: ServiceConfig
  sleep?: Sleep
  /** How often the app ended by itself while live, and Docker started it again. Absent: never. */
  restarts?: { count: number; outOfMemory: number; killed: number; at: string; reason: string }
  /** Live and served, but it did not pass its health check when hanrel last asked, as after a restart. */
  unhealthy?: { at: string; reason: string }
  /** A replaced preview deploy that its own address still serves. */
  served?: boolean
}
export interface Functions { functions: { path: string; file: string }[]; total: number }
export interface Project {
  id: string; name: string; repoUrl: string; branch: string; port: number; privateEgress: boolean
  githubRepoId: number; githubRepo: string; forkPreviewEnv: boolean; createdAt: string
  /** With deleteError: partly deleted, and only trying again helps. deleteError alone: nothing was deleted. */
  deleting?: boolean; deleteError?: string
}
export type ServiceType = 'web' | 'private' | 'worker' | 'cron' | 'static'
/** Zero and empty mean hanrel's default. */
export interface ServiceConfig {
  port: number; healthPath: string; command: string[]; cpuMillis: number; memoryMB: number; pids: number
  rootDir: string; dockerfile: string; drainSeconds: number; diskPath: string
  schedule: string; timeoutSeconds: number; publishPath: string; previews: boolean
  /** Run once in a new preview that has a database, before the service starts there. */
  previewSeed: string[]
  /** The Redis a Next.js app keeps its cache in; '' is on disk. It needs a link to it with the URL or password. */
  nextCacheRedis: string
  /** '' sleeps in previews only, 'on' in production too, 'off' never. */
  sleep: '' | 'on' | 'off'
}
/** managedBy is 'blueprint' while hanrel.yaml declares it; leftBlueprint is the commit that stopped. */
export interface Service {
  id: string; name: string; type: ServiceType; host: string; primary: boolean; managedBy: string; leftBlueprint: string; config: ServiceConfig
  url: string; live: Deploy | null; latest: Deploy | null; nextRun?: string
}
export type RunStatus = 'running' | 'succeeded' | 'failed'
/** One run of a cron service. exitCode is null while it runs, or if it never started. */
export interface Run {
  id: string; projectId: string; serviceId: string; deployId: string; previewId: string; trigger: 'schedule' | 'manual'
  status: RunStatus; exitCode: number | null; error: string; startedAt: string; finishedAt: string | null
}
/** url, live and latest are the primary service's. */
export interface Overview extends Project { url: string; live: Deploy | null; latest: Deploy | null; services: Service[] }
export interface Preview {
  id: string; branch: string; label: string; url: string; state: 'active' | 'stopped' | 'closed'; pr: number; openPrs: number[]
  fork: boolean; headSha: string; approved: boolean; lastPushAt: string; sleep?: Sleep
}
export interface ForkPull { pr: number; sha: string; headRepo: string; branch: string; user: string; title: string; state: string }
export type Environment = 'production' | 'preview'
/** managedBy is 'blueprint' for a value hanrel.yaml sets: read only here. */
export interface EnvKey { key: string; environment: Environment; managedBy?: 'blueprint' }
export interface Repo { repo: string; defaultBranch: string; private: boolean; project: string }
export interface Member { id: string; email: string; name: string; role: 'owner' | 'member'; joinedAt: string }
export interface Invite { id: string; email: string; role: string; expiresAt: string }
export interface Token {
  id: string; name: string; projectId: string; actions: string[]; userName: string
  createdAt: string | null; expiresAt: string
}
export interface AuditEntry { id: number; actor: string; actorName: string; action: string; target: string; ip: string; at: string }
export interface Passkey { id: string; name: string; createdAt: string; usedAt: string | null }
export type AlertKind = 'deploy' | 'app' | 'database' | 'backup' | 'cron' | 'disk'
/** Where a team's alerts go. Of its URL only the host is ever shown. */
export interface Webhook {
  id: string; name: string; format: 'discord' | 'slack' | 'json'; host: string; kinds: AlertKind[]; previews: boolean
  createdAt: string; sentAt: string | null; failedAt: string | null; error: string
}
export type Challenge = 'http-01' | 'dns-01'
export interface Domain {
  host: string; challenge: Challenge; status: 'pending' | 'verified'; record: { type: string; name: string; value: string }
  verifiedAt: string | null; createdAt: string
}
/** What hanrel sees now: record while the domain is pending, the rest once it is verified. */
export interface DomainStatus {
  record?: 'found' | 'missing' | 'different' | 'unknown'; address?: 'here' | 'elsewhere' | 'missing' | 'unknown'; addresses: string[]
  certificate?: 'active' | 'waiting' | 'failed' | 'off'; failure?: 'dns' | 'connection' | 'unauthorized' | 'caa' | 'rateLimited' | 'other'; expiresAt?: string
}

export type Engine = 'postgres' | 'redis'
export type DatabaseStatus = 'creating' | 'available' | 'restoring' | 'failed' | 'deleting'
/** Zero means hanrel's default. */
export interface DatabaseConfig { cpuMillis: number; memoryMB: number; pids: number; backups: number; previewCopy: boolean }
/** An available one with an error runs on as before: a change to it did not work. */
export interface Database {
  id: string; projectId: string; name: string; engine: Engine; version: string; config: DatabaseConfig
  status: DatabaseStatus; error: string; managedBy: string; createdAt: string
}
export type LinkProperty = 'url' | 'host' | 'port' | 'user' | 'password' | 'database'
/** A variable that is another service's address. */
export interface ServiceLink { key: string; property: 'url' | 'host' | 'port' | 'hostport'; service: string; managed: boolean }
/** An env var of a service that holds one property of a database. managed: hanrel.yaml set it. */
export interface DatabaseLink { key: string; property: LinkProperty; database: Database; managed: boolean }
/** error is also set on a done one whose copy to the bucket failed. remote is the address of that copy, or ''. */
export interface Backup {
  id: string; projectId: string; databaseId: string; databaseName: string; engine: Engine; version: string
  kind: 'scheduled' | 'manual' | 'final' | 'restore'; status: 'running' | 'done' | 'failed'; error: string
  size: number; sha256: string; local: boolean; remote: string; startedAt: string; finishedAt: string | null
  /** Only of a backup whose project was deleted: the name it had. */
  projectName?: string
}
export interface Restore {
  id: string; projectId: string; databaseId: string; backupId: string; status: 'pending' | 'running' | 'switched' | 'done' | 'failed'
  error: string; fresh: boolean; createdAt: string; finishedAt: string | null
}
export interface BackupTarget { endpoint: string; region: string; bucket: string; prefix: string; accessKey: string }
export interface AsideVolume { name: string; reason: 'replaced' | 'unfinished' | 'data'; sizeBytes: number | null; createdAt: string }
export interface PreviewServer { version: string; sizeBytes: number | null; limitBytes: number; error: string }
