import {Alert,Button,Card,FileButton,Group,Select,Stack,Table,Text,Textarea,Title} from '@mantine/core';
import {useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {useRef,useState} from 'react';
import type {Sample,User} from '../api/client';
import {listExperiments} from '../api/experiments';
import {createScenario,deleteScenario,getScenario,listScenarios,updateScenario,validateScenario,listScenarioRuns,scenarioRunEvents,scenarioRunSamples,startScenarioRun,stopScenarioRun,type ScenarioDocument} from '../api/scenarios';
import {formatRate,type RateUnit} from './rates';
import endpointExample from './scenario-samples/endpoint.yaml?raw';
import bridgeExample from './scenario-samples/inline_bridge.yaml?raw';

const example=endpointExample;
const maxScenarioBytes=1024*1024;
function downloadSample(name:string,content:string){
  const url=URL.createObjectURL(new Blob([content],{type:'application/yaml;charset=utf-8'}));
  const link=document.createElement('a');link.href=url;link.download=name;link.click();
  setTimeout(()=>URL.revokeObjectURL(url),0);
}
export function Scenarios({user,samples,online,rateDisplayUnit}:{user:User;samples:Sample[];online:boolean;rateDisplayUnit:RateUnit}){
  const client=useQueryClient(),[offset,setOffset]=useState(0),[yaml,setYAML]=useState(example),[selected,setSelected]=useState<ScenarioDocument|null>(null),[validated,setValidated]=useState('');
  const [fileError,setFileError]=useState('');
  const resetFile=useRef<()=>void>(null);
  const [portA,setPortA]=useState<string|null>(null),[portB,setPortB]=useState<string|null>(null),[links,setLinks]=useState<Record<string,string>>({}),[runID,setRunID]=useState<string|null>(null),[runOffset,setRunOffset]=useState(0),[eventOffset,setEventOffset]=useState(0),[sampleOffset,setSampleOffset]=useState(0);
  const list=useQuery({queryKey:['scenarios',offset],queryFn:()=>listScenarios(offset)});
  const definition=useQuery({queryKey:['scenario-definition',selected?.id,selected?.revision],queryFn:()=>validateScenario(selected!.yaml),enabled:!!selected&&user.role==='admin'});
  const runs=useQuery({queryKey:['scenario-runs',selected?.id,runOffset],queryFn:()=>listScenarioRuns(selected!.id,runOffset),enabled:!!selected,refetchInterval:2000});
  const events=useQuery({queryKey:['scenario-run-events',runID,eventOffset],queryFn:()=>scenarioRunEvents(runID!,eventOffset),enabled:!!runID,refetchInterval:2000});
  const samplesQuery=useQuery({queryKey:['scenario-run-samples',runID,sampleOffset],queryFn:()=>scenarioRunSamples(runID!,sampleOffset),enabled:!!runID,refetchInterval:2000});
  const experiments=useQuery({queryKey:['scenario-experiments'],queryFn:()=>listExperiments(0),enabled:user.role==='admin',refetchInterval:3000});
  const targets=definition.data?.mode==='inline_bridge'?[portA,portB].filter((v):v is string=>!!v):Array.from(new Set(definition.data?.events.map(e=>e.target)??[]));
  const refresh=()=>{void client.invalidateQueries({queryKey:['scenarios']});};
  const refreshRuns=()=>{void client.invalidateQueries({queryKey:['scenario-runs']});void client.invalidateQueries({queryKey:['scenario-run-events']});};
  const load=useMutation({mutationFn:getScenario,onSuccess:doc=>{setSelected(doc);setYAML(doc.yaml);setValidated('');setRunID(null);setRunOffset(0);setLinks({});}});
  const validate=useMutation({mutationFn:()=>validateScenario(yaml),onSuccess:s=>setValidated(`${s.name}: ${s.events.length} 件 / ${s.duration_ms} ms`)});
  const save=useMutation({mutationFn:()=>selected?updateScenario(selected.id,yaml,selected.revision):createScenario(yaml),onSuccess:doc=>{setSelected(doc);setValidated('');refresh();}});
  const remove=useMutation({mutationFn:()=>deleteScenario(selected!.id,selected!.revision),onSuccess:()=>{setSelected(null);setYAML(example);setValidated('');refresh();}});
  const start=useMutation({mutationFn:()=>startScenarioRun(selected!.id,selected!.revision,definition.data?.mode==='inline_bridge'?{port_a:portA!,port_b:portB!}:{},Object.fromEntries(targets.filter(t=>links[t]).map(t=>[t,links[t]]))),onSuccess:run=>{setRunID(run.id);setEventOffset(0);refreshRuns();}});
  const stop=useMutation({mutationFn:stopScenarioRun,onSuccess:refreshRuns});
  const error=list.error||load.error||validate.error||save.error||remove.error||definition.error||runs.error||events.error||samplesQuery.error||experiments.error||start.error||stop.error;
  const activeRun=runs.data?.find(r=>r.id===runID);
  const importYAML=async(file:File)=>{
    setFileError('');
    if(!/\.ya?ml$/i.test(file.name)){setFileError('.yaml または .yml ファイルを選択してください。');return;}
    if(file.size>maxScenarioBytes){setFileError('ファイルは 1 MiB 以下にしてください。');return;}
    try{
      const contents=new TextDecoder('utf-8',{fatal:true}).decode(await file.arrayBuffer());
      const destination=selected?`選択中の「${selected.name}」の編集内容`:'新規シナリオの入力内容';
      if(!window.confirm(`${destination}をファイルの内容で置き換えますか？ 保存はまだ行われません。`))return;
      setYAML(contents);setValidated('');
    }catch{setFileError('ファイルを UTF-8 テキストとして読み込めませんでした。');}
  };
  return <Stack>
    <Alert color="blue">実行には保存済みの定義を使います。実行中は手動変更が制限され、停止・障害時は復旧を試みます。</Alert>
    {error && <Alert color="red">{error.message}</Alert>}
    <Card withBorder><Stack><Title order={4}>保存済みシナリオ</Title><Table><Table.Thead><Table.Tr><Table.Th>名称</Table.Th><Table.Th>revision</Table.Th><Table.Th>更新日時</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{list.data?.map(s=><Table.Tr key={s.id} onClick={()=>load.mutate(s.id)} style={{cursor:'pointer'}}><Table.Td>{s.name}</Table.Td><Table.Td>{s.revision}</Table.Td><Table.Td>{new Date(s.updated_ms).toLocaleString('ja-JP')}</Table.Td></Table.Tr>)}</Table.Tbody></Table><Group><Button variant="default" disabled={offset===0} onClick={()=>setOffset(Math.max(0,offset-100))}>前へ</Button><Button variant="default" disabled={(list.data?.length??0)<100} onClick={()=>setOffset(offset+100)}>次へ</Button><Button variant="default" onClick={()=>{setSelected(null);setYAML(example);setValidated('');}}>新規</Button></Group></Stack></Card>
    <Card withBorder><Stack><Title order={4}>{selected?`${selected.name} / revision ${selected.revision}`:'新規シナリオ'}</Title><Text size="sm" c="dimmed">mode は endpoint（端末モード）または inline_bridge（中継モード）を指定します。端末モードでは target に NIC の ID、中継モードでは a_to_b または b_to_a を指定します。イベントごとに完全な profile が必要です。</Text><Text size="sm">サンプルをダウンロードして編集し、読み込んでから検証・保存できます。読み込みだけでは保存・実行されません。</Text><Group><Button variant="default" onClick={()=>downloadSample('netlab-scenario-endpoint.yaml',endpointExample)}>端末モードのサンプルをダウンロード</Button><Button variant="default" onClick={()=>downloadSample('netlab-scenario-inline-bridge.yaml',bridgeExample)}>中継モードのサンプルをダウンロード</Button>{user.role==='admin' && <FileButton resetRef={resetFile} accept=".yaml,.yml" onChange={file=>{if(file)void importYAML(file);resetFile.current?.();}}>{props=><Button {...props} variant="default">YAML を読み込む</Button>}</FileButton>}</Group>{selected && user.role==='admin' && <Text size="sm" c="dimmed">読み込むと選択中のシナリオの編集内容が置き換わります。保存すると既存シナリオが更新されます。</Text>}{fileError && <Alert color="red">{fileError}</Alert>}<Textarea label="YAML" value={yaml} onChange={e=>{setYAML(e.currentTarget.value);setValidated('');}} minRows={14} autosize readOnly={user.role!=='admin'} styles={{input:{fontFamily:'monospace'}}}/>{validated && <Alert color="green">検証成功: {validated}</Alert>}{user.role==='admin' && <Group><Button variant="default" onClick={()=>validate.mutate()} loading={validate.isPending}>検証</Button><Button onClick={()=>save.mutate()} loading={save.isPending}>保存</Button>{selected && <Button color="red" variant="outline" onClick={()=>remove.mutate()} loading={remove.isPending}>削除</Button>}</Group>}</Stack></Card>
    {selected && <Card withBorder><Stack><Title order={4}>シナリオ実行</Title><Text size="sm">対象に実行中の実験がある場合、その実験を明示的に選択してください。既存の単独受信設定と同じ NIC の送信を操作する場合は未対応です。既存の双方向設定を使う場合は対象を 1 NIC に限定し、既存ブリッジは作成時と同じ A・B の順で指定してください。シナリオ観測は YAML の間隔、実験記録は Web の設定間隔に従います。</Text>{yaml!==selected.yaml && <Alert color="yellow">未保存の編集があります。実行されるのは保存済みの revision {selected.revision} です。</Alert>}
      {definition.data?.mode==='inline_bridge' && <Group grow><Select label="ポート A" value={portA} onChange={setPortA} data={samples.map(s=>({value:s.interface.id,label:s.interface.name}))}/><Select label="ポート B" value={portB} onChange={setPortB} data={samples.map(s=>({value:s.interface.id,label:s.interface.name}))}/></Group>}
      {user.role==='admin' && targets.map(target=><Select key={target} label={`${target} の実験（任意）`} clearable value={links[target]??null} onChange={v=>setLinks(old=>({...old,[target]:v??''}))} data={(experiments.data??[]).filter(e=>e.status==='running'&&e.target===target).map(e=>({value:e.id,label:e.name}))}/>)}
      {user.role==='admin' && <Button disabled={!online||!definition.data||(definition.data.mode==='inline_bridge'&&(!portA||!portB||portA===portB))} loading={start.isPending} onClick={()=>start.mutate()}>保存済み revision を実行</Button>}
      <Text size="xs" c="dimmed">実験の選択肢は一覧の先頭 100 件です。終了後も実行履歴に結果が残ります。</Text>
    </Stack></Card>}
    {selected && <Card withBorder><Stack><Title order={4}>実行履歴</Title><Table.ScrollContainer minWidth={650}><Table><Table.Thead><Table.Tr><Table.Th>開始要求</Table.Th><Table.Th>状態</Table.Th><Table.Th>実行者</Table.Th><Table.Th>revision</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{runs.data?.map(r=><Table.Tr key={r.id} onClick={()=>{setRunID(r.id);setEventOffset(0);setSampleOffset(0);}} style={{cursor:'pointer'}}><Table.Td>{new Date(r.created_ms).toLocaleString('ja-JP')}</Table.Td><Table.Td>{r.status}</Table.Td><Table.Td>{r.user}</Table.Td><Table.Td>{r.scenario_revision}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={runOffset===0} onClick={()=>setRunOffset(Math.max(0,runOffset-100))}>前へ</Button><Button variant="default" disabled={(runs.data?.length??0)<100} onClick={()=>setRunOffset(runOffset+100)}>次へ</Button>{activeRun && user.role==='admin' && activeRun.user===user.name && !['completed','cancelled','failed','rejected','interrupted','degraded'].includes(activeRun.status) && <Button color="red" onClick={()=>stop.mutate(activeRun.id)} loading={stop.isPending}>実行を停止</Button>}</Group>{activeRun?.error && <Alert color="red">{activeRun.error}</Alert>}{activeRun?.status==='degraded' && <Alert color="red">復旧に失敗しました。管理者が Agent の状態を確認して復旧を再試行してください。</Alert>}</Stack></Card>}
    {runID && <Card withBorder><Stack><Title order={4}>実行イベント</Title><Table.ScrollContainer minWidth={650}><Table><Table.Thead><Table.Tr><Table.Th>番号</Table.Th><Table.Th>予定</Table.Th><Table.Th>実行遅延</Table.Th><Table.Th>結果</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{events.data?.map(e=><Table.Tr key={e.index}><Table.Td>{e.index+1}</Table.Td><Table.Td>{e.scheduled_ms} ms</Table.Td><Table.Td>{(e.delay_ns/1e6).toFixed(2)} ms</Table.Td><Table.Td>{e.outcome}{e.error?`: ${e.error}`:''}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={eventOffset===0} onClick={()=>setEventOffset(Math.max(0,eventOffset-100))}>前へ</Button><Button variant="default" disabled={(events.data?.length??0)<100} onClick={()=>setEventOffset(eventOffset+100)}>次へ</Button></Group></Stack></Card>}
    {runID && samplesQuery.data && <Card withBorder><Stack><Title order={4}>シナリオ観測</Title><Text size="sm">間隔: {samplesQuery.data.sampling.interval_ms} ms / 状態: {samplesQuery.data.sampling.status} / {samplesQuery.data.sampling.sample_count} 件</Text>{samplesQuery.data.sampling.error && <Alert color="yellow">{samplesQuery.data.sampling.error}</Alert>}<Text size="xs" c="dimmed">経過時間は Agent の開始時刻と Web の単調時計から計算した近似値です。</Text><Table.ScrollContainer minWidth={650}><Table><Table.Thead><Table.Tr><Table.Th>経過</Table.Th><Table.Th>対象</Table.Th><Table.Th>RX 速度</Table.Th><Table.Th>TX 速度</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{samplesQuery.data.samples.flatMap(row=>row.samples.map(sample=><Table.Tr key={`${row.sequence}-${sample.interface.id}`}><Table.Td>{(row.elapsed_ns/1e6).toFixed(0)} ms</Table.Td><Table.Td>{sample.interface.name}</Table.Td><Table.Td>{formatRate(sample.rates.rx_bps,rateDisplayUnit)}</Table.Td><Table.Td>{formatRate(sample.rates.tx_bps,rateDisplayUnit)}</Table.Td></Table.Tr>))}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={sampleOffset===0} onClick={()=>setSampleOffset(Math.max(0,sampleOffset-100))}>前へ</Button><Button variant="default" disabled={samplesQuery.data.samples.length<100} onClick={()=>setSampleOffset(sampleOffset+100)}>次へ</Button></Group></Stack></Card>}
  </Stack>;
}
