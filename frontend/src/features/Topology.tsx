import {Alert, Card, Code, Group, Select, Stack, Table, Text, Title} from '@mantine/core';
import {useQuery} from '@tanstack/react-query';
import {useState} from 'react';
import type {Sample, User} from '../api/client';
import {activeBridge, ownedBridge} from '../api/bridge';
import {capabilities, getTarget} from '../api/control';
import {ownedIngress} from '../api/ingress';
import {ownedDuplex} from '../api/duplex';
import {TopologyDiagram} from './TopologyDiagram';

export function Topology({samples,user,online}:{samples:Sample[];user:User;online:boolean}) {
  const [selected,setSelected]=useState<string|null>(null),[endpoint,setEndpoint]=useState<string|null>(null);
  const caps=useQuery({queryKey:['capabilities'],queryFn:capabilities,enabled:online,refetchInterval:5000,retry:false});
  const canInspect=online&&user.role==='admin'&&caps.data?.tc_control_enabled===true;
  const active=useQuery({queryKey:['topology-active'],queryFn:activeBridge,enabled:canInspect,refetchInterval:3000,retry:false});
  const owned=useQuery({queryKey:['topology-owned',selected],queryFn:()=>ownedBridge(selected!),enabled:canInspect&&!!selected,refetchInterval:3000,retry:false});
  const endpointState=useQuery({queryKey:['topology-endpoint',endpoint],queryFn:async()=>{
    const [egress,ingress,duplex]=await Promise.all([getTarget(endpoint!),ownedIngress(endpoint!),ownedDuplex(endpoint!)]);
    return {egress,ingress,duplex};
  },enabled:canInspect&&!!endpoint,refetchInterval:3000,retry:false});
  const operation=canInspect?(owned.data??(!selected||active.data?.target===selected||active.data?.secondary_target===selected?active.data:null)):null;
  const name=(id:string)=>samples.find(s=>s.interface.id===id)?.interface.name??id;
  const byIndex=new Map(samples.map(s=>[s.interface.ifindex,s.interface]));
  return <Stack>
    <TopologyDiagram samples={samples} user={user} online={online} bridge={canInspect?active.data:null}/>
    <Card withBorder><Stack><Title order={4}>観測されたインターフェース構成</Title>
      <Text size="sm">親インターフェースの関係を表示します。外部のネットワーク接続は自動判定できません。</Text>
      {!online&&<Alert color="orange">Agent に接続できないため、構成を確認できません。</Alert>}
      {online&&samples.length===0&&<Text c="dimmed">インターフェースがありません。</Text>}
      <Table.ScrollContainer minWidth={600}><Table><Table.Thead><Table.Tr><Table.Th>インターフェース</Table.Th><Table.Th>種類</Table.Th><Table.Th>状態</Table.Th><Table.Th>所属先</Table.Th><Table.Th>保護理由</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{samples.map(({interface:nic})=><Table.Tr key={nic.id}><Table.Td>{nic.name}</Table.Td><Table.Td>{nic.kind}</Table.Td><Table.Td>{nic.state}</Table.Td><Table.Td>{nic.master_ifindex==null?'—':byIndex.get(nic.master_ifindex)?.name??`ifindex ${nic.master_ifindex}`}</Table.Td><Table.Td>{nic.protected_reasons.join(', ')||'—'}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer>
    </Stack></Card>
    <Card withBorder><Stack><Title order={4}>端末モードの候補</Title>
      <Text size="sm">所属先のない device／veth の観測結果です。制御可能な対象や通信品質制御の設定有無を示すものではありません。</Text>
      {online&&samples.filter(s=>(s.interface.kind==='device'||s.interface.kind==='veth')&&s.interface.master_ifindex==null).map(({interface:nic})=><Text key={nic.id}>{nic.name} — {nic.state} / {nic.protected_reasons.length?nic.protected_reasons.join(', '):'保護理由なし'}</Text>)}
      {online&&!samples.some(s=>(s.interface.kind==='device'||s.interface.kind==='veth')&&s.interface.master_ifindex==null)&&<Text c="dimmed">候補はありません。</Text>}
      {!online&&<Text c="dimmed">Agent の状態を確認できません。</Text>}
      {canInspect&&<Select label="制御状態を確認する NIC" clearable value={endpoint} onChange={setEndpoint} data={samples.filter(s=>(s.interface.kind==='device'||s.interface.kind==='veth')&&s.interface.master_ifindex==null).map(s=>({value:s.interface.id,label:s.interface.name}))}/>}
      {endpointState.error&&<Alert color="orange">選択した NIC の制御状態を確認できません。許可設定と保護状態を確認してください。</Alert>}
      {endpointState.data&&<><Text size="sm">送信: {endpointState.data.egress.pending?'確認待ち':endpointState.data.egress.desired?'設定あり':'設定なし'} / 受信: {endpointState.data.ingress?.status??'設定なし'} / 送受信同時: {endpointState.data.duplex?.status??'設定なし'}</Text>{endpointState.data.egress.degraded&&<Alert color="red">復旧または状態の確認が必要です。</Alert>}{endpointState.data.ingress?.desired&&<><Text size="sm">受信方向</Text><Code block>{JSON.stringify(endpointState.data.ingress.desired,null,2)}</Code></>}{endpointState.data.egress.desired&&<><Text size="sm">送信方向</Text><Code block>{JSON.stringify(endpointState.data.egress.desired,null,2)}</Code></>}{endpointState.data.duplex&&<><Text size="sm">送受信同時設定</Text><Code block>{JSON.stringify({ingress:endpointState.data.duplex.desired,egress:endpointState.data.duplex.secondary_desired,disabled_direction:endpointState.data.duplex.disabled_direction},null,2)}</Code></>}</>}
    </Stack></Card>
    <Card withBorder><Stack><Title order={4}>NetLab の 中継モード</Title>
      <Text size="sm">対象ポートを選択すると NetLab が所有するブリッジの状態を表示します。</Text>
      {user.role!=='admin'&&<Text c="dimmed">詳細の確認には管理者権限が必要です。</Text>}
      {user.role==='admin'&&!canInspect&&<Text c="dimmed">制御の準備ができると所有状態を確認できます。</Text>}
      {canInspect&&<Select label="対象ポート" clearable value={selected} onChange={setSelected} data={samples.map(s=>({value:s.interface.id,label:s.interface.name}))}/>}
      {(active.error||owned.error)&&<Alert color="orange">ブリッジの所有状態を取得できません。</Alert>}
      {canInspect&&selected&&!owned.isLoading&&!owned.error&&!operation&&<Text c="dimmed">選択したポートに NetLab 所有のブリッジはありません。</Text>}
      {operation&&<><Group><Text>状態: {operation.status}</Text><Text>A: {name(operation.target)}</Text><Text>B: {name(operation.secondary_target)}</Text></Group><Text>A → B</Text><Code block>{JSON.stringify(operation.desired??null,null,2)}</Code><Text>B → A</Text><Code block>{JSON.stringify(operation.secondary_desired??null,null,2)}</Code></>}
    </Stack></Card>
  </Stack>;
}
