export type Experiment = {id:string;name:string;target:string;mode:'endpoint'|'bridge';status:string;started_ms:number;ended_ms:number|null;elapsed_ns:number;pinned:boolean;error?:string;metadata?:{interfaces?:{id:string;name:string}[];scenario_restore_on_finish?:boolean}};
export type Stats = {count:number;missing:number;mean:number|null;min:number|null;max:number|null;stddev:number|null;p50:number|null;p95:number|null;p99:number|null};
export type ExperimentDetail = {experiment:Experiment;targets:string[];summary_target:string;summary:{metrics:Record<string,Stats>;weighted_bps:Record<string,number|null>};recording_error:string;workflow?:{user:string;stop_mode:'manual'|'auto';duration_ms:number;scenario_id?:string;run_id?:string;stop_requested:boolean};scenario_run?:{status:string;error?:string;yaml?:string}};
function csrf():string{return document.cookie.split('; ').find(v=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length) ?? '';}
async function request<T>(url:string,init?:RequestInit):Promise<T>{const r=await fetch(url,init);if(!r.ok){let message=`実験 API エラー (${r.status})`;try{const body=await r.json() as {error?:{message?:string}};message=body.error?.message ?? message;}catch{/* HTTP status remains available */}throw new Error(message);}if(r.status===204)return undefined as T;return r.json() as Promise<T>;}
const change=(body?:unknown):RequestInit=>({method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:body===undefined?undefined:JSON.stringify(body)});
export type ExperimentEvent = {id:number;timestamp_ms:number;elapsed_ns:number;kind:string;payload:unknown};
export const listExperiments=(offset:number)=>request<Experiment[]>(`/api/v1/experiments?offset=${offset}`);
export const experimentEvents=(id:string,period:URLSearchParams,offset:number)=>{const p=new URLSearchParams(period);p.set('offset',String(offset));return request<ExperimentEvent[]>(`/api/v1/experiments/${encodeURIComponent(id)}/events?${p.toString()}`);};
export const startExperiment=(name:string,target:string,mode:string)=>request<Experiment>('/api/v1/experiments',change({name,target,mode}));
export const startIntegratedExperiment=(input:{name:string;mode:string;targets:string[];yaml:string;stop_mode:'manual'|'auto';duration_ms:number})=>request<Experiment>('/api/v1/experiments/integrated',change(input));
export const stopIntegratedExperiment=(id:string)=>request<void>(`/api/v1/experiments/${encodeURIComponent(id)}/integrated-stop`,change());
export const stopExperiment=(id:string)=>request<Experiment>(`/api/v1/experiments/${encodeURIComponent(id)}/stop`,change());
export const pinExperiment=(id:string,pinned:boolean)=>request<void>(`/api/v1/experiments/${encodeURIComponent(id)}/pin`,change({pinned}));
export const experimentDetail=(id:string,period:string)=>request<ExperimentDetail>(`/api/v1/experiments/${encodeURIComponent(id)}${period}`);
export const exportURL=(id:string,format:'csv'|'json',period:URLSearchParams)=>{const p=new URLSearchParams(period);p.set('format',format);return `/api/v1/experiments/${encodeURIComponent(id)}/export?${p.toString()}`;};
export const tableExportURL=(id:string,kind:'samples'|'events',period:URLSearchParams)=>`/api/v1/experiments/${encodeURIComponent(id)}/export/${kind}?${period.toString()}`;
