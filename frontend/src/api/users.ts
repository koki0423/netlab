import type {User} from './client';
function csrf():string{return document.cookie.split('; ').find(v=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,options:RequestInit={}):Promise<T> {
  const response=await fetch(path,options);
  if(!response.ok){
    let code='';
    try{code=((await response.json()) as {error?:{code?:string}}).error?.code??'';}catch{ /* invalid error response */ }
    const messages:Record<string,string>={INVALID_CREDENTIALS:'現在のパスワードが正しくないか、変更済みです。',INVALID_REQUEST:'入力内容を確認してください。',USER_EXISTS:'同じユーザー名が既にあります。',FORBIDDEN:'この操作には管理者権限が必要です。',RATE_LIMITED:'試行回数が多すぎます。しばらく待ってください。',UNAUTHENTICATED:'ログインし直してください。'};
    throw new Error(messages[code]??'設定の操作に失敗しました。');
  }
  if(response.status===204)return undefined as T;
  return response.json() as Promise<T>;
}
const post=(value:unknown):RequestInit=>({method:'POST',headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify(value)});
export const listUsers=()=>request<{users:User[];truncated:boolean}>('/api/v1/users');
export const createViewer=(username:string,password:string)=>request<User>('/api/v1/users',post({username,password}));
export const changePassword=(current_password:string,new_password:string)=>request<void>('/api/v1/auth/password',post({current_password,new_password}));
