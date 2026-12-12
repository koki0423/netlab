import {Accordion,Alert,Badge,Button,Group,Stack,Text} from '@mantine/core';
import {useQuery} from '@tanstack/react-query';
import {useMemo,useState} from 'react';
import type {Sample,User} from '../api/client';
import {capabilities} from '../api/control';
import {BridgeControl} from './BridgeControl';
import {DuplexControl} from './DuplexControl';
import {TrafficControl} from './TrafficControl';
import {IngressControl} from './IngressControl';
import type {ControlAttention} from './controlAttention';

type Section='bridge'|'duplex'|'egress'|'ingress';
const sections:{id:Section;title:string;description:string}[]=[
  {id:'bridge',title:'中継モード',description:'２つのポートの間を中継し、方向ごとに制御します。'},
  {id:'duplex',title:'送受信の同時設定',description:'１つの NIC の受信と送信を別々に制御します。'},
  {id:'egress',title:'送信方向',description:'１つの NIC の送信を制御します。'},
  {id:'ingress',title:'受信方向',description:'１つの NIC の受信を制御します。'},
];

export function ControlAttentionNotices({attention,online,onOpen}:{attention:Partial<Record<Section,ControlAttention>>;online:boolean;onOpen:(id:Section)=>void}) {
  return <>{sections.filter(({id})=>attention[id]).map(({id,title})=><Alert key={id} color={attention[id]==='degraded'?'red':'orange'} title={`${title}: ${attention[id]==='pending'?'確認待ち':'復旧が必要'}`}><Group justify="space-between"><Text size="sm">{online?'操作の状態を確認してください。':'前回取得した操作状態です。Agent への接続を確認してください。'}</Text><Button variant="outline" size="xs" onClick={()=>onOpen(id)}>設定を開く</Button></Group></Alert>)}</>;
}

export function ControlSections({samples,user,online}:{samples:Sample[];user:User;online:boolean}) {
  const [opened,setOpened]=useState<string[]>(['bridge']);
  const [attention,setAttention]=useState<Partial<Record<Section,ControlAttention>>>({});
  const callbacks=useMemo(()=>Object.fromEntries(sections.map(({id})=>[id,(value:ControlAttention)=>setAttention(previous=>previous[id]===value?previous:{...previous,[id]:value})])) as Record<Section,(value:ControlAttention)=>void>,[]);
  const caps=useQuery({queryKey:['tc-capabilities',user.name],queryFn:capabilities,enabled:user.role==='admin',refetchInterval:10000,retry:false});
  const openSection=(id:Section)=>setOpened(previous=>previous.includes(id)?previous:[...previous,id]);
  const components:Record<Section,React.ReactNode>={
    bridge:<BridgeControl samples={samples} user={user} online={online} onAttentionChange={callbacks.bridge} hideTitle/>,
    duplex:<DuplexControl samples={samples} user={user} online={online} onAttentionChange={callbacks.duplex} hideTitle/>,
    egress:<TrafficControl samples={samples} user={user} online={online} onAttentionChange={callbacks.egress} hideTitle/>,
    ingress:<IngressControl samples={samples} user={user} online={online} onAttentionChange={callbacks.ingress} hideTitle/>,
  };
  return <Stack>
    <Text size="sm" c="dimmed">必要な設定だけ開いて使用します。すべての設定を入力する必要はありません。</Text>
    {user.role!=='admin'?<Alert color="blue">通信品質の変更には管理者権限が必要です。</Alert>:caps.isError?<Alert color="red">Agent の制御状態を取得できません。</Alert>:caps.data?.tc_control_enabled===false?<Alert color="orange">{caps.data.reason==='configuration_required'?'通信品質制御は準備待ちです。管理 NIC の分離、対象 NIC の許可、復旧 journal の設定を確認してください。':caps.data.reason==='capability_required'?'通信品質制御は準備待ちです。Agent の CAP_NET_ADMIN 権限を確認してください。':'通信品質制御は無効、または利用できません。設定と Agent の状態を確認してください。'}</Alert>:null}
    {caps.data?.degraded&&<Alert color="red">復旧が必要なため、新しい変更を停止しています。管理者が運用手順を確認してください。</Alert>}
    <ControlAttentionNotices attention={attention} online={online} onOpen={openSection}/>
    <Accordion multiple value={opened} onChange={setOpened} variant="separated" radius="md" keepMounted keepMountedMode="display-none">
      {sections.map(({id,title,description})=><Accordion.Item key={id} value={id} data-section={id}>
        <Accordion.Control><Group justify="space-between" wrap="nowrap"><span><Text component="span" fw={600}>{title}</Text><Text component="span" display="block" size="xs" c="dimmed">{description}</Text></span>{attention[id]&&<Badge color={attention[id]==='pending'?'orange':'red'}>{attention[id]==='pending'?'確認待ち':'復旧が必要'}</Badge>}</Group></Accordion.Control>
        <Accordion.Panel>{components[id]}</Accordion.Panel>
      </Accordion.Item>)}
    </Accordion>
  </Stack>;
}
