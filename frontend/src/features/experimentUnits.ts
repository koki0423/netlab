import {formatRate,rateUnit,type RateUnit} from './rates';
import type {Stats} from '../api/experiments';

export function statsRateUnit(stats:Stats, weighted:number|null|undefined, unit:RateUnit) {
  const values=[stats.mean,stats.min,stats.max,stats.stddev,stats.p50,stats.p95,stats.p99,weighted];
  const peak=values.reduce<number>((max,value)=>value!=null&&Number.isFinite(value)?Math.max(max,Math.abs(value)):max,0);
  return rateUnit(peak,unit);
}
export function statsValue(key:string,value:number|null|undefined,unit:Exclude<RateUnit,'auto'>):string {
  if(key.endsWith('_bps'))return formatRate(value,unit);
  return value==null||!Number.isFinite(value)?'—':value.toLocaleString('ja-JP',{maximumFractionDigits:2});
}
