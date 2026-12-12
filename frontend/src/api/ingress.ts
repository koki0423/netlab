import type { Profile } from './control';

export type IngressPlan = {id:string;target:string;revision:number;expires_at:string;desired:Profile;update_of?:string;promotion_desired?:Profile;shared_legacy?:boolean};
export type IngressOperation = {id:string;plan_id:string;status:string;deadline:string;user:string;target:string;desired?:Profile;update_of?:string;promotion_desired?:Profile;shared_legacy?:boolean};
export class IngressError extends Error {
  constructor(message:string,public operation?:IngressOperation){super(message);}
}
function csrf():string{return document.cookie.split('; ').find((v)=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,options:RequestInit={}):Promise<T>{
  const response=await fetch(path,options), body:unknown=await response.json();
  if(!response.ok){
    const value=body as {error?:{code?:string};operation?:IngressOperation};
    const messages:Record<string,string>={TARGET_PROTECTED:'対象 NIC は保護されているか、許可設定に一致しません。',REVISION_CONFLICT:'他の設定や未確定操作と競合しています。状態を確認してください。',EXPIRED:'確認期限が切れました。',DEGRADED:'復旧または外部変更の確認が必要です。',CONTROL_DISABLED:'通信品質制御は無効です。',CONTROL_REJECTED:'この NIC または設定では受信制御を安全に実行できません。',AGENT_UNAVAILABLE:'Agent に接続できません。',AUDIT_UNAVAILABLE:'監査ログを記録できません。操作状態を確認してください。'};
    throw new IngressError(messages[value.error?.code??'']??'受信制御の操作に失敗しました。',value.operation);
  }
  return body as T;
}
export const planIngress=(target:string,revision:number,profile:Profile)=>request<IngressPlan>('/api/v1/ingress/plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,expected_revision:revision,profile})});
export const planIngressPromotion=(target:string,revision:number,profile:Profile)=>request<IngressPlan>('/api/v1/ingress/promote-plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,expected_revision:revision,profile})});
export const applyIngress=(id:string,key:string)=>request<IngressOperation>(`/api/v1/ingress/plans/${encodeURIComponent(id)}/apply`,{method:'POST',headers:{'X-CSRF-Token':csrf(),'Idempotency-Key':key}});
export const activeIngress=()=>request<IngressOperation|null>('/api/v1/ingress/operations/active');
export const ownedIngress=(target:string)=>request<IngressOperation|null>(`/api/v1/ingress/targets/${encodeURIComponent(target)}`);
export const getIngress=(id:string)=>request<IngressOperation>(`/api/v1/ingress/operations/${encodeURIComponent(id)}`);
export const finishIngress=(id:string,action:'confirm'|'rollback'|'restore')=>request<IngressOperation>(`/api/v1/ingress/operations/${encodeURIComponent(id)}/${action}`,{method:'POST',headers:{'X-CSRF-Token':csrf()}});
