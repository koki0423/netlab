import { Alert, Button, Card, Code, Group, Modal, NumberInput, Select, SimpleGrid, Stack, Text, Title } from '@mantine/core';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import type { Sample } from '../api/client';
import { capabilities, type Profile } from '../api/control';
import { activeBridge, applyBridge, BridgeError, finishBridge, getBridge, ownedBridge, planBridge, type BridgePlan } from '../api/bridge';
import {operationAttention,type ControlAttention} from './controlAttention';

const initial:Profile={delay_ms:0,jitter_ms:0,loss_pct:0,duplicate_pct:0,corrupt_pct:0,reorder_pct:0,rate_bps:null,limit_packets:1000};
export function ProfileFields({label,value,onChange,disabled=false}:{label:string;value:Profile;onChange:(v:Profile)=>void;disabled?:boolean}){
  const change=(name:keyof Profile,v:string|number)=>onChange({...value,[name]:v===''?0:Number(v)});
  return <Stack gap="xs"><Text fw={600}>{label}</Text><SimpleGrid cols={{base:1,sm:2,md:3}}>
    <NumberInput disabled={disabled} label="遅延 (ms)" min={0} decimalScale={3} value={value.delay_ms} onChange={(v)=>change('delay_ms',v)}/>
    <NumberInput disabled={disabled} label="ジッター (ms)" min={0} decimalScale={3} value={value.jitter_ms} onChange={(v)=>change('jitter_ms',v)}/>
    <NumberInput disabled={disabled} label="損失 (%)" min={0} max={100} decimalScale={6} value={value.loss_pct} onChange={(v)=>change('loss_pct',v)}/>
    <NumberInput disabled={disabled} label="重複 (%)" min={0} max={100} decimalScale={6} value={value.duplicate_pct} onChange={(v)=>change('duplicate_pct',v)}/>
    <NumberInput disabled={disabled} label="破損 (%)" min={0} max={100} decimalScale={6} value={value.corrupt_pct} onChange={(v)=>change('corrupt_pct',v)}/>
    <NumberInput disabled={disabled} label="順序変更 (%)" min={0} max={100} decimalScale={6} value={value.reorder_pct} onChange={(v)=>change('reorder_pct',v)}/>
    <NumberInput disabled={disabled} label="帯域 (bit/s)" description="空欄は無制限。指定値は 8 の倍数。" min={8} max={Number.MAX_SAFE_INTEGER} decimalScale={0} value={value.rate_bps??''} onChange={(v)=>onChange({...value,rate_bps:v===''?null:Number(v)})}/>
    <NumberInput disabled={disabled} label="キュー上限 (packets)" min={1} decimalScale={0} value={value.limit_packets} onChange={(v)=>change('limit_packets',v)}/>
  </SimpleGrid></Stack>;
}

export function UnavailableControl({mode,hideTitle=false}:{mode:'egress'|'ingress'|'duplex'|'bridge';hideTitle?:boolean}){
  const title={egress:'送信方向（Egress）',ingress:'受信方向（IFB・試験機能）',duplex:'送受信の同時設定（試験機能）',bridge:'中継モード（試験機能）'}[mode];
  const labels=mode==='duplex'?['受信（Ingress）','送信（Egress）']:mode==='bridge'?['A → B（ポート B の送信）','B → A（ポート A の送信）']:[mode==='ingress'?'受信方向':'送信方向'];
  return <Card withBorder><Stack>{!hideTitle&&<Title order={4}>{title}</Title>}<Text size="sm" c="dimmed">表示中の値は入力例です。現在の適用値ではありません。</Text>{mode==='bridge'?<SimpleGrid cols={{base:1,sm:2}}><Select label="ポート A" placeholder="NIC を選択" disabled data={[]}/><Select label="ポート B" placeholder="別の NIC を選択" disabled data={[]}/></SimpleGrid>:<Select label="対象 NIC" placeholder="NIC を選択" disabled data={[]}/>} {labels.map(label=><ProfileFields key={label} label={label} value={initial} onChange={()=>{}} disabled/>)}<Button disabled>設定をプレビュー</Button></Stack></Card>;
}

export function PendingRecovery({operation,online,busy,onConfirm,onRollback}:{operation:{id:string;status:string;deadline:string}|null|undefined;online:boolean;busy:boolean;onConfirm:()=>void;onRollback:()=>void}){
  if(operation?.status!=='pending')return null;
  return <Alert color="orange" title="確認待ちの操作"><Stack gap="xs"><Text size="sm">操作 ID: {operation.id} / 確定期限: {new Date(operation.deadline).toLocaleString('ja-JP')}。期限切れで復旧を試みます。</Text><Group><Button color="green" disabled={!online} loading={busy} onClick={onConfirm}>設定を確定</Button><Button color="red" variant="outline" disabled={!online} loading={busy} onClick={onRollback}>変更を復旧</Button></Group></Stack></Alert>;
}

export function RestoreRecovery({operation,online,pending,busy,opened,setOpened,onRestore}:{operation:{id:string}|null|undefined;online:boolean;pending:boolean;busy:boolean;opened:boolean;setOpened:(value:boolean)=>void;onRestore:()=>void}){
  if(!operation)return null;
  return <Alert color="blue">確定済みの設定があります。<Button ml="sm" variant="outline" color="red" disabled={!online||pending} onClick={()=>setOpened(true)}>所有する設定を復旧</Button><Modal opened={opened} onClose={()=>setOpened(false)} title="所有する設定を復旧"><Stack><Text>所有する設定を削除して元の状態に戻します。通信に影響する場合があります。</Text><Button color="red" disabled={!online||pending} loading={busy} onClick={onRestore}>復旧を実行</Button></Stack></Modal></Alert>;
}

export function BridgeControl({samples,user,online,onAttentionChange,hideTitle=false}:{samples:Sample[];user:{name:string;role:string};online:boolean;onAttentionChange?:(value:ControlAttention)=>void;hideTitle?:boolean}){
  const client=useQueryClient(),admin=user.role==='admin';
  const [first,setFirst]=useState<string|null>(null),[second,setSecond]=useState<string|null>(null);
  const [forward,setForward]=useState<Profile>(initial),[reverse,setReverse]=useState<Profile>(initial);
  const [plan,setPlan]=useState<BridgePlan|null>(null),[key,setKey]=useState(''),[tracked,setTracked]=useState<string|null>(null),[restoreOpen,setRestoreOpen]=useState(false),[now,setNow]=useState(Date.now());
  const loadedOwner=useRef<string|null>(null);
  const synchronizedUpdate=useRef<string|null>(null);
  const caps=useQuery({queryKey:['tc-capabilities',user.name],queryFn:capabilities,enabled:admin,refetchInterval:10000,retry:false});
  const active=useQuery({queryKey:['bridge-active',user.name],queryFn:activeBridge,enabled:admin&&caps.data?.tc_control_enabled===true,refetchInterval:2000,retry:false});
  const currentQuery=useQuery({queryKey:['bridge-operation',user.name,tracked],queryFn:()=>getBridge(tracked!),enabled:admin&&tracked!==null,refetchInterval:1000,retry:false});
  const owned=useQuery({queryKey:['bridge-owned',user.name,first],queryFn:()=>ownedBridge(first!),enabled:admin&&caps.data?.tc_control_enabled===true&&first!==null,refetchInterval:3000,retry:false});
  useEffect(()=>{const timer=setInterval(()=>setNow(Date.now()),500);return()=>clearInterval(timer);},[]);
  useEffect(()=>{if(active.data)setTracked(active.data.id);},[active.data]);
  useEffect(()=>{if(first&&second&&owned.data?.target===first&&owned.data.secondary_target===second&&owned.data.desired&&owned.data.secondary_desired&&loadedOwner.current!==`${first}:${second}:${owned.data.id}`){setForward({...owned.data.desired});setReverse({...owned.data.secondary_desired});loadedOwner.current=`${first}:${second}:${owned.data.id}`;}},[first,second,owned.data]);
  useEffect(()=>{const op=active.data??currentQuery.data;if(!op?.update_of||op.target!==first||op.secondary_target!==second||!['confirmed','rolled_back'].includes(op.status)||synchronizedUpdate.current===op.id)return;const value=op.status==='confirmed'?op:owned.data;if(value?.desired&&value.secondary_desired){setForward({...value.desired});setReverse({...value.secondary_desired});synchronizedUpdate.current=op.id;}},[active.data,currentQuery.data,owned.data,first,second]);
  const refresh=()=>{for(const name of ['tc-capabilities','bridge-active','bridge-owned','bridge-operation','ingress-active','ingress-owned','tc-audit'])void client.invalidateQueries({queryKey:[name,user.name]});};
  const preview=useMutation({mutationFn:()=>planBridge(first!,second!,caps.data!.revision!,forward,reverse),onSuccess:(v)=>{setPlan(v);setKey(crypto.randomUUID());refresh();}});
  const apply=useMutation({mutationFn:()=>applyBridge(plan!.id,key),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['bridge-operation',user.name,v.id],v);setPlan(null);refresh();},onError:(e)=>{if(e instanceof BridgeError&&e.operation)setTracked(e.operation.id);refresh();}});
  const finish=useMutation({mutationFn:({id,action}:{id:string;action:'confirm'|'rollback'|'restore'})=>finishBridge(id,action),onSuccess:(v)=>{setTracked(v.id);client.setQueryData(['bridge-operation',user.name,v.id],v);setRestoreOpen(false);refresh();},onError:(e)=>{if(e instanceof BridgeError&&e.operation)setTracked(e.operation.id);refresh();}});
  const attention=admin?operationAttention(active.data??currentQuery.data):null;
  useEffect(()=>{onAttentionChange?.(attention);},[onAttentionChange,attention]);
  if(!admin||caps.isPending||caps.isError||!caps.data?.tc_control_enabled){const op=admin?(currentQuery.data??active.data):null,owner=admin?owned.data:null;return <Stack><PendingRecovery operation={op} online={online} busy={finish.isPending} onConfirm={()=>op&&finish.mutate({id:op.id,action:'confirm'})} onRollback={()=>op&&finish.mutate({id:op.id,action:'rollback'})}/><RestoreRecovery operation={owner} online={online} pending={op?.status==='pending'} busy={finish.isPending} opened={restoreOpen} setOpened={setRestoreOpen} onRestore={()=>owner&&finish.mutate({id:owner.id,action:'restore'})}/><UnavailableControl mode="bridge" hideTitle={hideTitle}/></Stack>;}
  const current=active.data??currentQuery.data??null,pending=current?.status==='pending';
  const remaining=(t:string)=>Math.max(0,Math.ceil((new Date(t).getTime()-now)/1000));
  const available=online&&!!first&&!!second&&first!==second&&typeof caps.data.revision==='number'&&!caps.data.degraded&&!pending&&!owned.isLoading&&!owned.isError&&(!owned.data||(owned.data.target===first&&owned.data.secondary_target===second));
  const ports=samples.filter((s)=>s.interface.kind==='veth'||s.interface.kind==='device').map((s)=>({value:s.interface.id,label:`${s.interface.name} / ${s.interface.mac}`}));
  const errors=[preview.error,apply.error,finish.error].filter(Boolean);
  return <Card withBorder><Stack>
    {!hideTitle&&<Title order={4}>中継モード（試験機能）</Title>}
    <Alert color="orange">許可済みポート 2 本と、別の管理接続が必要です。ポートの IP・通常の経路・既存 master・管理外のマルチキャスト登録をなくし、送信キュー長を 1000 にしてください。STP は無効です。実 NIC は新規設定時に一時適用と復旧を自動確認します。既存の送受信設定とは同時に利用できません。確定後は一度に片方向を変更できます。</Alert>
    {errors.map((e,i)=><Alert color="red" key={i}>{e?.message}</Alert>)}
    {current&&<Alert color={current.status==='degraded'?'red':pending?'orange':'blue'} title={`ブリッジ操作: ${current.status}`}><Stack gap="xs"><Text size="sm">操作 ID: {current.id}</Text>{pending&&<><Text size="sm">確定期限まで約 {remaining(current.deadline)} 秒。期限切れで{current.update_of?'変更前の設定に戻します':'復旧します'}。</Text><Group><Button color="green" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'confirm'})}>ブリッジを確定</Button><Button color="red" variant="outline" loading={finish.isPending} onClick={()=>finish.mutate({id:current.id,action:'rollback'})}>変更を復旧</Button></Group></>}</Stack></Alert>}
    <Text size="sm" c="dimmed">フォームは入力中の値です。適用済みの状態は以下の確定済みブリッジ欄とプレビューで確認してください。</Text><SimpleGrid cols={{base:1,sm:2}}><Select disabled={!online} label="ポート A" placeholder="NIC を選択" value={first} onChange={(v)=>{setFirst(v);setPlan(null);setForward(initial);setReverse(initial);loadedOwner.current=null;}} data={ports}/><Select disabled={!online} label="ポート B" placeholder="別の NIC を選択" value={second} onChange={(v)=>{setSecond(v);setPlan(null);setForward(initial);setReverse(initial);loadedOwner.current=null;}} data={ports}/></SimpleGrid>
    {owned.data&&<Alert color="blue">確定済みブリッジ: {owned.data.target} ↔ {owned.data.secondary_target}<Code block>{JSON.stringify({A_to_B:owned.data.desired,B_to_A:owned.data.secondary_desired},null,2)}</Code><Button mt="sm" variant="outline" color="red" disabled={!online||!!pending} onClick={()=>setRestoreOpen(true)}>ブリッジを復旧</Button></Alert>}
    <ProfileFields label="A → B（ポート B の送信）" value={forward} onChange={setForward} disabled={!available}/><ProfileFields label="B → A（ポート A の送信）" value={reverse} onChange={setReverse} disabled={!available}/>
    {(forward.loss_pct===100||reverse.loss_pct===100)&&<Alert color="red">100% の損失は指定方向の通信を遮断します。</Alert>}
    <Button disabled={!available} loading={preview.isPending} onClick={()=>preview.mutate()}>{owned.data?'片方向の変更をプレビュー':'ブリッジ設定をプレビュー'}</Button>
    <Modal opened={plan!==null} onClose={()=>setPlan(null)} title="ブリッジ設定の確認">{plan&&<Stack><Text size="sm">A: {plan.target}<br/>B: {plan.secondary_target}</Text><Text fw={600}>A → B</Text><Code block>{JSON.stringify(plan.desired,null,2)}</Code><Text fw={600}>B → A</Text><Code block>{JSON.stringify(plan.secondary_desired,null,2)}</Code><Alert color="orange">適用・復旧時に通信が一時的に途切れる場合があります。ループのない試験ネットワークで使用してください。</Alert><Text size="sm">有効期限まで約 {remaining(plan.expires_at)} 秒。</Text><Button color="red" disabled={!online||remaining(plan.expires_at)===0} loading={apply.isPending} onClick={()=>apply.mutate()}>適用し、期限内に確認する</Button></Stack>}</Modal>
    <Modal opened={restoreOpen} onClose={()=>setRestoreOpen(false)} title="ブリッジを復旧"><Stack><Text>所有する netem とブリッジを削除し、ポートを元の状態に戻します。通信に影響する場合があります。</Text><Button color="red" loading={finish.isPending} onClick={()=>owned.data&&finish.mutate({id:owned.data.id,action:'restore'})}>復旧を実行</Button></Stack></Modal>
  </Stack></Card>;
}
