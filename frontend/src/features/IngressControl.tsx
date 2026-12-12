import { Alert, Button, Card, Code, Group, Modal, Select, Stack, Text, Title } from '@mantine/core';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import type { Sample } from '../api/client';
import { capabilities, type Profile } from '../api/control';
import { activeIngress, applyIngress, finishIngress, getIngress, IngressError, ownedIngress, planIngress, planIngressPromotion, type IngressPlan } from '../api/ingress';
import { ownedDuplex } from '../api/duplex';
import { PendingRecovery, ProfileFields, RestoreRecovery, UnavailableControl } from './BridgeControl';
import {operationAttention,type ControlAttention} from './controlAttention';

const initial:Profile={delay_ms:20,jitter_ms:0,loss_pct:0,duplicate_pct:0,corrupt_pct:0,reorder_pct:0,rate_bps:null,limit_packets:1000};
export function IngressControl({samples,user,online,onAttentionChange,hideTitle=false}:{samples:Sample[];user:{name:string;role:string};online:boolean;onAttentionChange?:(value:ControlAttention)=>void;hideTitle?:boolean}){
  const client=useQueryClient(),admin=user.role==='admin';
  const [target,setTarget]=useState<string|null>(null),[profile,setProfile]=useState<Profile>(initial);
  const [egress,setEgress]=useState<Profile>({...initial,delay_ms:0});
  const [plan,setPlan]=useState<IngressPlan|null>(null),[key,setKey]=useState(''),[tracked,setTracked]=useState<string|null>(null),[restoreOpen,setRestoreOpen]=useState(false),[now,setNow]=useState(Date.now());
  const loadedOwner=useRef<string|null>(null);
  const synchronizedUpdate=useRef<string|null>(null);
  const caps=useQuery({queryKey:['tc-capabilities',user.name],queryFn:capabilities,enabled:admin,refetchInterval:10000,retry:false});
  const active=useQuery({queryKey:['ingress-active',user.name],queryFn:activeIngress,enabled:admin&&caps.data?.tc_control_enabled===true,refetchInterval:2000,retry:false});
  const currentQuery=useQuery({queryKey:['ingress-operation',user.name,tracked],queryFn:()=>getIngress(tracked!),enabled:admin&&tracked!==null,refetchInterval:1000,retry:false});
  const owned=useQuery({queryKey:['ingress-owned',user.name,target],queryFn:()=>ownedIngress(target!),enabled:admin&&caps.data?.tc_control_enabled===true&&target!==null,refetchInterval:3000,retry:false});
  const duplexOwned=useQuery({queryKey:['duplex-owned',user.name,target],queryFn:()=>ownedDuplex(target!),enabled:admin&&caps.data?.tc_control_enabled===true&&target!==null,refetchInterval:3000,retry:false});
  useEffect(()=>{const timer=setInterval(()=>setNow(Date.now()),500);return()=>clearInterval(timer);},[]);
  useEffect(()=>{if(active.data)setTracked(active.data.id);},[active.data]);
  useEffect(()=>{if(target&&owned.data?.desired&&loadedOwner.current!==`${target}:${owned.data.id}`){setProfile({...owned.data.desired});loadedOwner.current=`${target}:${owned.data.id}`;}},[target,owned.data]);
  useEffect(()=>{const op=active.data??currentQuery.data;if(!op?.update_of||op.target!==target||!['confirmed','rolled_back'].includes(op.status)||synchronizedUpdate.current===op.id)return;const value=op.status==='confirmed'?op.desired:owned.data?.desired;if(value){setProfile({...value});synchronizedUpdate.current=op.id;}},[active.data,currentQuery.data,owned.data,target]);
  const refresh=()=>{for(const name of ['tc-capabilities','ingress-active','ingress-owned','duplex-owned','duplex-active','ingress-operation','tc-audit'])void client.invalidateQueries({queryKey:[name,user.name]});};
  const preview=useMutation({mutationFn:()=>planIngress(target!,caps.data!.revision!,profile),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const promotePreview=useMutation({mutationFn:()=>planIngressPromotion(target!,caps.data!.revision!,egress),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const apply=useMutation({mutationFn:()=>applyIngress(plan!.id,key),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['ingress-operation',user.name,v.id],v);setPlan(null);refresh();},onError:(e)=>{if(e instanceof IngressError&&e.operation)setTracked(e.operation.id);refresh();}});
  const finish=useMutation({mutationFn:({id,action}:{id:string;action:'confirm'|'rollback'|'restore'})=>finishIngress(id,action),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['ingress-operation',user.name,v.id],v);setRestoreOpen(false);refresh();},onError:(e)=>{if(e instanceof IngressError&&e.operation)setTracked(e.operation.id);refresh();}});
  const attention=admin?operationAttention(active.data??currentQuery.data):null;
  useEffect(()=>{onAttentionChange?.(attention);},[onAttentionChange,attention]);
  if(!admin||caps.isPending||caps.isError||!caps.data?.tc_control_enabled){const op=admin?(currentQuery.data??active.data):null,owner=admin?owned.data:null;return <Stack><PendingRecovery operation={op} online={online} busy={finish.isPending} onConfirm={()=>op&&finish.mutate({id:op.id,action:'confirm'})} onRollback={()=>op&&finish.mutate({id:op.id,action:'rollback'})}/><RestoreRecovery operation={owner} online={online} pending={op?.status==='pending'} busy={finish.isPending} opened={restoreOpen} setOpened={setRestoreOpen} onRestore={()=>owner&&finish.mutate({id:owner.id,action:'restore'})}/><UnavailableControl mode="ingress" hideTitle={hideTitle}/></Stack>;}
  const current=active.data??currentQuery.data??null,pending=current?.status==='pending';
  const remaining=(t:string)=>Math.max(0,Math.ceil((new Date(t).getTime()-now)/1000));
  const available=online&&!!target&&typeof caps.data.revision==='number'&&!caps.data.degraded&&!pending&&!duplexOwned.data&&!owned.isLoading&&!duplexOwned.isLoading&&!owned.isError&&!duplexOwned.isError;
  const errors=[preview.error,promotePreview.error,apply.error,finish.error].filter(Boolean);
  return <Card withBorder><Stack>
    {!hideTitle&&<Title order={4}>受信方向（IFB・試験機能）</Title>}
    <Alert color="orange">許可済み NIC の受信方向を制御します。実 NIC は新規設定時にゼロ設定の一時適用と復旧を自動確認します。単独送信設定とは同じ NIC または別 NIC で併用できます。中継モード とは同時に利用できません。</Alert>
    {errors.map((e,i)=><Alert color="red" key={i}>{e?.message}</Alert>)}
    {current&&<Alert color={current.status==='degraded'?'red':pending?'orange':'blue'} title={`受信操作: ${current.status}`}><Stack gap="xs"><Text size="sm">操作 ID: {current.id}</Text>{pending&&<><Text size="sm">確定期限まで約 {remaining(current.deadline)} 秒。期限切れで{current.update_of?'変更前の受信設定に戻します':'復旧します'}。</Text><Group><Button color="green" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'confirm'})}>受信設定を確定</Button><Button color="red" variant="outline" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'rollback'})}>変更を復旧</Button></Group></>}</Stack></Alert>}
    <Text size="sm" c="dimmed">フォームは入力中の値です。適用済みの状態は確定済みの受信設定欄とプレビューで確認してください。</Text><Select disabled={!online} label="対象 NIC" placeholder="NIC を選択" value={target} onChange={(v)=>{setTarget(v);setPlan(null);setProfile(initial);loadedOwner.current=null;}} data={samples.filter((s)=>s.interface.kind==='veth'||s.interface.kind==='device').map((s)=>({value:s.interface.id,label:`${s.interface.name} / ${s.interface.mac}`}))}/>
    {duplexOwned.data&&<Alert color="orange">この NIC には送受信の同時設定があります。受信設定を新しく適用するには、その設定を復旧してください。</Alert>}
    {owned.data&&<Alert color="blue">確定済みの受信設定<Code block>{JSON.stringify(owned.data.desired,null,2)}</Code><Button mt="sm" variant="outline" color="red" disabled={!online||!!pending} onClick={()=>setRestoreOpen(true)}>受信設定を復旧</Button></Alert>}
    <ProfileFields label="受信方向" value={profile} onChange={setProfile} disabled={!available}/>
    {profile.loss_pct===100&&<Alert color="red">100% の損失は対象方向の通信を遮断します。</Alert>}
    <Button disabled={!available} loading={preview.isPending} onClick={()=>preview.mutate()}>{owned.data?'受信設定の変更をプレビュー':'受信設定をプレビュー'}</Button>
    {owned.data&&!owned.data.shared_legacy&&<><ProfileFields label="追加する送信（Egress）" value={egress} onChange={setEgress} disabled={!available}/><Button variant="outline" disabled={!available} loading={promotePreview.isPending} onClick={()=>promotePreview.mutate()}>受信設定を維持して送信を追加</Button></>}
    <Modal opened={plan!==null} onClose={()=>setPlan(null)} title="受信設定の確認">{plan&&<Stack><Text size="sm">対象: {plan.target} / 受信方向</Text><Code block>{JSON.stringify(plan.desired,null,2)}</Code>{plan.promotion_desired&&<><Text fw={600}>追加する送信</Text><Code block>{JSON.stringify(plan.promotion_desired,null,2)}</Code></>}<Alert color="orange">適用と復旧ではパケットの破棄やカウンターのリセットが発生する場合があります。</Alert><Text size="sm">有効期限まで約 {remaining(plan.expires_at)} 秒。</Text><Button color="red" disabled={!online||remaining(plan.expires_at)===0} loading={apply.isPending} onClick={()=>apply.mutate()}>適用し、期限内に確認する</Button></Stack>}</Modal>
    <Modal opened={restoreOpen} onClose={()=>setRestoreOpen(false)} title="受信設定を復旧"><Stack><Text>所有する IFB と受信設定を削除し、元の状態に戻します。通信に影響する場合があります。</Text><Button color="red" loading={finish.isPending} onClick={()=>owned.data&&finish.mutate({id:owned.data.id,action:'restore'})}>復旧を実行</Button></Stack></Modal>
  </Stack></Card>;
}
