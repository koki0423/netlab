import {Alert, Badge, Button, Card, Group, SegmentedControl, SimpleGrid, Stack, Text, Title} from '@mantine/core';
import {IconActivity, IconArrowsExchange, IconCpu, IconDeviceDesktopAnalytics, IconNetwork, IconServer, IconStack2} from '@tabler/icons-react';
import {useQuery} from '@tanstack/react-query';
import {useState} from 'react';
import type {Sample} from '../api/client';
import type {Health} from '../api/health';
import {systemStatus} from '../api/flows';
import {formatBytes} from './bytes';
import {formatRate,type RateUnit} from './rates';
import {dashboardInterfaces,hasMissingRates,linkSummary,type InterfaceFilter} from './dashboardModel';

type Props={samples:Sample[];online:boolean;timestamp:string|null;health:Health|undefined;healthError:boolean;onNavigate:(page:number,section?:'host-load')=>void;rateDisplayUnit:RateUnit};
const percent=(value:number|null|undefined)=>value==null||!Number.isFinite(value)?'—':`${value.toFixed(1)} %`;

export function Dashboard({samples,online,timestamp,health,healthError,onNavigate,rateDisplayUnit}:Props) {
  const [interfaceFilter,setInterfaceFilter]=useState<InterfaceFilter>('all');
  const system=useQuery({queryKey:['system-status'],queryFn:systemStatus,refetchInterval:1000,retry:false});
  const data=system.isError?undefined:system.data;
  const cpu=data?.cpus.find(c=>c.name==='cpu');
  const links=linkSummary(samples),visible=dashboardInterfaces(samples,interfaceFilter);
  const memoryAvailable=formatBytes(data?.memory_available_bytes,'auto'),memoryTotal=formatBytes(data?.memory_total_bytes,'auto');
  const web=healthError?'取得不可':health?.web==='ok'?'稼働中':'確認中';
  const agent=online?'監視中':health?.agent==='unavailable'?'未接続':'接続待ち / 欠測';
  return <Stack gap="lg">
    <Group justify="space-between" align="end"><div><Title order={3}>全体の状態</Title><Text c="dimmed" size="sm">装置とインターフェースの現在の監視状況</Text></div><Text size="xs" c="dimmed">NIC 取得: {timestamp?new Date(timestamp).toLocaleString('ja-JP'):'データ待ち'}{!online&&timestamp?'（最新ではありません）':''}</Text></Group>
    <SimpleGrid cols={{base:1,sm:2,lg:4}} spacing="md">
      <Card withBorder padding="lg" radius="md"><Stack gap="xs"><Group justify="space-between"><Text size="sm" c="dimmed">Web API</Text><IconServer size={20} color="var(--mantine-color-blue-6)"/></Group><Text fw={700} size="xl">{web}</Text><Text size="xs" c="dimmed">Web サービスの状態</Text></Stack></Card>
      <Card withBorder padding="lg" radius="md"><Stack gap="xs"><Group justify="space-between"><Text size="sm" c="dimmed">Agent</Text><IconActivity size={20} color="var(--mantine-color-teal-6)"/></Group><Text fw={700} size="xl">{agent}</Text><Text size="xs" c="dimmed">NIC の監視接続</Text></Stack></Card>
      <Card withBorder padding="lg" radius="md"><Stack gap="xs"><Group justify="space-between"><Text size="sm" c="dimmed">インターフェース</Text><IconNetwork size={20} color="var(--mantine-color-indigo-6)"/></Group><Text fw={700} size="xl">{online?`${samples.length} 件`:'—'}</Text><Text size="xs" c="dimmed">{online?`UP ${links.up} / DOWN ${links.down} / その他 ${links.other}`:'監視データを取得できません'}</Text></Stack></Card>
      <Card withBorder padding="lg" radius="md"><Stack gap="xs"><Group justify="space-between"><Text size="sm" c="dimmed">ホスト CPU</Text><IconCpu size={20} color="var(--mantine-color-orange-6)"/></Group><Text fw={700} size="xl">{percent(cpu?.utilization_pct)}</Text><Text size="xs" c="dimmed">softirq {percent(cpu?.softirq_pct)} / 直前の観測区間</Text></Stack></Card>
    </SimpleGrid>
    {system.isError&&<Alert color="orange">ホスト負荷を取得できません。CPU・メモリーは欠測です。</Alert>}
    {data?.status==='partial'&&<Alert color="orange">ホスト負荷の一部を取得できません。</Alert>}
    {data?.status==='unavailable'&&<Alert color="orange">ホスト負荷を取得できません。</Alert>}
    <SimpleGrid cols={{base:1,md:2}} spacing="md">
      <Card withBorder padding="lg" radius="md"><Stack gap="md"><Group justify="space-between"><Group gap="xs"><IconStack2 size={20} color="var(--mantine-color-grape-6)"/><Title order={4}>メモリー</Title></Group><Badge variant="light" color={data?'blue':'gray'}>{data?'ホスト':'欠測'}</Badge></Group><div><Text size="sm" c="dimmed">利用可能 / 合計</Text><Text fw={700} size="lg">{memoryAvailable} / {memoryTotal}</Text></div><Text size="xs" c="dimmed">Web プロセスが動作するホストの観測値です。</Text><Group><Button variant="subtle" size="xs" onClick={()=>onNavigate(4,'host-load')}>ライブ監視で詳細を見る</Button></Group></Stack></Card>
      <Card withBorder padding="lg" radius="md"><Stack gap="md"><Group justify="space-between"><Group gap="xs"><IconDeviceDesktopAnalytics size={20} color="var(--mantine-color-cyan-6)"/><Title order={4}>監視の状態</Title></Group><Badge variant="light" color={online?'teal':'orange'}>{online?'受信中':'欠測'}</Badge></Group><Text size="sm">{online?'インターフェースの監視データを受信しています。':'インターフェースの最新データを取得できません。'}</Text><Text size="xs" c="dimmed">取得開始直後やカウンターがリセットされた区間は欠測になります。</Text><Group><Button variant="subtle" size="xs" onClick={()=>onNavigate(1)}>インターフェースを見る</Button></Group></Stack></Card>
    </SimpleGrid>
    <Card withBorder padding="lg" radius="md"><Stack gap="md"><Group justify="space-between"><Group gap="xs"><IconArrowsExchange size={20} color="var(--mantine-color-blue-6)"/><div><Title order={4}>インターフェース</Title><Text size="xs" c="dimmed">直近の RX・TX 速度。通信がないインターフェースも表示します。</Text></div></Group><Button variant="subtle" size="xs" onClick={()=>onNavigate(1)}>詳細を見る</Button></Group>
      <Group><SegmentedControl aria-label="表示するインターフェース" value={interfaceFilter} onChange={value=>setInterfaceFilter(value as InterfaceFilter)} data={[{label:'すべて',value:'all'},{label:'デバイス',value:'device'}]}/><Text size="xs" c="dimmed">デバイスは種類が device のものです（ループバックを除く）。</Text></Group>
      {!online?<Text c="dimmed" size="sm">監視データを取得できません。</Text>:visible.length===0?<Text c="dimmed" size="sm">表示対象のインターフェースはありません。</Text>:<SimpleGrid cols={{base:1,sm:2,lg:3}} spacing="sm">{visible.map(({interface:nic,rates})=><Card key={nic.id} withBorder padding="sm" radius="md"><Group justify="space-between"><Text fw={600}>{nic.name}</Text><Badge variant="light" size="sm">{nic.state.toUpperCase()}</Badge></Group><Text size="sm" mt="xs">RX {formatRate(rates.rx_bps!=null&&rates.rx_bps>=0?rates.rx_bps:null,rateDisplayUnit)}</Text><Text size="sm">TX {formatRate(rates.tx_bps!=null&&rates.tx_bps>=0?rates.tx_bps:null,rateDisplayUnit)}</Text></Card>)}</SimpleGrid>}
      {online&&visible.length>0&&hasMissingRates(visible)&&<Text size="xs" c="dimmed">一部の通信速度は欠測です。</Text>}
    </Stack></Card>
  </Stack>;
}
