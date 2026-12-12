import type { Sample } from '../api/client';
import type { TopologyPeer } from '../api/topology';

export function topologyModel(samples:Sample[], peers:TopologyPeer[]) {
  const byIndex=new Map(samples.map(s=>[s.interface.ifindex,s.interface]));
  const ids=new Set(samples.map(s=>s.interface.id));
  return {
    ports:samples.map(({interface:nic})=>({nic,master:nic.master_ifindex==null?null:byIndex.get(nic.master_ifindex)??null,peers:peers.filter(p=>p.interface_id===nic.id)})),
    unmatched:peers.filter(p=>!ids.has(p.interface_id)),
  };
}
