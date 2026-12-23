import { useSyncExternalStore } from 'react'

/** Whether hanrel answers. Every request reports here. at is when it last did. */
interface Reach { down: boolean; at: number }
let reach: Reach = { down: false, at: Date.now() }
const listeners = new Set<() => void>()

export function reached(ok: boolean) {
  const changed = ok === reach.down
  reach = { down: !ok, at: ok ? Date.now() : reach.at }
  if (changed) listeners.forEach((f) => f())
}

const subscribe = (f: () => void) => { listeners.add(f); return () => listeners.delete(f) }
/** Rerenders when hanrel goes away or comes back, not on every request. */
export function useReachable(): Reach {
  useSyncExternalStore(subscribe, () => reach.down)
  return reach
}
