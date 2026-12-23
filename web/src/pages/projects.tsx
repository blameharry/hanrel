import { Link } from 'wouter'
import { shortSha } from '../format.ts'
import { useOverview, usePrefetchProject } from '../queries.ts'
import { Ago, Empty, External, Loaded, Status, useTitle } from '../ui.tsx'

const host = (url: string) => url.replace(/^https?:\/\//, '')

export function ProjectsPage() {
  useTitle('Projects')
  const q = useOverview()
  const prefetch = usePrefetchProject()
  return (
    <>
      <div className="head"><div className="row"><h1>Projects</h1>{!!q.data?.length && <Link href="/new" className="button main">New Project</Link>}</div></div>
      <Loaded q={q}>{(projects) => projects.length === 0
        ? <Empty title="Nothing is running yet"><p>Pick a GitHub repo. hanrel works out the framework, builds it and gives it an address.</p><Link href="/new" className="button main">Deploy a Repo</Link></Empty>
        : (
          <ul className="ledger projects">
            {projects.map((p) => {
              const d = p.latest
              return (
                <li key={p.id}>
                  <div>
                    <h2 className="clip" translate="no"><Link href={`/projects/${p.name}`} {...prefetch(p.name)}>{p.name}</Link></h2>
                    {p.live ? <span className="site clip"><External href={p.url}>{host(p.url)}</External></span> : <span className="muted">Not live yet</span>}
                  </div>
                  <div className="muted">
                    {d ? <><p className="clip">{d.ref}{d.commit && <> at <code>{shortSha(d.commit)}</code></>}</p><p>Deployed <Ago at={d.createdAt} /></p></> : <p>No deploys</p>}
                  </div>
                  {p.deleting ? <span className="status starting"><i aria-hidden="true" />Deleting</span> : d ? <Status status={d.status} /> : <span />}
                </li>
              )
            })}
          </ul>
        )}</Loaded>
    </>
  )
}
