import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ApiError, enc, readLines } from './api.ts'
import { plain } from './format.ts'
import { Button, Copy } from './ui.tsx'

const keep = 5000

/**
 * A live log. It follows the end until the reader scrolls up, and keeps the
 * newest 5000 lines. follow false reads what there is and stops.
 */
export function Logs({ deployId, type, follow, idle }: { deployId: string; type: 'build' | 'runtime'; follow: boolean; idle: string }) {
  const [lines, setLines] = useState<string[]>([])
  const [state, setState] = useState<'live' | 'ended' | 'none' | string>('live')
  const [stuck, setStuck] = useState(true)
  const [attempt, setAttempt] = useState(0)
  const box = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const stop = new AbortController()
    let pending: string[] = []
    let timer = 0
    setLines([])
    setState('live')
    const flush = () => {
      timer = 0
      const batch = pending
      pending = []
      setLines((old) => [...old, ...batch].slice(-keep))
    }
    readLines(`/deploys/${enc(deployId)}/logs?type=${type}${follow ? '&follow=1' : ''}`, stop.signal, (more) => {
      for (const l of more) pending.push(plain(l))
      timer ||= window.setTimeout(flush, 60)
    }).then(
      () => setState('ended'),
      (e: Error) => { if (!stop.signal.aborted) setState(e instanceof ApiError && e.status === 404 ? 'none' : e.message) },
    )
    return () => { stop.abort(); clearTimeout(timer) }
  }, [deployId, type, follow, attempt])

  useLayoutEffect(() => {
    if (stuck && box.current) box.current.scrollTop = box.current.scrollHeight
  }, [lines, stuck])

  const name = type === 'build' ? 'Build log' : 'Runtime log'
  return (
    <div className="log">
      <div className="log-head">
        <span className={state === 'live' && follow ? 'streaming' : ''}>
          {state === 'live' && follow ? 'Streaming' : `${lines.length.toLocaleString()} lines`}
        </span>
        <span className="spacer" />
        {!stuck && <Button kind="quiet" onClick={() => setStuck(true)}>Jump to latest</Button>}
        {state === 'ended' && follow && type === 'runtime' && <Button kind="quiet" onClick={() => setAttempt((n) => n + 1)}>Reconnect</Button>}
        <Copy text={lines.join('\n')} label="Copy log" />
      </div>
      <div
        ref={box} className="log-body" role="log" aria-label={name} aria-live="off" tabIndex={0} translate="no"
        onScroll={(e) => { const b = e.currentTarget; setStuck(b.scrollHeight - b.scrollTop - b.clientHeight < 24) }}
      >
        {lines.length > 0 && <pre>{lines.map((l, i) => <span key={i} className={/\b(error|fatal|panic)\b/i.test(l) ? 'line bad' : 'line'}>{l || ' '}</span>)}</pre>}
        {!lines.length && <p className="log-empty">{state === 'none' || state === 'ended' ? idle : state === 'live' ? 'Waiting for output…' : state}</p>}
        {lines.length > 0 && state !== 'live' && state !== 'ended' && <p className="log-empty">{state}</p>}
      </div>
    </div>
  )
}
