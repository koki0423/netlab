import type {ByteUnit} from './bytes';
import type {RateUnit} from './rates';

export type UnitPreferences={rate:RateUnit;bytes:ByteUnit};
const key='netlab.display-units.v1';
const rates:RateUnit[]=['auto','bps','kbps','Mbps','Gbps'];
const bytes:ByteUnit[]=['auto','B','kB','MB','GB'];
export const defaultUnits:UnitPreferences={rate:'auto',bytes:'auto'};

export function readUnits(storage:Pick<Storage,'getItem'>):{units:UnitPreferences;error:boolean} {
  try {
    const raw=storage.getItem(key);
    if(!raw)return {units:defaultUnits,error:false};
    const parsed:unknown=JSON.parse(raw);
    if(typeof parsed!=='object'||parsed===null||!('rate' in parsed)||!('bytes' in parsed)||!rates.includes(parsed.rate as RateUnit)||!bytes.includes(parsed.bytes as ByteUnit)) return {units:defaultUnits,error:false};
    return {units:{rate:parsed.rate as RateUnit,bytes:parsed.bytes as ByteUnit},error:false};
  } catch {return {units:defaultUnits,error:true};}
}
export function writeUnits(storage:Pick<Storage,'setItem'>,units:UnitPreferences):boolean {
  try {storage.setItem(key,JSON.stringify(units));return true;} catch {return false;}
}
