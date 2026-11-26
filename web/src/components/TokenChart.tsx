import { useApi, useDash, useInView } from '../dash'
import type { AnomalyPoint, TimeseriesPoint } from '../types'
import { ChartLegend, Line, PartialNote, chartOptions, groupSeries, CHART } from './charts'
import { Panel, PanelLoading } from './Panel'
import { fmtTokens } from '../lib/format'

// The token.usage metric only carries input/output per the OTel semconv;
// cache breakdown lives on spans (see the cost views and Cache Hit Rate panel).
const TOKEN_SPECS = {
  input: { label: 'Input', color: CHART.blue, fill: true },
  output: { label: 'Output', color: CHART.turquoise, fill: true },
}

// TokenChart plots token usage per type and overlays red markers on buckets
// where consumption spikes above the rolling baseline (z-score ≥ 3).
export function TokenChart({ className }: { className?: string }) {
  const { spanMs, from, to } = useDash()
  const view = useInView()
  const tokens = useApi<TimeseriesPoint[]>('/api/genai/token-timeseries', undefined, { enabled: view.inView })
  const anomalies = useApi<AnomalyPoint[]>('/api/genai/anomaly-timeseries', undefined, { enabled: view.inView })

  const loading = tokens.loading || anomalies.loading
  const points = tokens.data ?? []

  let content
  if (loading) {
    content = <PanelLoading />
  } else {
    const { buckets, labels, datasets, hasPartial, partialCount } = groupSeries(points, spanMs, TOKEN_SPECS, { from, to })
    const flagged = (anomalies.data ?? []).filter((a) => a.score >= 3)
    const markerData = buckets.map((b) => {
      const hits = flagged.filter((a) => new Date(a.bucket).getTime() === new Date(b).getTime())
      return hits.length ? Math.max(...hits.map((a) => a.tokens)) : null
    })
    const allDatasets: any[] = [...datasets]
    if (markerData.some((v) => v !== null)) {
      allDatasets.push({
        label: 'Anomaly',
        data: markerData,
        showLine: false,
        pointRadius: 6,
        pointHoverRadius: 8,
        pointStyle: 'rectRot',
        borderColor: CHART.negative,
        backgroundColor: CHART.negative,
        borderWidth: 2,
      })
    }
    content = (
      <div>
        <ChartLegend items={allDatasets.map((d) => ({ label: d.label, color: d.borderColor }))} />
        <div className="h-72">
          <Line data={{ labels, datasets: allDatasets }} options={chartOptions({ yFmt: fmtTokens })} />
        </div>
        {hasPartial && <PartialNote count={partialCount} />}
      </div>
    )
  }

  return (
    <Panel
      ref={view.ref}
      title="Token Usage"
      sub="Tokens per interval; markers flag consumption spikes above the rolling baseline"
      className={className}
    >
      {content}
    </Panel>
  )
}
