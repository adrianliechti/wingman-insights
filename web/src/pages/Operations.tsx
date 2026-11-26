import { CircleCheck } from 'lucide-react'
import { useApi, useDash, useInView } from '../dash'
import { opsViews, resolveView } from '../nav'
import type { HTTPErrorsByCodeRow, HTTPSummaryRow, TimeseriesPoint, ToolStatRow } from '../types'
import { Panel, PanelLoading, PanelMessage, Stale } from '../components/Panel'
import { DataTable, type DataTableColumns } from '../components/DataTable'
import { Bar, TimeseriesPanel, chartOptions, CHART } from '../components/charts'
import { fmtDuration, fmtTokens } from '../lib/format'
import { Traces } from './Traces'

// avgPeak collapses a timeseries into the mean and max bucket total over the
// window. Series split across labels (e.g. server/client) are summed within
// each bucket first, so Peak is the busiest interval's combined total.
function avgPeak(points?: TimeseriesPoint[] | null): { avg: number; peak: number } | null {
  if (!points || points.length === 0) return null
  const byBucket = new Map<string, number>()
  for (const p of points) byBucket.set(p.bucket, (byBucket.get(p.bucket) ?? 0) + p.value)
  const totals = [...byBucket.values()]
  return {
    avg: totals.reduce((a, b) => a + b, 0) / totals.length,
    peak: Math.max(...totals),
  }
}

function AvgPeak({ stats, fmt }: { stats: { avg: number; peak: number } | null; fmt: (v: number) => string }) {
  if (!stats) return null
  return (
    <div className="whitespace-nowrap text-right text-xs text-gray-500">
      <span className="tabular-nums">Avg {fmt(stats.avg)}</span>
      <span className="mx-1.5 text-gray-300 dark:text-gray-700">·</span>
      <span className="tabular-nums">Peak {fmt(stats.peak)}</span>
    </div>
  )
}

const DIRECTION_SPECS = {
  server: { label: 'Server (inbound)', color: CHART.blue, fill: true },
  client: { label: 'Client (outbound)', color: CHART.turquoise, fill: true },
}

const PERCENTILE_SPECS = {
  p50: { label: 'p50', color: CHART.positive },
  p95: { label: 'p95', color: CHART.warning },
  p99: { label: 'p99', color: CHART.negative },
}

const httpSummaryColumns: DataTableColumns<HTTPSummaryRow> = [
  { accessorKey: 'direction', header: 'Direction' },
  { accessorKey: 'method', header: 'Method' },
  {
    accessorKey: 'route',
    header: 'Route',
    cell: (c) => <span className="font-mono text-xs text-gray-900 dark:text-gray-100">{c.getValue() || '—'}</span>,
  },
  { accessorKey: 'total_requests', header: 'Requests', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  { accessorKey: 'avg_duration', header: 'Avg Latency', meta: { align: 'right' }, cell: (c) => fmtDuration(c.getValue()) },
  {
    id: 'error_rate',
    header: 'Errors',
    meta: { align: 'right' },
    accessorFn: (r) => (r.total_requests > 0 ? r.error_count / r.total_requests : 0),
    cell: (c) => {
      const rate = c.getValue() as number
      return (
        <span className={rate > 0.05 ? 'text-red-500 dark:text-red-400' : rate > 0 ? 'text-amber-500' : ''}>
          {(rate * 100).toFixed(2)}%
        </span>
      )
    },
  },
]

const toolColumns: DataTableColumns<ToolStatRow> = [
  { accessorKey: 'mcp_server', header: 'MCP Server', cell: (c) => c.getValue() || '—' },
  {
    accessorKey: 'tool_name',
    header: 'Tool',
    cell: (c) => <span className="font-mono text-xs text-gray-900 dark:text-gray-100">{c.getValue()}</span>,
  },
  { accessorKey: 'count', header: 'Calls', meta: { align: 'right' }, cell: (c) => fmtTokens(c.getValue()) },
  { accessorKey: 'avg_duration', header: 'Avg Duration', meta: { align: 'right' }, cell: (c) => fmtDuration(c.getValue()) },
  {
    id: 'error_rate',
    header: 'Errors',
    meta: { align: 'right' },
    accessorFn: (r) => (r.count > 0 ? r.error_count / r.count : 0),
    cell: (c) => {
      const rate = c.getValue() as number
      return (
        <span className={rate > 0.05 ? 'text-red-500 dark:text-red-400' : rate > 0 ? 'text-amber-500' : ''}>
          {(rate * 100).toFixed(2)}%
        </span>
      )
    },
  },
]

// Only the active view is mounted, so inactive views issue no queries.
export function Operations() {
  const { search } = useDash()
  switch (resolveView(opsViews, search.view)) {
    case 'traces': return <Traces />
    default: return <OperationsMetrics />
  }
}

function OperationsMetrics() {
  const { spanMs } = useDash()
  const v = {
    percentiles: useInView(),
    errorRate: useInView(),
    ttfc: useInView(),
    throughput: useInView(),
    httpRequests: useInView(),
    httpLatency: useInView(),
    httpErrorsByCode: useInView(),
    tools: useInView(),
    httpSummary: useInView(),
  }
  const percentiles = useApi<TimeseriesPoint[]>('/api/ops/latency-percentiles', undefined, { enabled: v.percentiles.inView })
  const ttfc = useApi<TimeseriesPoint[]>('/api/ops/ttfc-timeseries', undefined, { enabled: v.ttfc.inView })
  const throughput = useApi<TimeseriesPoint[]>('/api/ops/throughput', undefined, { enabled: v.throughput.inView })
  const errorRate = useApi<TimeseriesPoint[]>('/api/ops/error-rate', undefined, { enabled: v.errorRate.inView })
  const tools = useApi<ToolStatRow[]>('/api/ops/tools', undefined, { enabled: v.tools.inView })
  const httpRequests = useApi<TimeseriesPoint[]>('/api/http/requests-timeseries', undefined, { enabled: v.httpRequests.inView })
  const httpLatency = useApi<TimeseriesPoint[]>('/api/http/timeseries', undefined, { enabled: v.httpLatency.inView })
  const httpErrorsByCode = useApi<HTTPErrorsByCodeRow[]>('/api/http/errors-by-code', undefined, { enabled: v.httpErrorsByCode.inView })
  const httpSummary = useApi<HTTPSummaryRow[]>('/api/http/summary', undefined, { enabled: v.httpSummary.inView })

  return (
    <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
      <Panel ref={v.percentiles.ref} title="Latency Percentiles" sub="Per-request durations from spans">
        <TimeseriesPanel
          points={percentiles.data}
          spanMs={spanMs}
          specs={PERCENTILE_SPECS}
          yFmt={(v) => fmtDuration(v)}
          loading={percentiles.loading}
        />
      </Panel>

      <Panel ref={v.errorRate.ref} title="Error Rate" sub="Share of failed GenAI operations">
        <TimeseriesPanel
          points={errorRate.data}
          spanMs={spanMs}
          specs={{ '': { label: 'Errors', color: CHART.negative, fill: true } }}
          yFmt={(v) => v.toFixed(2) + '%'}
          yMin={0}
          loading={errorRate.loading}
        />
      </Panel>

      <Panel ref={v.ttfc.ref} title="Time to First Chunk" sub="Streaming responsiveness per model">
        <TimeseriesPanel points={ttfc.data} spanMs={spanMs} yFmt={(v) => fmtDuration(v)} loading={ttfc.loading} />
      </Panel>

      <Panel
        ref={v.throughput.ref}
        title="Throughput"
        sub="Output tokens per second of model time"
        action={<AvgPeak stats={avgPeak(throughput.data)} fmt={(v) => fmtTokens(v) + '/s'} />}
      >
        <TimeseriesPanel
          points={throughput.data}
          spanMs={spanMs}
          specs={{ '': { label: 'Tokens/sec', color: CHART.petrol, fill: true } }}
          yFmt={(v) => fmtTokens(v) + '/s'}
          loading={throughput.loading}
        />
      </Panel>

      <Panel
        ref={v.httpRequests.ref}
        title="HTTP Requests"
        sub="Inbound and outbound requests per interval"
        className="lg:col-span-2"
        action={<AvgPeak stats={avgPeak(httpRequests.data)} fmt={fmtTokens} />}
      >
        <TimeseriesPanel
          points={httpRequests.data}
          spanMs={spanMs}
          specs={DIRECTION_SPECS}
          yFmt={fmtTokens}
          loading={httpRequests.loading}
        />
      </Panel>

      <Panel ref={v.httpLatency.ref} title="HTTP Latency" sub="Average request duration">
        <TimeseriesPanel
          points={httpLatency.data}
          spanMs={spanMs}
          specs={DIRECTION_SPECS}
          yFmt={(v) => fmtDuration(v)}
          loading={httpLatency.loading}
        />
      </Panel>

      <Panel ref={v.httpErrorsByCode.ref} title="HTTP Errors by Status Code">
        {httpErrorsByCode.firstLoad ? (
          <PanelLoading />
        ) : (httpErrorsByCode.data ?? []).length === 0 ? (
          <PanelMessage>
            <CircleCheck className="h-4 w-4 text-emerald-500" />
            No errors
          </PanelMessage>
        ) : (
          <Stale when={httpErrorsByCode.stale}>
            <div className="h-56">
              <Bar
                data={{
                  labels: httpErrorsByCode.data!.map((d) => String(d.status_code)),
                  datasets: [{ data: httpErrorsByCode.data!.map((d) => d.count), backgroundColor: CHART.negative, borderRadius: 4 }],
                }}
                options={chartOptions()}
              />
            </div>
          </Stale>
        )}
      </Panel>

      <Panel ref={v.tools.ref} title="Tools" sub="execute_tool spans per tool">
        {tools.firstLoad ? (
          <PanelLoading />
        ) : (tools.data ?? []).length === 0 ? (
          <PanelMessage>
            <CircleCheck className="h-4 w-4 text-emerald-500" />
            No tool calls in range
          </PanelMessage>
        ) : (
          <DataTable loading={tools.loading} data={tools.data!} columns={toolColumns} initialSort={[{ id: 'count', desc: true }]} />
        )}
      </Panel>

      <Panel ref={v.httpSummary.ref} title="Routes" sub="Latency and error rate per route" className="lg:col-span-2">
        {httpSummary.firstLoad ? (
          <PanelLoading />
        ) : (httpSummary.data ?? []).length === 0 ? (
          <PanelMessage>No data</PanelMessage>
        ) : (
          <DataTable loading={httpSummary.loading} data={httpSummary.data!} columns={httpSummaryColumns} initialSort={[{ id: 'total_requests', desc: true }]} initialLimit={25} />
        )}
      </Panel>
    </div>
  )
}
