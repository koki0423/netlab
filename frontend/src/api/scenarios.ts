export type ScenarioDocument={id:string;name:string;revision:number;yaml:string;created_ms:number;updated_ms:number};
export type ScenarioValidation={name:string;mode:string;duration_ms:number;restore_on_finish:boolean;events:{target:string}[]};
export type ScenarioRun={id:string;scenario_id:string;scenario_revision:number;user:string;status:string;created_ms:number;started_ms:number;finished_ms:number;active_index:number;error?:string;bindings:{port_a?:string;port_b?:string};experiment_links:Record<string,string>};
export type ScenarioEvent={index:number;scheduled_ms:number;started_ms:number;elapsed_ns:number;delay_ns:number;finished_ms:number;outcome:string;error?:string};
export type ScenarioSampling={interval_ms:number;status:string;error?:string;sample_count:number};
export type ScenarioSample={sequence:number;timestamp_ms:number;elapsed_ns:number;available:boolean;samples:Sample[]};
function csrf():string{return document.cookie.split('; ').find(v=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,init?:RequestInit):Promise<T>{const response=await fetch(path,init);if(!response.ok){let message=`シナリオ API エラー (${response.status})`;try {const data=await response.json() as {error?:{message?:string}};message=data.error?.message??message;}catch{/* keep HTTP status */}throw new Error(message);}if(response.status===204)return undefined as T;return response.json() as Promise<T>;}
function change(method:string,body:unknown):RequestInit{return {method,headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify(body)};}
export const listScenarios=(offset:number)=>request<ScenarioDocument[]>(`/api/v1/scenarios?offset=${offset}`);
export const getScenario=(id:string)=>request<ScenarioDocument>(`/api/v1/scenarios/${encodeURIComponent(id)}`);
export const validateScenario=(yaml:string)=>request<ScenarioValidation>('/api/v1/scenarios/validate',change('POST',{yaml}));
export const createScenario=(yaml:string)=>request<ScenarioDocument>('/api/v1/scenarios',change('POST',{yaml}));
export const updateScenario=(id:string,yaml:string,revision:number)=>request<ScenarioDocument>(`/api/v1/scenarios/${encodeURIComponent(id)}`,change('PUT',{yaml,revision}));
export const deleteScenario=(id:string,revision:number)=>request<void>(`/api/v1/scenarios/${encodeURIComponent(id)}`,change('DELETE',{revision}));
export const listScenarioRuns=(id:string,offset:number)=>request<ScenarioRun[]>(`/api/v1/scenarios/${encodeURIComponent(id)}/runs?offset=${offset}`);
export const scenarioRunEvents=(id:string,offset:number)=>request<ScenarioEvent[]>(`/api/v1/runs/${encodeURIComponent(id)}/events?offset=${offset}`);
export const scenarioRunSamples=(id:string,offset:number)=>request<{sampling:ScenarioSampling;samples:ScenarioSample[]}>(`/api/v1/runs/${encodeURIComponent(id)}/samples?offset=${offset}`);
export const startScenarioRun=(id:string,revision:number,bindings:{port_a?:string;port_b?:string},experiment_links:Record<string,string>)=>request<ScenarioRun>(`/api/v1/scenarios/${encodeURIComponent(id)}/runs`,change('POST',{revision,bindings,experiment_links}));
export const stopScenarioRun=(id:string)=>request<ScenarioRun>(`/api/v1/runs/${encodeURIComponent(id)}/stop`,change('POST',{}));
import type {Sample} from './client';
