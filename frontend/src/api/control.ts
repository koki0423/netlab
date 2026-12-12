export type Profile = {delay_ms:number; jitter_ms:number; loss_pct:number; duplicate_pct:number; corrupt_pct:number; reorder_pct:number; rate_bps:number | null; limit_packets:number};
export type Plan = {id:string; revision:number; target:string; direction:string; previous:Profile | null; desired:Profile | null; disable:boolean; preflight:boolean; expires_at:string; warnings:string[]};
export type Operation = {id:string; plan_id:string; status:string; deadline:string; user:string; target:string; disable:boolean; preflight:boolean; effects:string[]; message?:string};
export type TargetState = {target:string; revision:number; desired:Profile | null; observed_qdisc:string; in_sync:boolean; pending:boolean; degraded:boolean; preflight_required:boolean};
export type Capabilities = {tc_control_enabled:boolean; reason?:'disabled'|'configuration_required'|'capability_required'; revision?:number; degraded?:boolean};
export type AuditRecord = {id:number; timestamp_ms:number; user:string; action:string; target:string; outcome:string};
export class ControlError extends Error {constructor(message:string, public operation?:Operation){super(message);}}
function csrf():string{return document.cookie.split('; ').find((v)=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length) ?? '';}
async function request<T>(path:string,options:RequestInit = {}):Promise<T>{
  const response = await fetch(path,options);
  const body: unknown = await response.json();
  if (!response.ok) {
    const value = body as {error?:{code?:string}; operation?:Operation};
    const messages:Record<string,string> = {TARGET_PROTECTED:'対象 NIC は保護されているか、許可設定に一致しません。',REVISION_CONFLICT:'状態が変更されました。再度プレビューしてください。',EXPIRED:'期限が切れました。',DEGRADED:'復旧または外部変更の確認が必要です。',PREFLIGHT_REQUIRED:'物理 NIC の事前検証を実行してください。',CONTROL_DISABLED:'通信品質制御は無効です。',CONTROL_REJECTED:'この設定または既存 qdisc は安全に変更できません。',AGENT_UNAVAILABLE:'Agent に接続できません。',AUDIT_UNAVAILABLE:'監査ログを記録できません。操作状態を確認してください。'};
    throw new ControlError(messages[value.error?.code ?? ''] ?? '操作に失敗しました。',value.operation);
  }
  return body as T;
}
export const capabilities = () => request<Capabilities>('/api/v1/capabilities');
export const activeOperation = () => request<Operation | null>('/api/v1/operations/active');
export const getOperation = (id:string) => request<Operation>(`/api/v1/operations/${encodeURIComponent(id)}`);
export const operationHistory = () => request<Operation[]>('/api/v1/operations');
export const getTarget = (id:string) => request<TargetState>(`/api/v1/tc/${encodeURIComponent(id)}`);
export const auditHistory = () => request<AuditRecord[]>('/api/v1/audit');
export const createPlan = (target:string,revision:number,profile:Profile | null,preflight=false) => request<Plan>('/api/v1/plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({kind:preflight?'tc_preflight':profile===null?'tc_disable':'tc_update',expected_revision:revision,target:{interface_id:target,direction:'egress'},profile})});
export const applyPlan = (id:string,key:string) => request<Operation>(`/api/v1/plans/${encodeURIComponent(id)}/apply`,{method:'POST',headers:{'X-CSRF-Token':csrf(),'Idempotency-Key':key}});
export const finishOperation = (id:string,action:'confirm'|'rollback') => request<Operation>(`/api/v1/operations/${encodeURIComponent(id)}/${action}`,{method:'POST',headers:{'X-CSRF-Token':csrf()}});
