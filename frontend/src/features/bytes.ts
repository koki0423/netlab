export type ByteUnit = 'auto' | 'B' | 'kB' | 'MB' | 'GB';

const scales: Record<Exclude<ByteUnit, 'auto'>, bigint> = {
  B: 1n, kB: 1000n, MB: 1000000n, GB: 1000000000n,
};

export function formatBytes(value: string | null | undefined, unit: ByteUnit): string {
  if (value == null || !/^\d+$/.test(value)) return '—';
  const bytes = BigInt(value);
  const selected = unit === 'auto'
    ? bytes >= scales.GB ? 'GB' : bytes >= scales.MB ? 'MB' : bytes >= scales.kB ? 'kB' : 'B'
    : unit;
  if (selected === 'B') return `${bytes} B`;
  const scale = scales[selected];
  const hundredths = (bytes * 100n + scale / 2n) / scale;
  return `${hundredths / 100n}.${String(hundredths % 100n).padStart(2, '0')} ${selected}`;
}
