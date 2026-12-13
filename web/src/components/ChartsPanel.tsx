import type { FunctionalComponent } from 'preact';
import { useMemo } from 'preact/hooks';
import UPlotChart, { type ChartSeries } from '@/components/UPlotChart';
import type { ChartHistory, ChartMetricKey } from '@/lib/chartHistory';
import { buildChartSeries } from '@/lib/chartHistory';
import { metricSupported } from '@/lib/capabilities';
import { getCssVar, type ResolvedTheme } from '@/lib/theme';
import { useAppStore } from '@/store';
import type { MetricCapabilities } from '@/types';
import {
  formatBytes,
  formatMHz,
  formatPercent,
  formatPower,
  formatRPM,
  formatTemperature
} from '@/lib/format';

interface ChartOverlay {
  key: ChartMetricKey;
  metric: keyof MetricCapabilities;
  label: string;
  strokeVar: string;
  fallbackStroke: string;
  dash?: number[];
}

interface ChartDefinition {
  key: ChartMetricKey;
  metric: keyof MetricCapabilities;
  title: string;
  /** Series label of the primary metric; defaults to the title. */
  label?: string;
  strokeVar: string;
  fallbackStroke: string;
  /** Extra series drawn on the same chart, each gated by its own metric. */
  overlays?: ChartOverlay[];
  formatValue: (value: number | null) => string;
}

interface VisibleChart {
  definition: ChartDefinition;
  overlays: ChartOverlay[];
}

const CHARTS: ChartDefinition[] = [
  {
    key: 'gpuLoad',
    metric: 'gpu_busy_pct',
    title: 'GPU Load',
    strokeVar: '--chart-load',
    fallbackStroke: 'rgba(108, 92, 231, 0.9)',
    formatValue: (value) => formatPercent(value, 1)
  },
  {
    key: 'vramUsed',
    metric: 'vram',
    title: 'VRAM Usage',
    strokeVar: '--chart-vram',
    fallbackStroke: 'rgba(129, 236, 236, 0.85)',
    formatValue: (value) => formatBytes(value, 1)
  },
  {
    key: 'gttUsed',
    metric: 'gtt',
    title: 'GTT Usage',
    strokeVar: '--chart-gtt',
    fallbackStroke: 'rgba(252, 211, 77, 0.85)',
    formatValue: (value) => formatBytes(value, 1)
  },
  {
    key: 'sclk',
    metric: 'sclk_mhz',
    title: 'Core Clock',
    strokeVar: '--chart-sclk',
    fallbackStroke: 'rgba(255, 118, 117, 0.85)',
    formatValue: (value) => formatMHz(value)
  },
  {
    key: 'mclk',
    metric: 'mclk_mhz',
    title: 'Memory Clock',
    strokeVar: '--chart-mclk',
    fallbackStroke: 'rgba(162, 155, 254, 0.85)',
    formatValue: (value) => formatMHz(value)
  },
  {
    key: 'temp',
    metric: 'temp_c',
    title: 'Temperature',
    label: 'Edge',
    strokeVar: '--chart-temp',
    fallbackStroke: 'rgba(255, 204, 112, 0.85)',
    overlays: [
      {
        key: 'tempHotspot',
        metric: 'temp_hotspot_c',
        label: 'Hotspot',
        strokeVar: '--chart-temp-hotspot',
        fallbackStroke: 'rgba(244, 114, 182, 0.9)',
        dash: [4, 3]
      }
    ],
    formatValue: (value) => formatTemperature(value)
  },
  {
    key: 'power',
    metric: 'power_w',
    title: 'Power',
    strokeVar: '--chart-power',
    fallbackStroke: 'rgba(116, 185, 255, 0.85)',
    formatValue: (value) => formatPower(value)
  },
  {
    key: 'fan',
    metric: 'fan_rpm',
    title: 'Fan',
    strokeVar: '--chart-fan',
    fallbackStroke: 'rgba(214, 48, 49, 0.85)',
    formatValue: (value) => formatRPM(value)
  }
];

interface Props {
  history: ChartHistory;
  windowPoints: number;
  intervalMs: number;
  capabilities?: MetricCapabilities | null;
}

const ChartsPanel: FunctionalComponent<Props> = ({ history, windowPoints, intervalMs, capabilities }) => {
  const resolvedTheme = useAppStore((state) => state.resolvedTheme);

  const charts = useMemo<VisibleChart[]>(() => {
    return CHARTS.filter((chart) => metricSupported(capabilities, chart.metric)).map((definition) => ({
      definition,
      overlays: (definition.overlays ?? []).filter((overlay) => metricSupported(capabilities, overlay.metric))
    }));
  }, [capabilities]);

  // Series configs come from CSS variables so they follow the active theme.
  // They live in their own memo, independent of `history`: UPlotChart
  // rebuilds the plot whenever the `series` identity changes, so a new
  // array on every sample would recreate each chart on every tick.
  const seriesByChart = useMemo(() => {
    return new Map<ChartMetricKey, ChartSeries[]>(
      charts.map(({ definition, overlays }) => [
        definition.key,
        [
          {
            label: definition.label ?? definition.title,
            stroke: getCssVar(definition.strokeVar, definition.fallbackStroke)
          },
          ...overlays.map((overlay) => ({
            label: overlay.label,
            stroke: getCssVar(overlay.strokeVar, overlay.fallbackStroke),
            dash: overlay.dash
          }))
        ]
      ])
    );
    // `resolvedTheme` is a dependency because the CSS variable values change with it.
  }, [charts, resolvedTheme]);

  const chartData = useMemo(() => {
    return charts.map(({ definition, overlays }) => {
      const { x, ys } = buildChartSeries(history, windowPoints, intervalMs, [
        definition.key,
        ...overlays.map((overlay) => overlay.key)
      ]);
      return { definition, data: [x, ...ys] as [number[], ...Array<Array<number | null>>] };
    });
  }, [charts, history, intervalMs, windowPoints]);

  return (
    <div class="charts-grid">
      {chartData.map(({ definition, data }) => (
        <UPlotChart
          key={definition.key}
          title={definition.title}
          data={data}
          // Both memos derive from `charts`, so every visible chart has an entry.
          series={seriesByChart.get(definition.key)!}
          theme={resolvedTheme}
          valueFormatter={definition.formatValue}
        />
      ))}
    </div>
  );
};

export default ChartsPanel;
