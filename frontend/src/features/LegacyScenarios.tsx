import {Alert,Button,Card,Group,Stack,Table,Text,Title} from '@mantine/core';
import {useMutation,useQuery} from '@tanstack/react-query';
import {useState} from 'react';
import {getScenario,listScenarios,listScenarioRuns,scenarioRunEvents,scenarioRunSamples} from '../api/scenarios';
import {formatRate,type RateUnit} from './rates';

function saveFile(name:string,content:string){
  const url=URL.createObjectURL(new Blob([content],{type:'application/yaml;charset=utf-8'}));
  const link=document.createElement('a');link.href=url;link.download=name;link.click();setTimeout(()=>URL.revokeObjectURL(url),0);
}

// The former editor is read-only here so saved definitions and unlinked run
// histories remain accessible after experiments became the entry point.
export function LegacyScenarios({rateDisplayUnit}:{rateDisplayUnit:RateUnit}){
  const [offset,setOffset]=useState(0),[scenario,setScenario]=useState<string|null>(null),[run,setRun]=useState<string|null>(null);
  const [runOffset,setRunOffset]=useState(0),[eventOffset,setEventOffset]=useState(0),[sampleOffset,setSampleOffset]=useState(0);
  const documents=useQuery({queryKey:['archived-scenarios',offset],queryFn:()=>listScenarios(offset)});
  const runs=useQuery({queryKey:['archived-runs',scenario,runOffset],queryFn:()=>listScenarioRuns(scenario!,runOffset),enabled:!!scenario});
  const events=useQuery({queryKey:['archived-events',run,eventOffset],queryFn:()=>scenarioRunEvents(run!,eventOffset),enabled:!!run});
  const samples=useQuery({queryKey:['archived-samples',run,sampleOffset],queryFn:()=>scenarioRunSamples(run!,sampleOffset),enabled:!!run});
  const download=useMutation({mutationFn:getScenario,onSuccess:doc=>saveFile(`netlab-scenario-${doc.id}.yaml`,doc.yaml)});
  const error=documents.error||runs.error||events.error||samples.error||download.error;
  return <Card withBorder><details><summary>以前保存したシナリオと実行履歴</summary><Stack mt="sm">
    <Text size="sm" c="dimmed">以前 Web で保存した YAML を取得し、過去の実行履歴を確認できます。</Text>
    {error&&<Alert color="red">{error.message}</Alert>}
    {documents.data?.length===0&&<Text size="sm" c="dimmed">保存済みシナリオはありません。</Text>}
    {documents.data?.map(doc=><Group key={doc.id} justify="space-between"><Text size="sm">{doc.name} / revision {doc.revision}</Text><Group><Button size="xs" variant="subtle" onClick={()=>{setScenario(doc.id);setRun(null);setRunOffset(0);}}>実行履歴</Button><Button size="xs" variant="default" loading={download.isPending&&download.variables===doc.id} onClick={()=>download.mutate(doc.id)}>YAML を取得</Button></Group></Group>)}
    <Group><Button variant="default" disabled={offset===0} onClick={()=>setOffset(Math.max(0,offset-100))}>前へ</Button><Button variant="default" disabled={(documents.data?.length??0)<100} onClick={()=>setOffset(offset+100)}>次へ</Button></Group>
    {scenario&&<><Title order={5}>過去の実行履歴</Title>{runs.data?.length===0&&<Text size="sm" c="dimmed">実行履歴はありません。</Text>}<Table.ScrollContainer minWidth={550}><Table><Table.Thead><Table.Tr><Table.Th>開始要求</Table.Th><Table.Th>状態</Table.Th><Table.Th>実行者</Table.Th><Table.Th>revision</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{runs.data?.map(item=><Table.Tr key={item.id} onClick={()=>{setRun(item.id);setEventOffset(0);setSampleOffset(0);}} style={{cursor:'pointer'}}><Table.Td>{new Date(item.created_ms).toLocaleString('ja-JP')}</Table.Td><Table.Td>{item.status}</Table.Td><Table.Td>{item.user}</Table.Td><Table.Td>{item.scenario_revision}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={runOffset===0} onClick={()=>setRunOffset(Math.max(0,runOffset-100))}>前へ</Button><Button variant="default" disabled={(runs.data?.length??0)<100} onClick={()=>setRunOffset(runOffset+100)}>次へ</Button></Group></>}
    {run&&<><Title order={5}>実行イベント</Title><Table.ScrollContainer minWidth={550}><Table><Table.Thead><Table.Tr><Table.Th>番号</Table.Th><Table.Th>予定</Table.Th><Table.Th>実行遅延</Table.Th><Table.Th>結果</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{events.data?.map(event=><Table.Tr key={event.index}><Table.Td>{event.index+1}</Table.Td><Table.Td>{event.scheduled_ms} ms</Table.Td><Table.Td>{(event.delay_ns/1e6).toFixed(2)} ms</Table.Td><Table.Td>{event.outcome}{event.error?`: ${event.error}`:''}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={eventOffset===0} onClick={()=>setEventOffset(Math.max(0,eventOffset-100))}>前へ</Button><Button variant="default" disabled={(events.data?.length??0)<100} onClick={()=>setEventOffset(eventOffset+100)}>次へ</Button></Group>
      <Title order={5}>シナリオ観測</Title><Text size="sm">間隔: {samples.data?.sampling.interval_ms??'—'} ms / 状態: {samples.data?.sampling.status??'—'}</Text>{samples.data?.sampling.error&&<Alert color="orange">{samples.data.sampling.error}</Alert>}<Table.ScrollContainer minWidth={550}><Table><Table.Thead><Table.Tr><Table.Th>経過</Table.Th><Table.Th>対象</Table.Th><Table.Th>RX</Table.Th><Table.Th>TX</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{samples.data?.samples.flatMap(row=>row.samples.map(sample=><Table.Tr key={`${row.sequence}-${sample.interface.id}`}><Table.Td>{(row.elapsed_ns/1e6).toFixed(0)} ms</Table.Td><Table.Td>{sample.interface.name}</Table.Td><Table.Td>{formatRate(sample.rates.rx_bps,rateDisplayUnit)}</Table.Td><Table.Td>{formatRate(sample.rates.tx_bps,rateDisplayUnit)}</Table.Td></Table.Tr>))}</Table.Tbody></Table></Table.ScrollContainer><Group><Button variant="default" disabled={sampleOffset===0} onClick={()=>setSampleOffset(Math.max(0,sampleOffset-100))}>前へ</Button><Button variant="default" disabled={(samples.data?.samples.length??0)<100} onClick={()=>setSampleOffset(sampleOffset+100)}>次へ</Button></Group></>}
  </Stack></details></Card>;
}
