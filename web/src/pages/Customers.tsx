import { useApi, useDash, useFilterNav, useInView, usePrevRange } from '../dash'
import type {
  AppAdoptionRow,
  CohortCell,
  ModelPreferenceRow,
  SessionStats,
  TimeseriesPoint,
  UserSegmentRow,
  UserStatRow,
} from '../types'
import { AppCell, KindBadge, UserCell } from '../components/UserCell'
import { Panel, PanelLoading, PanelMessage, Stale } from '../components/Panel'
import { StatStrip } from '../components/StatCard'
import { DataTable, type DataTableColumns } from '../components/DataTable'
import { Heatmap } from '../components/Heatmap'
import { Bar, ChartLegend, PALETTE, TimeseriesPanel, chartOptions, CHART } from '../components/charts'
import { fmtCost, fmtTokens, fmtTime, pctChange } from '../lib/format'
import { customerViews, resolveView } from '../nav'
import { Classification } from './Classification'
import { Anomalies } from './Anomalies'
import { Activity } from './Activity'

const SEGMENT_COLORS: Record<string, string> = {
  power: CHART.blue,
  frequent: CHART.turquoise,
  regular: CHART.orange,
  casual: CHART.warmgrey,
}

const NEW_RETURNING_SPECS = {
  new: { label: 'New', color: CHART.turquoise, fill: true },
  returning: { label: 'Returning', color: CHART.blue, fill: true },
}

// SegmentBars shows the engagement pyramid: user count per segment with its
// share of spend.
function SegmentBars({ rows }: { rows: UserSegmentRow[] }) {
  const max = Math.max(1, ...rows.map((r) => r.users))
  if (rows.every((r) => r.users === 0)) return <PanelMessage>No data</PanelMessage>
  return (
    <div className="space-y-3">
      {rows.map((r) => (
        <div key={r.segment}>
          <div className="mb-1 flex items-baseline justify-between text-xs">
            <span className="font-medium capitalize text-gray-700 dark:text-gray-300">{r.segment}</span>
            <span className="tabular-nums text-gray-500">
              {r.users} users · {fmtCost(r.cost)} · {fmtTokens(r.tokens)} tok
            </span>
          </div>
          <div className="h-2.5 overflow-hidden rounded-full bg-gray-100 dark:bg-gray-800">
            <div className="h-full rounded-full" style={{ width: `${(r.users / max) * 100}%`, backgroundColor: SEGMENT_COLORS[r.segment] }} />
          </div>
        </div>
      ))}
    </div>
  )
}

// ModelPreference stacks each segment's token volume by model — do power users
// prefer premium models?
function ModelPreference({ rows }: { rows: ModelPreferenceRow[] }) {
  if (rows.length === 0) return <PanelMessage>No data</PanelMessage>
  const segments = [...new Set(rows.map((r) => r.segment))]
  const models = [...new Set(rows.map((r) => r.model))]
  const byKey = new Map(rows.map((r) => [r.segment + '\0' + r.model, r.tokens]))
  const datasets = models.map((m, i) => ({
    label: m,
    data: segments.map((s) => byKey.get(s + '\0' + m) ?? 0),
    backgroundColor: PALETTE[i % PALETTE.length],
    borderRadius: 3,
  }))
  return (
    <div>
      <ChartLegend items={datasets.map((d) => ({ label: d.label, color: d.backgroundColor }))} />
      <div className="h-64">
        <Bar
          data={{ labels: segments.map((s) => s[0].toUpperCase() + s.slice(1)), datasets }}
          options={chartOptions({ yFmt: fmtTokens, stacked: true })}
        />
      </div>
    </div>
  )
}

// CohortRetention renders the weekly signup-cohort retention matrix; each cell
// is the share of the cohort still active that many weeks after signup.
function CohortRetention({ cells }: { cells: CohortCell[] }) {
  if (cells.length === 0) return <PanelMessage>No data</PanelMessage>
  const cohorts = [...new Set(cells.map((c) => c.cohort))].sort()
  const offsets = [...new Set(cells.map((c) => c.week_offset))].sort((a, b) => a - b)
  const active = new Map(cells.map((c) => [c.cohort + '\0' + c.week_offset, c.active]))
  const size = new Map(cohorts.map((co) => [co, active.get(co + '\0' + 0) ?? 0]))
  return (
    <Heatmap
      rows={cohorts}
      cols={offsets}
      corner="cohort"
      rowHeader={(co) => (
        <span>
          {fmtTime(co).replace(/,.*/, '')} <span className="text-gray-400">({size.get(co)})</span>
        </span>
      )}
      colHeader={(w) => `W${w}`}
      cell={(co, w) => {
        const a = active.get(co + '\0' + w)
        const n = size.get(co) ?? 0
        if (a === undefined || n === 0) return null
        const pct = (a / n) * 100
        return {
          bg: `rgba(10, 169, 121, ${0.12 + (pct / 100) * 0.78})`,
          text: pct > 55 ? '#06281d' : undefined,
          title: `${a}/${n} active · week ${w}`,
          content: pct.toFixed(2) + '%',
        }
      }}
    />
  )
}

function SegmentTag({ seg }: { seg: string }) {
  return (
    <span
      className="rounded px-1.5 py-0.5 text-[11px] font-medium capitalize"
      style={{ backgroundColor: (SEGMENT_COLORS[seg] ?? CHART.warmgrey) + '22', color: SEGMENT_COLORS[seg] ?? CHART.warmgrey }}
    >
      {seg}
    </span>
  )
}

const userColumns: DataTableColumns<UserStatRow> = [
  {
    accessorKey: 'id',
    header: 'User',
    cell: (c) => <UserCell r={c.row.original} />,
  },
  { id: 'kind', accessorKey: 'kind', header: 'Kind', cell: (c) => <KindBadge kind={c.getValue()} /> },
  { id: 'segment', accessorKey: 'segment', header: 'Segment', cell: (c) => <SegmentTag seg={c.getValue()} /> },
  { accessorKey: 'active_days', header: 'Active days', meta: { align: 'right' }, cell: (c) => c.getValue() },
  { accessorKey: 'requests', header: 'Requests', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  { accessorKey: 'tokens', header: 'Tokens', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  {
    accessorKey: 'top_model',
    header: 'Top model',
    cell: (c) => <span className="font-mono text-xs text-gray-500 dark:text-gray-400">{c.getValue() || '—'}</span>,
  },
  {
    accessorKey: 'cost',
    header: 'Cost',
    meta: { align: 'right' },
    cell: (c) => <span className="font-medium text-gray-900 dark:text-white">{fmtCost(c.getValue())}</span>,
  },
]

const appColumns: DataTableColumns<AppAdoptionRow> = [
  {
    accessorKey: 'app_id',
    header: 'Application',
    cell: (c) => <AppCell id={c.row.original.app_id} name={c.row.original.app_name} />,
  },
  { accessorKey: 'users', header: 'Users', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  { accessorKey: 'requests', header: 'Requests', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  { accessorKey: 'tokens', header: 'Tokens', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  {
    accessorKey: 'cost',
    header: 'Cost',
    meta: { align: 'right' },
    cell: (c) => <span className="font-medium text-gray-900 dark:text-white">{fmtCost(c.getValue())}</span>,
  },
]

const TOKEN_AVG_SPECS = {
  input: { label: 'Avg input / request', color: CHART.blue },
  output: { label: 'Avg output / request', color: CHART.turquoise },
}

// Customer views share the header submenu (see nav.ts). Only the active view
// is mounted, so the other views' queries are never issued.
export function Customers() {
  const { search } = useDash()
  switch (resolveView(customerViews, search.view)) {
    case 'activity':
      return <Activity />
    case 'classification':
      return <Classification />
    case 'anomalies':
      return <Anomalies />
    default:
      return <CustomerEngagement />
  }
}

function CustomerEngagement() {
  const { spanMs } = useDash()
  const prev = usePrevRange()
  const setFilter = useFilterNav()
  const userCount = useApi<{ count: number }>('/api/customers/user-stats-count')
  const interactions = useApi<{ count: number }>('/api/product/interactions')
  const interactionsPrev = useApi<{ count: number }>('/api/product/interactions', prev)
  const sessions = useApi<SessionStats>('/api/product/session-stats')
  const sessionsPrev = useApi<SessionStats>('/api/product/session-stats', prev)
  const v = {
    newReturning: useInView(),
    sessionSeries: useInView(),
    cohort: useInView(),
    segments: useInView(),
    modelPref: useInView(),
    modelMix: useInView(),
    operationMix: useInView(),
    tokensPerRequest: useInView(),
    appAdoption: useInView(),
    userStats: useInView(),
  }
  const newReturning = useApi<TimeseriesPoint[]>('/api/customers/new-vs-returning', undefined, { enabled: v.newReturning.inView })
  const sessionSeries = useApi<TimeseriesPoint[]>('/api/product/sessions-timeseries', undefined, { enabled: v.sessionSeries.inView })
  const cohort = useApi<CohortCell[]>('/api/customers/cohort-retention', undefined, { enabled: v.cohort.inView })
  const segments = useApi<UserSegmentRow[]>('/api/customers/segments', undefined, { enabled: v.segments.inView })
  const modelPref = useApi<ModelPreferenceRow[]>('/api/customers/model-preference', undefined, { enabled: v.modelPref.inView })
  const modelMix = useApi<TimeseriesPoint[]>('/api/product/model-mix', undefined, { enabled: v.modelMix.inView })
  const operationMix = useApi<TimeseriesPoint[]>('/api/product/operation-mix', undefined, { enabled: v.operationMix.inView })
  const tokensPerRequest = useApi<TimeseriesPoint[]>('/api/product/tokens-per-request', undefined, { enabled: v.tokensPerRequest.inView })
  const appAdoption = useApi<AppAdoptionRow[]>('/api/customers/app-adoption', undefined, { enabled: v.appAdoption.inView })
  const userStats = useApi<UserStatRow[]>('/api/customers/user-stats', undefined, { enabled: v.userStats.inView })

  const sessionsEmpty = !sessionSeries.loading && (sessionSeries.data ?? []).length === 0
  const avgInteractionsPerUser =
    userCount.data && userCount.data.count > 0 ? (interactions.data?.count ?? 0) / userCount.data.count : 0

  return (
    <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
      <div className="lg:col-span-2">
        <StatStrip
          stats={[
            {
              label: 'Users',
              value: String(userCount.data?.count ?? '—'),
              sub: 'With an LLM interaction in range',
              loading: userCount.loading,
              firstLoad: userCount.firstLoad,
            },
            {
              label: 'Interactions',
              value: fmtTokens(interactions.data?.count ?? 0),
              sub: 'LLM calls in range',
              loading: interactions.loading,
              firstLoad: interactions.firstLoad,
              delta: { pct: pctChange(interactionsPrev.data?.count ?? 0, interactions.data?.count ?? 0), positiveIsGood: true },
            },
            {
              label: 'Sessions',
              value: fmtTokens(sessions.data?.sessions ?? 0),
              sub: `${(sessions.data?.avg_per_user ?? 0).toFixed(2)} per user`,
              loading: sessions.loading,
              firstLoad: sessions.firstLoad,
              delta: { pct: pctChange(sessionsPrev.data?.sessions ?? 0, sessions.data?.sessions ?? 0), positiveIsGood: true },
            },
            {
              label: 'Avg interactions / user', value: avgInteractionsPerUser.toFixed(2), sub: 'In range',
              loading: userCount.loading || interactions.loading,
              firstLoad: userCount.firstLoad || interactions.firstLoad,
            },
          ]}
        />
      </div>

      <Panel ref={v.newReturning.ref} title="Active Users" sub="New vs. returning users per interval">
        <TimeseriesPanel points={newReturning.data} spanMs={spanMs} specs={NEW_RETURNING_SPECS} stacked loading={newReturning.loading} />
      </Panel>

      <Panel ref={v.sessionSeries.ref} title="Sessions" sub="Distinct conversations per interval">
        {sessionsEmpty ? (
          <PanelMessage>Needs gen_ai.conversation.id from the gateway</PanelMessage>
        ) : (
          <TimeseriesPanel
            points={sessionSeries.data}
            spanMs={spanMs}
            specs={{ '': { label: 'Sessions', color: CHART.petrol, fill: true } }}
            loading={sessionSeries.loading}
          />
        )}
      </Panel>

      <Panel
        ref={v.cohort.ref}
        title="Cohort Retention"
        sub="Share of each weekly signup cohort still active N weeks later (fixed 12-week lookback)"
        className="lg:col-span-2"
      >
        {cohort.firstLoad ? (
          <PanelLoading />
        ) : (
          <Stale when={cohort.stale}>
            <CohortRetention cells={cohort.data ?? []} />
          </Stale>
        )}
      </Panel>

      <Panel ref={v.segments.ref} title="Engagement Segments" sub="Users by request frequency, with their share of spend">
        {segments.firstLoad ? (
          <PanelLoading />
        ) : (
          <Stale when={segments.stale}>
            <SegmentBars rows={segments.data ?? []} />
          </Stale>
        )}
      </Panel>

      <Panel ref={v.modelPref.ref} title="Model Preference by Segment" sub="Token volume by model — do power users pick premium models?">
        {modelPref.firstLoad ? (
          <PanelLoading />
        ) : (
          <Stale when={modelPref.stale}>
            <ModelPreference rows={modelPref.data ?? []} />
          </Stale>
        )}
      </Panel>

      <Panel ref={v.modelMix.ref} title="Model Mix" sub="Token volume per model — which models win over time" className="lg:col-span-2">
        <TimeseriesPanel points={modelMix.data} spanMs={spanMs} yFmt={fmtTokens} stacked loading={modelMix.loading} />
      </Panel>

      <Panel ref={v.operationMix.ref} title="Feature Adoption" sub="Requests per operation type">
        <TimeseriesPanel points={operationMix.data} spanMs={spanMs} yFmt={fmtTokens} stacked loading={operationMix.loading} />
      </Panel>

      <Panel ref={v.tokensPerRequest.ref} title="Context Growth" sub="Average tokens per request">
        <TimeseriesPanel points={tokensPerRequest.data} spanMs={spanMs} specs={TOKEN_AVG_SPECS} yFmt={fmtTokens} loading={tokensPerRequest.loading} />
      </Panel>

      <Panel
        ref={v.appAdoption.ref}
        title="Application Adoption"
        sub="Reach and spend per application (service.peer.name) · click a row to filter"
        className="lg:col-span-2"
      >
        {appAdoption.firstLoad ? (
          <PanelLoading />
        ) : (appAdoption.data ?? []).length === 0 ? (
          <PanelMessage>No data</PanelMessage>
        ) : (
          <DataTable
            loading={appAdoption.loading}
            data={appAdoption.data!}
            columns={appColumns}
            initialSort={[{ id: 'cost', desc: true }]}
            onRowClick={(r) => r.app_id && setFilter({ app: [r.app_id] })}
          />
        )}
      </Panel>

      <Panel
        ref={v.userStats.ref}
        title="Users"
        sub="Per-user activity, engagement segment and spend · click a row to filter"
        className="lg:col-span-2"
      >
        {userStats.firstLoad ? (
          <PanelLoading />
        ) : (userStats.data ?? []).length === 0 ? (
          <PanelMessage>No data</PanelMessage>
        ) : (
          <DataTable
            loading={userStats.loading}
            data={userStats.data!}
            columns={userColumns}
            initialSort={[{ id: 'cost', desc: true }]}
            initialLimit={25}
            onRowClick={(r) => r.id && setFilter({ user: [r.id] })}
          />
        )}
      </Panel>
    </div>
  )
}
