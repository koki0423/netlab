import {Alert,Button,Card,Group,NumberInput,Select,Stack,Table,Text,Title} from '@mantine/core';
import {useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {useEffect,useRef,useState} from 'react';
import type {Sample,User} from '../api/client';
import {flowStatus,startFlow,stopFlow,tcpStatus,systemStatus} from '../api/flows';
import {formatBytes,type ByteUnit} from './bytes';

export function Flows({samples,user,online,byteUnit}:{samples:Sample[];user:User;online:boolean;byteUnit:ByteUnit}){
  const client=useQueryClient(),[target,setTarget]=useState<string|null>(null),[secondary,setSecondary]=useState<string|null>(null),[mode,setMode]=useState<string|null>('endpoint'),[seconds,setSeconds]=useState<number|string>(60);
  const status=useQuery({queryKey:['flow-status'],queryFn:flowStatus,refetchInterval:1000,retry:false});
  const refresh=()=>{void client.invalidateQueries({queryKey:['flow-status']});};
  const start=useMutation({mutationFn:()=>startFlow(target!,mode==='inline_ingress'?(secondary??''):'',mode!,Number(seconds)),onSuccess:refresh});
  const stop=useMutation({mutationFn:stopFlow,onSuccess:refresh});
  const error=start.error||stop.error,flow=status.data,running=flow?.status==='running';
  return <Card withBorder><Stack><Title order={4}>フロー監視</Title><Text size="sm">選択した NIC の TCP／UDP ヘッダーから集計します。データ本体は保存しません。中継モード はポートの入力側だけを数えます。</Text>
    {status.error && <Alert color="gray">フロー監視は無効、または Agent に接続できません。設定と権限を確認してください。</Alert>}{error && <Alert color="red">{error.message}</Alert>}
    {user.role==='admin' && <><Group grow><Select label="対象 NIC" value={target} onChange={setTarget} disabled={running} data={samples.map(s=>({value:s.interface.id,label:s.interface.name}))}/><Select label="対象モード" value={mode} onChange={setMode} disabled={running} data={[{value:'endpoint',label:'端末モード（送受信）'},{value:'inline_ingress',label:'中継モード（入力側のみ）'}]}/>{mode==='inline_ingress'&&<Select label="もう一方のブリッジポート（任意）" clearable value={secondary} onChange={setSecondary} disabled={running} data={samples.filter(s=>s.interface.id!==target).map(s=>({value:s.interface.id,label:s.interface.name}))}/>}<NumberInput label="取得時間（秒）" value={seconds} onChange={setSeconds} min={1} max={300} disabled={running}/></Group><Group><Button onClick={()=>start.mutate()} disabled={!online||!target||!mode||running||(mode==='inline_ingress'&&target===secondary)||Number(seconds)<1||Number(seconds)>300} loading={start.isPending}>取得開始</Button><Button color="red" variant="outline" onClick={()=>stop.mutate()} disabled={!running} loading={stop.isPending}>取得停止</Button></Group></>}
    {flow && <><Text size="sm">状態: {flow.status} / 対象: {flow.target||'—'}{flow.secondary_target?` / ${flow.secondary_target}`:''} / 集計フロー: {flow.tracked_flows}</Text>{flow.error && <Alert color="red">{flow.error}</Alert>}<Text size="sm">取得損失: {flow.counters.capture_stats_available?flow.counters.capture_drops:'欠測'} / 対象外: {flow.counters.unsupported} / ヘッダー欠落: {flow.counters.truncated} / 集計上限: {flow.counters.capacity_drops}</Text><Text size="xs" c="dimmed">表示は上位 100 件。バイト数は観測した Ethernet フレーム長で、NIC オフロードや捕捉位置に影響されます。</Text><Table.ScrollContainer minWidth={800}><Table><Table.Thead><Table.Tr><Table.Th>NIC</Table.Th><Table.Th>方向</Table.Th><Table.Th>プロトコル</Table.Th><Table.Th>送信元</Table.Th><Table.Th>宛先</Table.Th><Table.Th>パケット</Table.Th><Table.Th>通信量</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{flow.flows.map((f,i)=><Table.Tr key={`${f.key.interface}-${f.key.source}-${f.key.source_port}-${f.key.destination}-${f.key.destination_port}-${f.key.protocol}-${f.key.direction}-${i}`}><Table.Td>{f.key.interface}</Table.Td><Table.Td>{f.key.direction}</Table.Td><Table.Td>{f.key.protocol}</Table.Td><Table.Td>{f.key.source}:{f.key.source_port}</Table.Td><Table.Td>{f.key.destination}:{f.key.destination_port}</Table.Td><Table.Td>{f.packets}</Table.Td><Table.Td>{formatBytes(f.bytes,byteUnit)}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer></>}
  </Stack></Card>;
}

export function LocalTCP(){
  const tcp=useQuery({queryKey:['tcp-status'],queryFn:tcpStatus,refetchInterval:3000,retry:false});
  return <Card withBorder><Stack><Title order={4}>ローカル TCP 接続</Title><Text size="sm">このホストの確立済み TCP 接続です。NIC 単位や Inline 通信の RTT を示すものではありません。</Text>{tcp.error && <Alert color="orange">{tcp.error.message}</Alert>}{tcp.data?.error && <Alert color="orange">{tcp.data.error}</Alert>}{tcp.data && <><Text size="sm">状態: {tcp.data.status} / 接続: {tcp.data.total}{tcp.data.truncated?'（先頭 100 件を表示）':''}</Text><Table.ScrollContainer minWidth={600}><Table><Table.Thead><Table.Tr><Table.Th>ローカル</Table.Th><Table.Th>リモート</Table.Th><Table.Th>RTT</Table.Th><Table.Th>累積再送</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{tcp.data.connections.map((c,i)=><Table.Tr key={`${c.local}-${c.remote}-${i}`}><Table.Td>{c.local}</Table.Td><Table.Td>{c.remote}</Table.Td><Table.Td>{c.rtt_ms==null?'—':`${c.rtt_ms.toFixed(2)} ms`}</Table.Td><Table.Td>{c.total_retrans??'—'}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer></>}</Stack></Card>;
}

export function SystemLoad({scrollToHost=false}:{scrollToHost?:boolean}){
  const cardRef=useRef<HTMLDivElement>(null);
  useEffect(()=>{
    if(!scrollToHost)return;
    let second=0;
    const first=requestAnimationFrame(()=>{second=requestAnimationFrame(()=>cardRef.current?.scrollIntoView({block:'start'}));});
    return ()=>{cancelAnimationFrame(first);if(second)cancelAnimationFrame(second);};
  },[scrollToHost]);
  const system=useQuery({queryKey:['system-status'],queryFn:systemStatus,refetchInterval:1000,retry:false});
  const total=system.data?.cpus.find(c=>c.name==='cpu');
  return <Card ref={cardRef} style={{scrollMarginTop:76}} withBorder><Stack><Title order={4}>ホスト負荷</Title>{system.error&&<Alert color="orange">{system.error.message}</Alert>}{system.data && <><Text size="sm">状態: {system.data.status} / CPU: {total?.utilization_pct==null?'—':`${total.utilization_pct.toFixed(1)} %`} / softirq: {total?.softirq_pct==null?'—':`${total.softirq_pct.toFixed(1)} %`}</Text><Text size="sm">メモリー利用可能: {formatBytes(system.data.memory_available_bytes,'MB')} / {formatBytes(system.data.memory_total_bytes,'MB')}</Text><Text size="xs" c="dimmed">CPU と softirq は前回観測からの割合です。初回とカウンター異常時は欠測です。</Text><Table.ScrollContainer minWidth={500}><Table><Table.Thead><Table.Tr><Table.Th>CPU</Table.Th><Table.Th>使用率</Table.Th><Table.Th>softirq</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{system.data.cpus.filter(c=>c.name!=='cpu').sort((a,b)=>a.name.localeCompare(b.name,undefined,{numeric:true})).map(c=><Table.Tr key={c.name}><Table.Td>{c.name}</Table.Td><Table.Td>{c.utilization_pct==null?'—':`${c.utilization_pct.toFixed(1)} %`}</Table.Td><Table.Td>{c.softirq_pct==null?'—':`${c.softirq_pct.toFixed(1)} %`}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer></>}</Stack></Card>;
}
