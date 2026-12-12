export type RateUnit = 'auto'|'bps'|'kbps'|'Mbps'|'Gbps';
const scale:Record<Exclude<RateUnit,'auto'>,number> = {bps:1,kbps:1e3,Mbps:1e6,Gbps:1e9};
export function rateUnit(value:number, unit:RateUnit):Exclude<RateUnit,'auto'> {
  if(unit!=='auto') return unit;
  return value>=1e9?'Gbps':value>=1e6?'Mbps':value>=1e3?'kbps':'bps';
}
export function scaledRate(value:number|null|undefined, unit:Exclude<RateUnit,'auto'>):number|null {
  return value==null||!Number.isFinite(value)?null:value/scale[unit];
}
export function formatRate(value:number|null|undefined, unit:RateUnit):string {
  if(value==null||!Number.isFinite(value)) return '—';
  const selected=rateUnit(value,unit);
  return `${(value/scale[selected]).toFixed(selected==='bps'?1:2)} ${selected}`;
}
