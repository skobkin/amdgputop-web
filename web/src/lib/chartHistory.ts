import type { StatsSample } from '@/types';

export type ChartMetricKey =
  | 'gpuLoad'
  | 'vramUsed'
  | 'gttUsed'
  | 'sclk'
  | 'mclk'
  | 'temp'
  | 'tempHotspot'
  | 'power'
  | 'fan';

export interface ChartHistory {
  capacity: number;
  size: number;
  cursor: number;
  timestamps: Array<number | null>;
  gpuLoad: Array<number | null>;
  vramUsed: Array<number | null>;
  gttUsed: Array<number | null>;
  sclk: Array<number | null>;
  mclk: Array<number | null>;
  temp: Array<number | null>;
  tempHotspot: Array<number | null>;
  power: Array<number | null>;
  fan: Array<number | null>;
}

export function createChartHistory(capacity: number): ChartHistory {
  return {
    capacity,
    size: 0,
    cursor: 0,
    timestamps: new Array(capacity),
    gpuLoad: new Array(capacity),
    vramUsed: new Array(capacity),
    gttUsed: new Array(capacity),
    sclk: new Array(capacity),
    mclk: new Array(capacity),
    temp: new Array(capacity),
    tempHotspot: new Array(capacity),
    power: new Array(capacity),
    fan: new Array(capacity)
  };
}

export function appendChartSample(
  history: ChartHistory | undefined,
  sample: StatsSample,
  capacity: number
): ChartHistory {
  const next = history && history.capacity === capacity ? { ...history } : createChartHistory(capacity);
  const index = next.cursor;
  next.timestamps[index] = Date.parse(sample.ts);
  next.gpuLoad[index] = sample.metrics.gpu_busy_pct ?? null;
  next.vramUsed[index] = sample.metrics.vram_used_bytes ?? null;
  next.gttUsed[index] = sample.metrics.gtt_used_bytes ?? null;
  next.sclk[index] = sample.metrics.sclk_mhz ?? null;
  next.mclk[index] = sample.metrics.mclk_mhz ?? null;
  next.temp[index] = sample.metrics.temp_c ?? null;
  next.tempHotspot[index] = sample.metrics.temp_hotspot_c ?? null;
  next.power[index] = sample.metrics.power_w ?? null;
  next.fan[index] = sample.metrics.fan_rpm ?? null;
  next.cursor = (index + 1) % next.capacity;
  next.size = Math.min(next.size + 1, next.capacity);
  return next;
}

/**
 * Builds the series for one chart. Every key shares a single x array, so
 * the series of a multi-series chart stay aligned.
 */
export function buildChartSeries(
  history: ChartHistory,
  windowPoints: number,
  intervalMs: number,
  keys: ChartMetricKey[]
): { x: number[]; ys: Array<Array<number | null>> } {
  if (windowPoints <= 0) {
    return { x: [], ys: keys.map(() => []) };
  }
  const count = Math.min(history.size, windowPoints);
  const x: number[] = new Array(windowPoints);
  const ys: Array<Array<number | null>> = keys.map(() => new Array(windowPoints));
  if (count <= 0) {
    const now = Date.now();
    for (let i = 0; i < windowPoints; i += 1) {
      x[i] = now - (windowPoints - 1 - i) * intervalMs;
      for (const y of ys) {
        y[i] = null;
      }
    }
    return { x, ys };
  }
  const now = Date.now();
  const start = (history.cursor - count + history.capacity) % history.capacity;
  for (let i = 0; i < windowPoints; i += 1) {
    if (i < windowPoints - count) {
      const base = history.timestamps[start] ?? now;
      x[i] = base - (windowPoints - count - i) * intervalMs;
      for (const y of ys) {
        y[i] = null;
      }
      continue;
    }
    const idx = (start + (i - (windowPoints - count))) % history.capacity;
    x[i] = history.timestamps[idx] ?? now;
    keys.forEach((key, k) => {
      ys[k][i] = history[key][idx] ?? null;
    });
  }
  return { x, ys };
}
