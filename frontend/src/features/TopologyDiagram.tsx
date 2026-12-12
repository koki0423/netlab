import {Alert, Badge, Button, Card, Group, Modal, Select, Stack, Text, Textarea, TextInput, Title} from '@mantine/core';
import {useMutation, useQuery, useQueryClient} from '@tanstack/react-query';
import {useState} from 'react';
import type {Sample, User} from '../api/client';
import {createTopologyPeer, deleteTopologyPeer, listTopologyPeers, updateTopologyPeer, type PeerInput, type TopologyPeer} from '../api/topology';
import type {BridgeOperation} from '../api/bridge';
import {topologyModel} from './topologyModel';
import './topology.css';

const blank:PeerInput={interface_id:'',name:'',address:'',note:''};
export function TopologyDiagram({samples,user,online,bridge}:{samples:Sample[];user:User;online:boolean;bridge:BridgeOperation|null|undefined}) {
  const client=useQueryClient();
  const peers=useQuery({queryKey:['topology-peers'],queryFn:listTopologyPeers,retry:false});
  const [opened,setOpened]=useState(false),[editing,setEditing]=useState<TopologyPeer|null>(null),[form,setForm]=useState<PeerInput>(blank);
  const refresh=()=>client.invalidateQueries({queryKey:['topology-peers']});
  const save=useMutation({mutationFn:()=>editing?updateTopologyPeer(editing.id,{...form,revision:editing.revision}):createTopologyPeer(form),onSuccess:()=>{setOpened(false);void refresh();}});
  const remove=useMutation({mutationFn:(peer:TopologyPeer)=>deleteTopologyPeer(peer.id,peer.revision),onSuccess:()=>{setOpened(false);void refresh();}});
  const edit=(peer:TopologyPeer|null,interfaceID='')=>{save.reset();remove.reset();setEditing(peer);setForm(peer?{interface_id:peer.interface_id,name:peer.name,address:peer.address,note:peer.note}:{...blank,interface_id:interfaceID});setOpened(true);};
  const model=topologyModel(samples,peers.data??[]);
  const options=samples.map(s=>({value:s.interface.id,label:`${s.interface.name} (${s.interface.mac||'MAC なし'})`}));
  if(form.interface_id&&!options.some(o=>o.value===form.interface_id)) options.push({value:form.interface_id,label:`未対応付け: ${form.interface_id}`});
  const peerCard=(peer:TopologyPeer)=><div className="topology-peer" key={peer.id}><Group gap="xs"><Text fw={600}>{peer.name}</Text><Badge size="xs" variant="light" color="grape">手動登録</Badge></Group><Text size="sm">{peer.address||'アドレス未登録'}</Text>{peer.note&&<Text size="xs" c="dimmed" className="topology-note">{peer.note}</Text>}{user.role==='admin'&&<Button variant="subtle" size="compact-xs" onClick={()=>edit(peer)}>編集</Button>}</div>;
  return <Card withBorder><Stack><Group justify="space-between"><div><Title order={4}>構成図</Title><Text size="sm" c="dimmed">NetLab 内の構成は観測値、対向情報は手動登録です。接続先は自動判定していません。</Text></div>{user.role==='admin'&&<Button variant="light" size="xs" onClick={()=>edit(null)} disabled={!peers.data}>対向を追加</Button>}</Group>
    {!online&&<Alert color="orange">Agent に接続できません。表示中のインターフェース情報は最新ではない場合があります。</Alert>}
    {peers.error&&<Alert color="orange">対向情報を読み込めません。実験データベースの状態を確認してください。</Alert>}
    {online&&samples.length===0&&<Text c="dimmed">観測できるインターフェースがありません。</Text>}
    {samples.length>0&&<div className="topology-scroll"><div className="topology-diagram"><div className="topology-headings"><div className="topology-host-title"><Text fw={700}>NetLab</Text><Badge size="xs" variant="light" color="blue">観測値</Badge></div><Text fw={600} size="sm">接続先（手動登録）</Text></div>
      {bridge&&<div className="topology-bridge"><Text fw={600}>NetLab 所有 中継モード — {bridge.status}</Text><Text size="sm">A → B: {samples.find(s=>s.interface.id===bridge.target)?.interface.name??'不明'} → {samples.find(s=>s.interface.id===bridge.secondary_target)?.interface.name??'不明'}　/　B → A: 逆方向</Text></div>}
      {model.ports.map(({nic,master,peers:attached})=><div className="topology-row" key={nic.id}><div className="topology-nic"><Group gap="xs"><Text fw={700}>{nic.name}</Text><Badge size="xs" color={nic.state.toLowerCase()==='up'?'teal':'gray'}>{nic.state}</Badge></Group><Text size="xs">{nic.kind} / {nic.mac||'MAC なし'}</Text><Text size="sm">{nic.addresses.length?nic.addresses.join('、'):'IP アドレスなし'}</Text>{nic.master_ifindex!=null&&<Text size="xs" c="dimmed">所属: {master?.name??`ifindex ${nic.master_ifindex}`} {master?.kind==='bridge'?'(bridge)':''}</Text>}</div><div className="topology-link" aria-hidden="true"/><div className="topology-peers">{attached.length?attached.map(peerCard):<div className="topology-peer topology-unknown"><Text size="sm">{peers.error?'対向情報を取得できません':peers.isPending?'取得中':'接続先不明'}</Text></div>}{user.role==='admin'&&peers.data&&<Button variant="subtle" size="compact-xs" onClick={()=>edit(null,nic.id)}>対向を追加</Button>}</div></div>)}
    </div></div>}
    {model.unmatched.length>0&&<><Text fw={600} size="sm">未対応付けの対向情報</Text><Text size="xs" c="dimmed">登録時の NIC が現在の観測値と一致しません。編集から再割り当てできます。</Text><Group align="stretch">{model.unmatched.map(peerCard)}</Group></>}
    <Modal opened={opened} onClose={()=>setOpened(false)} title={editing?'対向情報を編集':'対向情報を追加'}><Stack><Text size="sm" c="dimmed">登録内容はメモとして共有され、実際のネットワーク設定は変更しません。</Text><Select label="NetLab のインターフェース" required searchable data={options} value={form.interface_id||null} onChange={v=>setForm({...form,interface_id:v??''})}/><TextInput label="対向機器・ネットワーク名" required maxLength={100} value={form.name} onChange={e=>setForm({...form,name:e.currentTarget.value})}/><TextInput label="IP アドレスまたは CIDR（任意）" maxLength={128} placeholder="192.0.2.10" value={form.address} onChange={e=>setForm({...form,address:e.currentTarget.value})}/><Textarea label="メモ（任意）" maxLength={500} value={form.note} onChange={e=>setForm({...form,note:e.currentTarget.value})}/>{(save.error||remove.error)&&<Alert color="red">{(save.error||remove.error)?.message}</Alert>}<Group justify="space-between">{editing&&<Button color="red" variant="subtle" loading={remove.isPending} onClick={()=>{if(window.confirm('この対向情報を削除しますか？'))remove.mutate(editing);}}>削除</Button>}<Button disabled={!form.interface_id||!form.name.trim()} loading={save.isPending} onClick={()=>save.mutate()}>保存</Button></Group></Stack></Modal>
  </Stack></Card>;
}
