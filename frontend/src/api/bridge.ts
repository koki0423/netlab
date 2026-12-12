import type { Profile } from './control';

export type BridgePlan = { id:string; kind:'bridge'; target:string; secondary_target:string; revision:number; expires_at:string; desired:Profile; secondary_desired:Profile; update_of?:string };
export type BridgeOperation = { id:string; plan_id:string; kind:'bridge'; status:string; deadline:string; user:string; target:string; secondary_target:string; desired?:Profile; secondary_desired?:Profile; update_of?:string };
export class BridgeError extends Error {
  constructor(message:string, public operation?:BridgeOperation){super(message);}
}
function csrf():string{return document.cookie.split('; ').find((v)=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,options:RequestInit={}):Promise<T>{
  const response=await fetch(path,options), body:unknown=await response.json();
  if(!response.ok){
    const value=body as {error?:{code?:string};operation?:BridgeOperation};
    const messages:Record<string,string>={TARGET_PROTECTED:'対象ポートは保護されているか、許可設定に一致しません。',REVISION_CONFLICT:'他の設定や未確定操作と競合しています。状態を確認してください。',EXPIRED:'確認期限が切れました。',DEGRADED:'復旧または外部変更の確認が必要です。',CONTROL_DISABLED:'通信品質制御は無効です。',CONTROL_REJECTED:'選択したポートまたは設定ではブリッジを安全に実行できません。',AGENT_UNAVAILABLE:'Agent に接続できません。',AUDIT_UNAVAILABLE:'監査ログを記録できません。操作状態を確認してください。'};
    throw new BridgeError(messages[value.error?.code??'']??'ブリッジの操作に失敗しました。',value.operation);
  }
  return body as T;
}
export const planBridge=(target:string,secondaryTarget:string,revision:number,profile:Profile,secondaryProfile:Profile)=>request<BridgePlan>('/api/v1/bridge/plans',{method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify({target,secondary_target:secondaryTarget,expected_revision:revision,profile,secondary_profile:secondaryProfile})});
export const applyBridge=(id:string,key:string)=>request<BridgeOperation>(`/api/v1/bridge/plans/${encodeURIComponent(id)}/apply`,{method:'POST',headers:{'X-CSRF-Token':csrf(),'Idempotency-Key':key}});
export const activeBridge=()=>request<BridgeOperation|null>('/api/v1/bridge/operations/active');
export const ownedBridge=(target:string)=>request<BridgeOperation|null>(`/api/v1/bridge/targets/${encodeURIComponent(target)}`);
export const getBridge=(id:string)=>request<BridgeOperation>(`/api/v1/bridge/operations/${encodeURIComponent(id)}`);
export const finishBridge=(id:string,action:'confirm'|'rollback'|'restore')=>request<BridgeOperation>(`/api/v1/bridge/operations/${encodeURIComponent(id)}/${action}`,{method:'POST',headers:{'X-CSRF-Token':csrf()}});
