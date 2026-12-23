import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ApiError, enc, readLines } from './api.ts'
import { plain } from './format.ts'
import { Button, Copy } from './ui.tsx'

const keep = 5000

type State = 'connecting' | 'live' | 'retrying' | 'ended' | 'none' | { failed: string }

/**
 * A live log. It follows the end until the reader scrolls up, and keeps the
 * newest 5000 lines. With follow it reconnects for as long as it is shown:
 * streams end when the network drops, hanrel restarts, or a re-auth moves the
 * session. hanrel sends a log from its start each time, so the old lines stay
 * until the first new ones replace them. Without follow it reads what there is.
 */
export function Logs({ deployId, type, follow, idle }: { deployId: string; type: 'build' | 'runtime'; follow: boolean; idle: string }) {
  const [lines, setLines] = useState<string[]>([])
  const [state, setState] = useState<State>('connecting')
  const [stuck, setStuck] = useState(true)
  const box = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const stop = new AbortController()
    let pending: string[] = []
    let flushing = 0
    let retry = 0
    let failures = 0
    const connect = () => {
      const started = Date.now()
      let first = true
      const flush = () => {
        clearTimeout(flushing)
        flushing = 0
        if (!pending.length) return
        const batch = pending
        const replace = first
        pending = []
        first = false
        setLines((old) => (replace ? batch : [...old, ...batch]).slice(-keep))
      }
      const again = () => {
        // A stream that held for a while was fine; one that keeps ending at once is not.
        failures = Date.now() - started > 10_000 ? 0 : failures + 1
        setState('retrying')
        retry = window.setTimeout(connect, Math.min(500 * 2 ** failures, 15_000))
      }
      readLines(`/deploys/${enc(deployId)}/logs?type=${type}${follow ? '&follow=1' : ''}`, stop.signal, (more) => {
        for (const l of more) pending.push(plain(l))
        if (follow) setState('live')
        flushing ||= window.setTimeout(flush, 60)
      }, () => { if (follow) setState('live') }).then(
        () => { flush(); if (follow) again(); else setState('ended') },
        (e: Error) => {
          if (stop.signal.aborted) return
          flush()
          const status = e instanceof ApiError ? e.status : 0
          if (status === 404) setState('none')
          else if (follow && (status === 0 || status === 429 || status >= 500)) again()
          else setState({ failed: e.message })
        },
      )
    }
    connect()
    return () => { stop.abort(); clearTimeout(flushing); clearTimeout(retry) }
  }, [deployId, type, follow])

  useLayoutEffect(() => {
    if (stuck && box.current) box.current.scrollTop = box.current.scrollHeight
  }, [lines, stuck])

  const name = type === 'build' ? 'Build log' : 'Runtime log'
  return (
    <div className="log">
      <div className="log-head">
        <span className={state === 'live' ? 'streaming' : ''} role="status">
          {state === 'live' ? 'Streaming' : state === 'retrying' ? 'Reconnecting…' : `${lines.length.toLocaleString()} lines`}
        </span>
        <span className="spacer" />
        {!stuck && <Button kind="quiet" onClick={() => setStuck(true)}>Jump to latest</Button>}
        <Copy text={lines.join('\n')} label="Copy log" />
      </div>
      <div
        ref={box} className="log-body" role="log" aria-label={name} aria-live="off" tabIndex={0} translate="no"
        onScroll={(e) => { const b = e.currentTarget; setStuck(b.scrollHeight - b.scrollTop - b.clientHeight < 24) }}
      >
        {lines.length > 0 && <pre>{lines.map((l, i) => <span key={i} className={/\b(error|fatal|panic)\b/i.test(l) ? 'line bad' : 'line'}>{l || ' '}</span>)}</pre>}
        {!lines.length && <p className="log-empty">{typeof state === 'object' ? state.failed : state === 'none' || state === 'ended' ? idle : 'Waiting for output…'}</p>}
        {lines.length > 0 && typeof state === 'object' && <p className="log-empty">{state.failed}</p>}
      </div>
    </div>
  )
}
