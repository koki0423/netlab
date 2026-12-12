import type { Profile } from './control';

export type DuplexPlan = {id:string;kind:'duplex';target:string;revision:number;expires_at:string;desired:Profile;secondary_desired:Profile;update_of?:string;disabled_direction?:'ingress'|'egress';enable_direction?:'ingress'|'egress'};
export type DuplexOperation = {id:string;plan_id:string;kind:'duplex';status:string;deadline:string;user:string;target:string;desired?:Profile;secondary_desired?:Profile;update_of?:string;disabled_direction?:'ingress'|'egress';enable_direction?:'ingress'|'egress'};
export class DuplexError extends Error {constructor(message:string,public operation?:DuplexOperation){super(message);}}
function csrf():string{return document.cookie.split('; ').find((v)=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,options:RequestInit={}):Promise<T>{
  const response=await fetch(path,options),body:unknown=await response.json();
  if(!response.ok){
    const value=body as {error?:{code?:string};operation?:DuplexOperation};
    const messages:Record<string,string>={TARGET_PROTECTED:'対象 NIC は保護されているか、許可設定に一致しません。',REVISION_CONFLICT:'他の設定や未確定操作と競合しています。状態を確認してください。',EXPIRED:'確認期限が切れました。',DEGRADED:'復旧または外部変更の確認が必要です。',CONTROL_DISABLED:'通信品質制御は無効です。',CONTROL_REJECTED:'この NIC または設定では送受信を安全に制御できません。',AGENT_UNAVAILABLE:'Agent に接続できません。',AUDIT_UNAVAILABLE:'監査ログを記録できません。操作状態を確認してください。'};
    throw new DuplexError(messages[value.error?.code??'']??'送受信制御の操作に失敗しました。',value.operation);
  }
  return body as T;
}
export const planDuplex=(target:string,revision:number,ingress:Profile,egress:Profile)=>request<DuplexPlan>('/api/v1/duplex/plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,expected_revision:revision,ingress,egress})});
export const planDuplexDisable=(target:string,revision:number,direction:'ingress'|'egress')=>request<DuplexPlan>('/api/v1/duplex/disable-plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,expected_revision:revision,direction})});
export const planDuplexEnable=(target:string,revision:number,direction:'ingress'|'egress')=>request<DuplexPlan>('/api/v1/duplex/enable-plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,expected_revision:revision,direction})});
export const applyDuplex=(id:string,key:string)=>request<DuplexOperation>(`/api/v1/duplex/plans/${encodeURIComponent(id)}/apply`,{method:'POST',headers:{'X-CSRF-Token':csrf(),'Idempotency-Key':key}});
export const activeDuplex=()=>request<DuplexOperation|null>('/api/v1/duplex/operations/active');
export const ownedDuplex=(target:string)=>request<DuplexOperation|null>(`/api/v1/duplex/targets/${encodeURIComponent(target)}`);
export const getDuplex=(id:string)=>request<DuplexOperation>(`/api/v1/duplex/operations/${encodeURIComponent(id)}`);
export const finishDuplex=(id:string,action:'confirm'|'rollback'|'restore')=>request<DuplexOperation>(`/api/v1/duplex/operations/${encodeURIComponent(id)}/${action}`,{method:'POST',headers:{'X-CSRF-Token':csrf()}});
