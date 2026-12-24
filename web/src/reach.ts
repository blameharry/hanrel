import { useSyncExternalStore } from 'react'

let waiting = 0
const waiters = new Set<() => void>()
/** Counts the requests that wait for an update to finish: n is 1 or -1. */
export function waitsForUpdate(n: 1 | -1) {
  waiting += n
  waiters.forEach((f) => f())
}
const watch = (f: () => void) => { waiters.add(f); return () => waiters.delete(f) }
export const useUpdating = () => useSyncExternalStore(watch, () => waiting > 0)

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
