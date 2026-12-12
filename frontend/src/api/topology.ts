export type TopologyPeer = {id:string;interface_id:string;name:string;address:string;note:string;revision:number};
export type PeerInput = Pick<TopologyPeer,'interface_id'|'name'|'address'|'note'> & {revision?:number};
function csrf():string{return document.cookie.split('; ').find(v=>v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length)??'';}
async function request<T>(path:string,init?:RequestInit):Promise<T>{
  const response=await fetch(path,init);
  if(!response.ok){
    let message=`対向情報を取得・保存できません (${response.status})`;
    if(response.status===409) message='他の操作で対向情報が変更されました。再読み込みしてください。';
    if(response.status===400) message='入力内容を確認してください。IP アドレスは IPv4、IPv6、または CIDR で入力します。';
    throw new Error(message);
  }
  return response.status===204?undefined as T:response.json() as Promise<T>;
}
function change(method:string,body:unknown):RequestInit{return {method,headers:{'Content-Type':'application/json','X-CSRF-Token':csrf()},body:JSON.stringify(body)};}
export const listTopologyPeers=()=>request<TopologyPeer[]>('/api/v1/topology/peers');
export const createTopologyPeer=(peer:PeerInput)=>request<TopologyPeer>('/api/v1/topology/peers',change('POST',peer));
export const updateTopologyPeer=(id:string,peer:PeerInput)=>request<TopologyPeer>(`/api/v1/topology/peers/${encodeURIComponent(id)}`,change('PUT',peer));
export const deleteTopologyPeer=(id:string,revision:number)=>request<void>(`/api/v1/topology/peers/${encodeURIComponent(id)}`,change('DELETE',{revision}));
