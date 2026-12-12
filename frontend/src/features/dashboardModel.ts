import type {Sample} from '../api/client';

export function linkSummary(samples:Sample[]) {
  return samples.reduce((summary,{interface:nic})=>{
    const state=nic.state.toLowerCase();
    if(state==='up') summary.up++;
    else if(state==='down') summary.down++;
    else summary.other++;
    return summary;
  },{up:0,down:0,other:0});
}

export type InterfaceFilter='all'|'device';

export function dashboardInterfaces(samples:Sample[],filter:InterfaceFilter) {
  return samples.filter(({interface:nic})=>filter==='all'||(nic.kind==='device'&&!nic.protected_reasons.includes('loopback')))
    .slice().sort((a,b)=>a.interface.ifindex-b.interface.ifindex);
}

export function hasMissingRates(samples:Sample[]) {
  return samples.some(({rates})=>[rates.rx_bps,rates.tx_bps].some(v=>v==null||!Number.isFinite(v)||v<0));
}
