import { useEffect } from 'react'

const forms = new Set<object>()

/** Marks a form as holding edits that leaving the page would drop. */
export function useUnsaved(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return
    const form = {}
    forms.add(form)
    return () => { forms.delete(form) }
  }, [dirty])
}

/** Asks before edits are dropped or ignored. true when there are none. */
export const goOn = (question = 'Leave without saving? Your changes on this page are lost.') => !forms.size || window.confirm(question)

/**
 * Asks before a link, a reload or closing the tab drops edits.
 * ponytail: the browser's back button is not caught, since a page cannot stop
 * it inside an app; the router would have to keep every form alive.
 */
export function useLeaveGuard() {
  useEffect(() => {
    const unload = (e: BeforeUnloadEvent) => { if (forms.size) e.preventDefault() }
    // Before the router sees it.
    const click = (e: MouseEvent) => {
      const a = (e.target as Element).closest?.('a')
      if (!a || a.target || a.origin !== location.origin || a.pathname === location.pathname || e.button || e.metaKey || e.ctrlKey || e.shiftKey || goOn()) return
      e.preventDefault()
      e.stopPropagation()
    }
    addEventListener('beforeunload', unload)
    document.addEventListener('click', click, true)
    return () => { removeEventListener('beforeunload', unload); document.removeEventListener('click', click, true) }
  }, [])
}
