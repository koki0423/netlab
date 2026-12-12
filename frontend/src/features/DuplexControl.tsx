import { Alert, Button, Card, Code, Group, Modal, Select, Stack, Text, Title } from '@mantine/core';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import type { Sample } from '../api/client';
import { capabilities, type Profile } from '../api/control';
import { activeDuplex, applyDuplex, DuplexError, finishDuplex, getDuplex, ownedDuplex, planDuplex, planDuplexDisable, planDuplexEnable, type DuplexPlan } from '../api/duplex';
import { ownedIngress } from '../api/ingress';
import { PendingRecovery, ProfileFields, RestoreRecovery, UnavailableControl } from './BridgeControl';
import {operationAttention,type ControlAttention} from './controlAttention';

const initial:Profile={delay_ms:0,jitter_ms:0,loss_pct:0,duplicate_pct:0,corrupt_pct:0,reorder_pct:0,rate_bps:null,limit_packets:1000};
export function DuplexControl({samples,user,online,onAttentionChange,hideTitle=false}:{samples:Sample[];user:{name:string;role:string};online:boolean;onAttentionChange?:(value:ControlAttention)=>void;hideTitle?:boolean}){
  const client=useQueryClient(),admin=user.role==='admin';
  const [target,setTarget]=useState<string|null>(null),[ingress,setIngress]=useState<Profile>(initial),[egress,setEgress]=useState<Profile>(initial);
  const [plan,setPlan]=useState<DuplexPlan|null>(null),[key,setKey]=useState(''),[tracked,setTracked]=useState<string|null>(null),[restoreOpen,setRestoreOpen]=useState(false),[now,setNow]=useState(Date.now());
  const loadedOwner=useRef<string|null>(null);
  const synchronizedUpdate=useRef<string|null>(null);
  const caps=useQuery({queryKey:['tc-capabilities',user.name],queryFn:capabilities,enabled:admin,refetchInterval:10000,retry:false});
  const active=useQuery({queryKey:['duplex-active',user.name],queryFn:activeDuplex,enabled:admin&&caps.data?.tc_control_enabled===true,refetchInterval:2000,retry:false});
  const currentQuery=useQuery({queryKey:['duplex-operation',user.name,tracked],queryFn:()=>getDuplex(tracked!),enabled:admin&&tracked!==null,refetchInterval:1000,retry:false});
  const owned=useQuery({queryKey:['duplex-owned',user.name,target],queryFn:()=>ownedDuplex(target!),enabled:admin&&caps.data?.tc_control_enabled===true&&target!==null,refetchInterval:3000,retry:false});
  const ingressOwned=useQuery({queryKey:['ingress-owned',user.name,target],queryFn:()=>ownedIngress(target!),enabled:admin&&caps.data?.tc_control_enabled===true&&target!==null,refetchInterval:3000,retry:false});
  useEffect(()=>{const timer=setInterval(()=>setNow(Date.now()),500);return()=>clearInterval(timer);},[]);
  useEffect(()=>{if(active.data)setTracked(active.data.id);},[active.data]);
  useEffect(()=>{if(target&&owned.data?.desired&&owned.data.secondary_desired&&loadedOwner.current!==`${target}:${owned.data.id}`){setIngress({...owned.data.desired});setEgress({...owned.data.secondary_desired});loadedOwner.current=`${target}:${owned.data.id}`;}},[target,owned.data]);
  useEffect(()=>{const op=active.data??currentQuery.data;if(!op?.update_of||op.target!==target||!['confirmed','rolled_back'].includes(op.status)||synchronizedUpdate.current===op.id)return;const value=op.status==='confirmed'?op:owned.data;if(value?.desired&&value.secondary_desired){setIngress({...value.desired});setEgress({...value.secondary_desired});synchronizedUpdate.current=op.id;}},[active.data,currentQuery.data,owned.data,target]);
  const refresh=()=>{for(const name of ['tc-capabilities','duplex-active','duplex-owned','duplex-operation','ingress-active','ingress-owned','bridge-active','bridge-owned','tc-audit'])void client.invalidateQueries({queryKey:[name,user.name]});};
  const preview=useMutation({mutationFn:()=>planDuplex(target!,caps.data!.revision!,ingress,egress),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const disablePreview=useMutation({mutationFn:(direction:'ingress'|'egress')=>planDuplexDisable(target!,caps.data!.revision!,direction),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const enablePreview=useMutation({mutationFn:(direction:'ingress'|'egress')=>planDuplexEnable(target!,caps.data!.revision!,direction),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const apply=useMutation({mutationFn:()=>applyDuplex(plan!.id,key),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['duplex-operation',user.name,v.id],v);setPlan(null);refresh();},onError:(e)=>{if(e instanceof DuplexError&&e.operation)setTracked(e.operation.id);refresh();}});
  const finish=useMutation({mutationFn:({id,action}:{id:string;action:'confirm'|'rollback'|'restore'})=>finishDuplex(id,action),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['duplex-operation',user.name,v.id],v);setRestoreOpen(false);refresh();},onError:(e)=>{if(e instanceof DuplexError&&e.operation)setTracked(e.operation.id);refresh();}});
  const attention=admin?operationAttention(active.data??currentQuery.data):null;
  useEffect(()=>{onAttentionChange?.(attention);},[onAttentionChange,attention]);
  if(!admin||caps.isPending||caps.isError||!caps.data?.tc_control_enabled){const op=admin?(currentQuery.data??active.data):null,owner=admin?owned.data:null;return <Stack><PendingRecovery operation={op} online={online} busy={finish.isPending} onConfirm={()=>op&&finish.mutate({id:op.id,action:'confirm'})} onRollback={()=>op&&finish.mutate({id:op.id,action:'rollback'})}/><RestoreRecovery operation={owner} online={online} pending={op?.status==='pending'} busy={finish.isPending} opened={restoreOpen} setOpened={setRestoreOpen} onRestore={()=>owner&&finish.mutate({id:owner.id,action:'restore'})}/><UnavailableControl mode="duplex" hideTitle={hideTitle}/></Stack>;}
  const current=active.data??currentQuery.data??null,pending=current?.status==='pending';
  const remaining=(t:string)=>Math.max(0,Math.ceil((new Date(t).getTime()-now)/1000));
  const available=online&&!!target&&typeof caps.data.revision==='number'&&!caps.data.degraded&&!pending&&!ingressOwned.data&&!owned.isLoading&&!ingressOwned.isLoading&&!owned.isError&&!ingressOwned.isError;
  const errors=[preview.error,disablePreview.error,enablePreview.error,apply.error,finish.error].filter(Boolean);
  return <Card withBorder><Stack>
    {!hideTitle&&<Title order={4}>送受信の同時設定（試験機能）</Title>}
    <Alert color="orange">許可済み NIC と別の管理接続が必要です。送信キュー長は 1000、ルート qdisc は暗黙の noqueue または対応する標準 fq_codel、ingress qdisc・filter は未設定にしてください。別 NIC の単独送信・受信設定・送受信同時設定と併用できます。確定後は一度に片方向の設定を変更または解除できます。</Alert>
    {errors.map((e,i)=><Alert color="red" key={i}>{e?.message}</Alert>)}
    {current&&<Alert color={current.status==='degraded'?'red':pending?'orange':'blue'} title={`送受信操作: ${current.status}`}><Stack gap="xs"><Text size="sm">操作 ID: {current.id}</Text>{pending&&<><Text size="sm">確定期限まで約 {remaining(current.deadline)} 秒。期限切れで{current.update_of?'変更前の設定に戻します':'両方向を復旧します'}。</Text><Group><Button color="green" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'confirm'})}>送受信設定を確定</Button><Button color="red" variant="outline" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'rollback'})}>変更を復旧</Button></Group></>}</Stack></Alert>}
    <Text size="sm" c="dimmed">フォームは入力中の値です。適用済みの状態は確定済み設定欄とプレビューで確認してください。</Text><Select disabled={!online} label="対象 NIC" placeholder="NIC を選択" value={target} onChange={(v)=>{setTarget(v);setPlan(null);setIngress(initial);setEgress(initial);loadedOwner.current=null;}} data={samples.filter((s)=>s.interface.kind==='veth'||s.interface.kind==='device').map((s)=>({value:s.interface.id,label:`${s.interface.name} / ${s.interface.mac}`}))}/>
    {ingressOwned.data&&<Alert color="orange">この NIC には受信設定があります。送受信の同時設定を適用するには、その設定を復旧してください。</Alert>}
    {owned.data&&<Alert color="blue">確定済みの送受信設定{owned.data.disabled_direction&&<Text size="sm">{owned.data.disabled_direction==='ingress'?'受信':'送信'}は解除済みです。残る方向の設定は変更できます。</Text>}<Code block>{JSON.stringify({ingress:owned.data.desired,egress:owned.data.secondary_desired},null,2)}</Code><Group mt="sm">{!owned.data.disabled_direction?<><Button variant="outline" disabled={!available} loading={disablePreview.isPending} onClick={()=>disablePreview.mutate('ingress')}>受信だけ解除</Button><Button variant="outline" disabled={!available} loading={disablePreview.isPending} onClick={()=>disablePreview.mutate('egress')}>送信だけ解除</Button></>:<Button variant="outline" disabled={!available} loading={enablePreview.isPending} onClick={()=>owned.data?.disabled_direction&&enablePreview.mutate(owned.data.disabled_direction)}>解除した方向を再有効化</Button>}<Button variant="outline" color="red" disabled={!online||!!pending} onClick={()=>setRestoreOpen(true)}>送受信設定を復旧</Button></Group></Alert>}
    <ProfileFields label={owned.data?.disabled_direction==='ingress'?'受信（Ingress・解除中）':'受信（Ingress）'} value={ingress} onChange={setIngress} disabled={!available||owned.data?.disabled_direction==='ingress'}/> <ProfileFields label={owned.data?.disabled_direction==='egress'?'送信（Egress・解除中）':'送信（Egress）'} value={egress} onChange={setEgress} disabled={!available||owned.data?.disabled_direction==='egress'}/>
    {(ingress.loss_pct===100||egress.loss_pct===100)&&<Alert color="red">100% の損失は指定方向の通信を遮断します。</Alert>}
    <Button disabled={!available} loading={preview.isPending} onClick={()=>preview.mutate()}>{owned.data?'片方向の変更をプレビュー':'送受信設定をプレビュー'}</Button>
    <Modal opened={plan!==null} onClose={()=>setPlan(null)} title="送受信設定の確認">{plan&&<Stack><Text size="sm">対象: {plan.target}</Text>{plan.enable_direction&&<Alert color="orange">{plan.enable_direction==='ingress'?'受信':'送信'}を解除前の値で再有効化します。反対方向の設定は維持されます。</Alert>}{plan.disabled_direction&&!owned.data?.disabled_direction&&<Alert color="orange">{plan.disabled_direction==='ingress'?'受信':'送信'}の制御を解除し、反対方向の制御を維持します。受信解除の場合、復旧のため IFB は全体の復旧まで保持します。</Alert>}<Text fw={600}>受信</Text><Code block>{JSON.stringify(plan.desired,null,2)}</Code><Text fw={600}>送信</Text><Code block>{JSON.stringify(plan.secondary_desired,null,2)}</Code><Alert color="orange">適用・復旧時にパケット破棄や通信断が発生する場合があります。</Alert><Text size="sm">有効期限まで約 {remaining(plan.expires_at)} 秒。</Text><Button color="red" disabled={!online||remaining(plan.expires_at)===0} loading={apply.isPending} onClick={()=>apply.mutate()}>適用し、期限内に確認する</Button></Stack>}</Modal>
    <Modal opened={restoreOpen} onClose={()=>setRestoreOpen(false)} title="送受信設定を復旧"><Stack><Text>所有する IFB と送受信設定を削除し、元の状態に戻します。通信に影響する場合があります。</Text><Button color="red" loading={finish.isPending} onClick={()=>owned.data&&finish.mutate({id:owned.data.id,action:'restore'})}>復旧を実行</Button></Stack></Modal>
  </Stack></Card>;
}
