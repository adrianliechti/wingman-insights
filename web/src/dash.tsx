import { createContext, useContext, useEffect, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { useNavigate } from '@tanstack/react-router'
import { apiGet } from './api'
import type { Params } from './api'
import type { Me } from './types'
import { chartInterval } from './lib/chartBuckets'

export type RangeKey = '24h' | '3d' | '7d' | '14d' | '30d'

// DashSearch lives in the URL so views (range, filters) are shareable.
export interface DashSearch {
  range?: RangeKey
  from?: string
  to?: string
  app?: string[]
  user?: string[]
  department?: string[]
  location?: string[]
  provider?: string[]
  models?: string[]
  // view selects between a page's tabs.
  // It lives in the URL like every other piece of view state, so a tab can be
  // linked and bookmarked, and the browser's back button steps through it.
  view?: string
}

const RANGE_KEYS: RangeKey[] = ['24h', '3d', '7d', '14d', '30d']

export function validateSearch(search: Record<string, unknown>): DashSearch {
  const str = (v: unknown) => (typeof v === 'string' && v !== '' ? v : undefined)
  // parseSearch (router.tsx) always hands us a comma-joined string; tolerate an
  // array too in case validateSearch is ever called with pre-parsed input.
  const strList = (v: unknown) => {
    const raw = Array.isArray(v) ? v : typeof v === 'string' ? v.split(',') : []
    const result = [...new Set(raw.map((s) => String(s).trim()).filter(Boolean))]
    return result.length > 0 ? result : undefined
  }
  const range = str(search.range)
  return {
    range: RANGE_KEYS.includes(range as RangeKey) ? (range as RangeKey) : undefined,
    from: str(search.from),
    to: str(search.to),
    app: strList(search.app),
    user: strList(search.user),
    department: strList(search.department),
    location: strList(search.location),
    provider: strList(search.provider),
    models: strList(search.models),
    view: str(search.view),
  }
}

const RANGE_MS: Record<string, number> = {
  '24h': 24 * 3600e3,
  '3d': 3 * 24 * 3600e3,
  '7d': 7 * 24 * 3600e3,
  '14d': 14 * 24 * 3600e3,
  '30d': 30 * 24 * 3600e3,
}

// parseDate returns a valid Date for an ISO string, or null.
function parseDate(s?: string): Date | null {
  if (!s) return null
  const d = new Date(s)
  return isNaN(d.getTime()) ? null : d
}

export function resolveRange(search: DashSearch) {
  const now = new Date()
  const range = search.range ?? '7d'
  let to = now
  let from: Date
  const customFrom = parseDate(search.from)
  const customTo = parseDate(search.to)
  if (customFrom) {
    // Explicit from/to in the URL (shareable custom window) win over the preset;
    // the Header clears them whenever a preset is picked.
    from = customFrom
    to = customTo ?? now
    if (from > to) [from, to] = [to, from]
  } else {
    from = new Date(now.getTime() - (RANGE_MS[range] ?? RANGE_MS['24h']))
  }
  const spanMs = Math.max(to.getTime() - from.getTime(), 60e3)
  const { interval } = chartInterval(spanMs)
  return { from: from.toISOString(), to: to.toISOString(), interval, spanMs }
}

export interface DashState {
  from: string
  to: string
  interval: string
  spanMs: number
  search: DashSearch
  refreshKey: number
  refresh: () => void
}

const DashContext = createContext<DashState | null>(null)

export function DashProvider({ search, children }: { search: DashSearch; children: ReactNode }) {
  const [refreshKey, setRefreshKey] = useState(0)

  const range = useMemo(
    () => resolveRange(search),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [search.range, search.from, search.to, refreshKey],
  )

  const value: DashState = {
    ...range,
    search,
    refreshKey,
    refresh: () => setRefreshKey((k) => k + 1),
  }
  return <DashContext.Provider value={value}>{children}</DashContext.Provider>
}

export function useDash(): DashState {
  const ctx = useContext(DashContext)
  if (!ctx) throw new Error('useDash outside DashProvider')
  return ctx
}

// MeState carries the caller's identity/authorization plus a loading flag so
// the shell can hold rendering until it knows whether to show the org-wide
// dashboard or the personal-usage-only view.
export interface MeState {
  me: Me | null
  loading: boolean
}

const MeContext = createContext<MeState>({ me: null, loading: true })

// MeProvider fetches GET /api/me once at mount. On failure it falls back to a
// non-admin identity so a broken /me never exposes the org-wide dashboard.
export function MeProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<MeState>({ me: null, loading: true })
  useEffect(() => {
    let alive = true
    apiGet<Me>('/api/me', {})
      .then((me) => alive && setState({ me, loading: false }))
      .catch(() => alive && setState({ me: { user: '', name: '', admin: false }, loading: false }))
    return () => {
      alive = false
    }
  }, [])
  return <MeContext.Provider value={state}>{children}</MeContext.Provider>
}

export function useMe(): MeState {
  return useContext(MeContext)
}

// useFilterNav returns a setter that patches the global filters in the URL
// search — used by the filter bar and by click-to-filter table rows, so
// clicking an entity anywhere narrows every page to it.
export function useFilterNav() {
  const navigate = useNavigate()
  return (patch: Partial<DashSearch>) =>
    navigate({ to: '.', search: (prev: DashSearch) => ({ ...prev, ...patch }) })
}

// usePrevRange returns the equal-length window immediately before the active
// range — pass it to useApi as `extra` for period-over-period comparison.
export function usePrevRange(): { from: string; to: string } {
  const { from, to } = useDash()
  const f = new Date(from).getTime()
  const span = new Date(to).getTime() - f
  return { from: new Date(f - span).toISOString(), to: from }
}

// useInView reports whether the element behind the returned callback ref is
// on (or within `rootMargin` of) the screen. Pair it with useApi's `enabled`
// option so below-the-fold panels only fetch once they are scrolled to.
export function useInView<E extends Element = HTMLElement>(rootMargin = '200px') {
  const [el, setEl] = useState<E | null>(null)
  const [inView, setInView] = useState(false)
  useEffect(() => {
    if (!el) return
    if (typeof IntersectionObserver === 'undefined') {
      setInView(true)
      return
    }
    const obs = new IntersectionObserver(([entry]) => setInView(entry.isIntersecting), { rootMargin })
    obs.observe(el)
    return () => obs.disconnect()
  }, [el, rootMargin])
  return { ref: setEl, inView }
}

export interface ApiOptions {
  // enabled false defers the fetch (e.g. while the panel is off screen). The
  // last result stays in place; a pending range/filter change is fetched as
  // soon as enabled turns true again.
  enabled?: boolean
}

// useApi fetches an endpoint with the global time range and filters applied;
// `extra` adds or overrides query params per call.
export function useApi<T>(path: string | null, extra?: Params, opts?: ApiOptions) {
  const { from, to, interval, search, refreshKey } = useDash()
  const enabled = opts?.enabled ?? true
  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState<string | null>(null)
  // loadedKey is the request key of the last completed response; anything else
  // means the data on screen (if any) does not match the current view.
  const [loadedKey, setLoadedKey] = useState<string | null>(null)
  const inflight = useRef<{ key: string; ctrl: AbortController } | null>(null)

  const params: Params = {
    from,
    to,
    interval,
    app: search.app,
    user: search.user,
    department: search.department,
    location: search.location,
    provider: search.provider,
    models: search.models,
    ...extra,
  }
  const key = path + JSON.stringify(params) + refreshKey

  const loading = !!path && loadedKey !== key

  // Abort the in-flight request when the key changes (filter/range change) or
  // the component unmounts, so superseded fetches don't run to completion or
  // land their results out of order. Scrolling a panel off screen does not
  // abort: the request it already started is still the current one.
  useEffect(
    () => () => {
      inflight.current?.ctrl.abort()
      inflight.current = null
    },
    [key],
  )

  useEffect(() => {
    if (!path) {
      setData(null)
      setError(null)
      return
    }
    if (!enabled || loadedKey === key || inflight.current?.key === key) return
    const ctrl = new AbortController()
    inflight.current = { key, ctrl }
    apiGet<T>(path, params, ctrl.signal)
      .then((d) => {
        if (!ctrl.signal.aborted) {
          setData(d)
          setError(null)
        }
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(String(e))
      })
      .finally(() => {
        if (!ctrl.signal.aborted) {
          inflight.current = null
          setLoadedKey(key)
        }
      })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, enabled, loadedKey])

  return {
    data,
    loading,
    error,
    params,
    // firstLoad separates the two loading states callers need to render
    // differently: there is nothing on screen yet (show a placeholder) versus a
    // previous result is still showing while a new one is in flight (keep it,
    // but mark it stale). data survives a refetch, so loading alone cannot tell
    // them apart.
    firstLoad: loading && data === null,
    stale: loading && data !== null,
  }
}
