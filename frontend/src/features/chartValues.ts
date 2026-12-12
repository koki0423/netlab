/** Format an already-scaled chart value without changing the sample itself. */
export function formatTooltipValue(value:number|null|undefined):string {
  if (value == null || !Number.isFinite(value)) return '—';
  return value.toLocaleString('ja-JP', {maximumFractionDigits:3});
}
