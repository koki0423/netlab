import '@mantine/core/styles.css';
import '@mantine/charts/styles.css';
import { AppShell, Alert, Badge, Burger, Button, Card, Container, Group, MantineProvider, NavLink, PasswordInput, Popover, Select, Stack, Table, Text, TextInput, Title } from '@mantine/core';
import { ChartTooltip, LineChart } from '@mantine/charts';
import { useDisclosure } from '@mantine/hooks';
import { QueryClient, QueryClientProvider, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { ja } from './i18n/ja';
import { getHealth } from './api/health';
import { login, logout, session, type Sample, type User } from './api/client';
import { useLive } from './hooks/useLive';
import { ControlSections } from './features/ControlSections';
import { Experiments } from './features/Experiments';
import { Flows, LocalTCP, SystemLoad } from './features/Flows';
import { Topology } from './features/Topology';
import { Settings } from './features/Settings';
import { formatRate, rateUnit, scaledRate, type RateUnit } from './features/rates';
import { formatBytes, type ByteUnit } from './features/bytes';
import {defaultUnits, readUnits, writeUnits, type UnitPreferences} from './features/unitPreferences';
import { Dashboard } from './features/Dashboard';
import {formatTooltipValue} from './features/chartValues';

const queryClient = new QueryClient();
function rate(value: number | null | undefined, unit: string): string {
  if (value == null || !Number.isFinite(value)) return '—';
  if (value >= 1e9) return `${(value / 1e9).toFixed(2)} G${unit}`;
  if (value >= 1e6) return `${(value / 1e6).toFixed(2)} M${unit}`;
  if (value >= 1e3) return `${(value / 1e3).toFixed(2)} k${unit}`;
  return `${value.toFixed(1)} ${unit}`;
}
function Login() {
  const [name, setName] = useState(''), [password, setPassword] = useState('');
  const client = useQueryClient();
  const mutation = useMutation({mutationFn: () => login(name, password), onSuccess: (u) => {setPassword(''); client.setQueryData(['session'], u);}});
  return <Container size={420} py="xl"><Stack><Title order={2}>NetLab にログイン</Title><Text size="sm" c="dimmed">ローカル CLI で作成したアカウントを使用してください。</Text><Card withBorder><form onSubmit={(e) => {e.preventDefault(); mutation.mutate();}}><Stack><TextInput label="ユーザー名" autoComplete="username" value={name} onChange={(e) => setName(e.currentTarget.value)} required/><PasswordInput label="パスワード" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.currentTarget.value)} required/>{mutation.isError && <Alert color="red">{mutation.error.message}</Alert>}<Button type="submit" loading={mutation.isPending}>ログイン</Button></Stack></form><details style={{marginTop:'1rem'}}><summary style={{cursor:'pointer'}}>パスワードを忘れた場合</summary><Stack gap="xs" mt="sm"><Text size="sm">管理者は NetLab サーバーの端末または SSH で次のコマンドを実行し、新しいパスワードを非表示で２回入力してください。</Text><pre style={{whiteSpace:'pre-wrap',overflowWrap:'anywhere',fontSize:'0.8rem'}}><code>{'sudo -u netlab-web netlabctl reset-admin-password -config /etc/netlab/netlab.yaml -username ADMIN'}</code></pre><Text size="sm">設定ファイルのパス、実行ユーザー、ADMIN は環境に合わせて変更してください。パスワードは 12〜72 バイトです。再設定後は対象管理者の全セッションが終了します。</Text><Text size="sm">閲覧者の場合はサーバー管理者に連絡してください。</Text></Stack></details></Card></Stack></Container>;
}
function InterfaceTable({samples, selected, choose, unit}: {samples: Sample[]; selected: string | null; choose: (id: string) => void; unit: RateUnit}) {
  return <Table.ScrollContainer minWidth={800}><Table striped highlightOnHover><Table.Thead><Table.Tr><Table.Th>名前 / ifindex</Table.Th><Table.Th>種類</Table.Th><Table.Th>状態</Table.Th><Table.Th>アドレス</Table.Th><Table.Th>保護理由</Table.Th><Table.Th>受信</Table.Th><Table.Th>送信</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{samples.map(({interface: nic, rates}) => <Table.Tr key={nic.id} onClick={() => choose(nic.id)} style={{cursor:'pointer', fontWeight: selected === nic.id ? 700 : undefined}}><Table.Td>{nic.name} / {nic.ifindex}</Table.Td><Table.Td>{nic.kind}</Table.Td><Table.Td>{nic.state}</Table.Td><Table.Td>{nic.addresses.join(', ') || '—'}</Table.Td><Table.Td>{nic.protected_reasons.join(', ') || '未評価'}</Table.Td><Table.Td>{formatRate(rates.rx_bps,unit)}</Table.Td><Table.Td>{formatRate(rates.tx_bps,unit)}</Table.Td></Table.Tr>)}</Table.Tbody></Table></Table.ScrollContainer>;
}
function App() {
  const [opened, {toggle, close}] = useDisclosure();
  const [page, setPage] = useState(0), [selected, setSelected] = useState<string | null>(null);
  const [scrollToHost, setScrollToHost] = useState(false);
  const [savedUnits]=useState(()=>{try{return readUnits(window.localStorage);}catch{return {units:defaultUnits,error:true};}});
  const [units,setUnits]=useState<UnitPreferences>(savedUnits.units),[unitError,setUnitError]=useState(savedUnits.error),[unitPopover,setUnitPopover]=useState(false);
  const unit=units.rate,byteUnit=units.bytes;
  const updateUnits=(next:UnitPreferences)=>{setUnits(next);try{setUnitError(!writeUnits(window.localStorage,next));}catch{setUnitError(true);}};
  const [now, setNow] = useState(() => Date.now());
  const client = useQueryClient();
  const user = useQuery<User | null>({queryKey:['session'], queryFn:session, retry:false, staleTime:Infinity, refetchInterval:30000});
  const health = useQuery({queryKey:['health'], queryFn:getHealth, refetchInterval:5000, enabled:!!user.data});
  const live = useLive(!!user.data);
  useEffect(() => {const timer = setInterval(() => setNow(Date.now()), 2000); return () => clearInterval(timer);}, []);
  const end = useMutation({mutationFn:logout, onSuccess:() => {client.setQueryData(['session'], null); client.removeQueries({queryKey:['health']});}});
  if (user.isPending && user.isFetching) return <Container py="xl">確認中...</Container>;
  if (!user.data) return <Login/>;
  const current = live.snapshots.at(-1), samples = current?.samples ?? [];
  const chosen = samples.find((s) => s.interface.id === selected) ?? samples[0];
  const activeID = chosen?.interface.id ?? null;
  const data = live.snapshots.map((snapshot) => {const s = snapshot.samples.find((entry) => entry.interface.id === activeID); return {time:new Date(snapshot.timestamp).toLocaleTimeString('ja-JP'), rx_bps:s?.rates.rx_bps ?? null, tx_bps:s?.rates.tx_bps ?? null, rx_pps:s?.rates.rx_pps ?? null, tx_pps:s?.rates.tx_pps ?? null};});
  const peak=data.reduce((max,s)=>Math.max(max,s.rx_bps??0,s.tx_bps??0),0), chartUnit=rateUnit(peak,unit);
  const chartData=data.map(s=>({...s,rx_bps:scaledRate(s.rx_bps,chartUnit),tx_bps:scaledRate(s.tx_bps,chartUnit)}));
  const throughputSeries=[{name:'rx_bps',color:'blue.6',label:'RX'},{name:'tx_bps',color:'teal.6',label:'TX'}];
  const packetSeries=[{name:'rx_pps',color:'blue.6',label:'RX'},{name:'tx_pps',color:'teal.6',label:'TX'}];
  const online = live.connected && current?.available === true && now - live.receivedAt < 30000;
  return <AppShell header={{height:60}} navbar={{width:240,breakpoint:'sm',collapsed:{mobile:!opened}}} padding="md">
    <AppShell.Header><Group h="100%" px="md" justify="space-between" wrap="nowrap" gap="xs"><Group gap="xs" wrap="nowrap"><Burger opened={opened} onClick={toggle} hiddenFrom="sm" size="sm"/><Title order={3}>{ja.title}</Title><Badge visibleFrom="sm" color={online?'green':'orange'}>{online?'監視中':'接続待ち / 欠測'}</Badge></Group><Group gap="xs" wrap="nowrap"><Popover opened={unitPopover} onChange={setUnitPopover} position="bottom-end" shadow="md" withinPortal><Popover.Target><Button variant="light" size="xs" onClick={()=>setUnitPopover(v=>!v)} aria-label="表示単位を変更" aria-expanded={unitPopover}>表示単位<Text component="span" visibleFrom="md" ml={4}>: {unit==='auto'?'速度 自動':unit} / {byteUnit==='auto'?'通信量 自動':byteUnit}</Text></Button></Popover.Target><Popover.Dropdown><Stack gap="sm"><Text fw={600} size="sm">通信の表示単位</Text><Select comboboxProps={{withinPortal:false}} label="通信速度" allowDeselect={false} value={unit} onChange={value=>value&&updateUnits({...units,rate:value as RateUnit})} data={[{value:'auto',label:'自動'},'bps','kbps','Mbps','Gbps']}/><Select comboboxProps={{withinPortal:false}} label="通信量" allowDeselect={false} value={byteUnit} onChange={value=>value&&updateUnits({...units,bytes:value as ByteUnit})} data={[{value:'auto',label:'自動'},'B','kB','MB','GB']}/><Text size="xs" c="dimmed">1 kB = 1,000 B。表示設定はこのブラウザーに保存します。</Text>{unitError&&<Alert color="orange">表示単位をブラウザーに保存できません。再読み込み後は初期設定になります。</Alert>}</Stack></Popover.Dropdown></Popover><Text size="sm" visibleFrom="sm">{user.data.name} ({user.data.role})</Text><Button variant="subtle" size="xs" onClick={() => end.mutate()} loading={end.isPending}>ログアウト</Button></Group></Group></AppShell.Header>
    <AppShell.Navbar p="sm">{ja.pages.map((name,i)=>i===6?null:<NavLink key={name} label={name} active={i===page} onClick={()=>{setScrollToHost(false);setPage(i);close();window.scrollTo({top:0});}}/>)}</AppShell.Navbar>
    <AppShell.Main><Container size="xl"><Stack><Title order={2}>{ja.pages[page]}</Title>{end.isError && <Alert color="red">{end.error.message}</Alert>}{!online && <Alert color="orange">監視データが取得できません。Agent と接続を確認してください。表示中の値は最新でない場合があります。</Alert>}
      {page===0 && <Dashboard samples={samples} online={online} timestamp={current && current.sequence>0?current.timestamp:null} health={health.data} healthError={health.isError} onNavigate={(next,section)=>{setScrollToHost(section==='host-load');setPage(next);if(!section)window.scrollTo({top:0});}} rateDisplayUnit={unit}/>}
      {(page===1 || page===4) && <><Card withBorder><Stack><Group justify="space-between"><Title order={4}>インターフェース</Title><Text size="xs" c="dimmed">{current && current.sequence > 0 ? `取得: ${new Date(current.timestamp).toLocaleString('ja-JP')}` : 'データ待ち'}</Text></Group><Group gap="xs"><Text size="sm" c="dimmed">通信速度: {unit==='auto'?'自動':unit} / 通信量: {byteUnit==='auto'?'自動':byteUnit}</Text><Button variant="subtle" size="compact-xs" onClick={()=>setUnitPopover(true)}>表示単位を変更</Button></Group>{samples.length ? <InterfaceTable samples={samples} selected={activeID} choose={setSelected} unit={unit}/> : <Text c="dimmed">取得できるデータがありません。</Text>}</Stack></Card>
      {chosen && <Card withBorder><Stack><Select label="表示対象" value={activeID} onChange={setSelected} data={samples.map((s)=>({value:s.interface.id,label:`${s.interface.name} (${s.interface.ifindex})`}))}/><Text size="sm">MAC: {chosen.interface.mac || '—'}　MTU: {chosen.interface.mtu}　master ifindex: {chosen.interface.master_ifindex ?? '—'}　速度: {formatRate(chosen.interface.speed_bps,unit)}</Text><Text size="sm">累積 RX: {formatBytes(chosen.interface.counters?.rx_bytes, byteUnit)}　TX: {formatBytes(chosen.interface.counters?.tx_bytes, byteUnit)}</Text><Text size="sm">累積エラー RX: {chosen.interface.counters?.rx_errors ?? '—'} / TX: {chosen.interface.counters?.tx_errors ?? '—'}　ドロップ RX: {chosen.interface.counters?.rx_drops ?? '—'} / TX: {chosen.interface.counters?.tx_drops ?? '—'}</Text><Text size="sm">RX: {formatRate(chosen.rates.rx_bps,unit)} / {rate(chosen.rates.rx_pps,'pps')}　TX: {formatRate(chosen.rates.tx_bps,unit)} / {rate(chosen.rates.tx_pps,'pps')}</Text>{data.length>1 && <><Text fw={600}>スループット（{chartUnit}）</Text><LineChart h={240} data={chartData} dataKey="time" unit={` ${chartUnit}`} series={throughputSeries} tooltipProps={{content:({label,payload})=><ChartTooltip label={label} payload={payload} series={throughputSeries} unit={` ${chartUnit}`} valueFormatter={formatTooltipValue}/>}} curveType="linear" connectNulls={false}/><Text fw={600}>パケット数</Text><LineChart h={200} data={data} dataKey="time" series={packetSeries} tooltipProps={{content:({label,payload})=><ChartTooltip label={label} payload={payload} series={packetSeries} unit=" pps" valueFormatter={formatTooltipValue}/>}} curveType="linear" connectNulls={false}/></>}</Stack></Card>}</>}
      {page===2 && <ControlSections samples={samples} user={user.data} online={online}/>}
      {page===3 && <Topology samples={samples} user={user.data} online={online}/>}
      {page===4 && <><Flows samples={samples} user={user.data} online={online} byteUnit={byteUnit}/><LocalTCP/><SystemLoad scrollToHost={scrollToHost}/></>}
      {page===5 && <Experiments samples={samples} user={user.data} online={online} rateDisplayUnit={unit}/>}
      {page===7 && <Settings user={user.data}/>}
      {![0,1,2,3,4,5,6,7].includes(page) && <Card withBorder><Text c="dimmed">{ja.unavailable}</Text></Card>}
    </Stack></Container></AppShell.Main>
  </AppShell>;
}
createRoot(document.getElementById('root')!).render(<MantineProvider><QueryClientProvider client={queryClient}><App/></QueryClientProvider></MantineProvider>);
