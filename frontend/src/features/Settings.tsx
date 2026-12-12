import {Alert,Button,Card,Group,PasswordInput,Stack,Table,Text,TextInput,Title} from '@mantine/core';
import {useMutation,useQuery,useQueryClient} from '@tanstack/react-query';
import {useState} from 'react';
import type {User} from '../api/client';
import {changePassword,createViewer,listUsers} from '../api/users';

export function Settings({user}:{user:User}) {
  const client=useQueryClient();
  const [current,setCurrent]=useState(''),[next,setNext]=useState(''),[repeat,setRepeat]=useState('');
  const [name,setName]=useState(''),[password,setPassword]=useState('');
  const users=useQuery({queryKey:['users'],queryFn:listUsers,enabled:user.role==='admin',retry:false});
  const add=useMutation({mutationFn:()=>createViewer(name,password),onSuccess:()=>{setName('');setPassword('');void client.invalidateQueries({queryKey:['users']});}});
  const change=useMutation({mutationFn:()=>changePassword(current,next),onSuccess:()=>{setCurrent('');setNext('');setRepeat('');window.location.reload();}});
  return <Stack>
    <Card withBorder><Stack><Title order={4}>アカウント</Title><Text>ユーザー: {user.name} / 権限: {user.role}</Text>
      <Text size="sm">変更後はすべてのセッションが終了します。新しいパスワードでログインしてください。</Text>
      {change.error&&<Alert color="red">{change.error.message}</Alert>}
      <PasswordInput label="現在のパスワード" value={current} onChange={e=>setCurrent(e.currentTarget.value)} autoComplete="current-password"/>
      <PasswordInput label="新しいパスワード" value={next} onChange={e=>setNext(e.currentTarget.value)} autoComplete="new-password"/>
      <PasswordInput label="新しいパスワードの確認" value={repeat} onChange={e=>setRepeat(e.currentTarget.value)} autoComplete="new-password"/>
      <Group><Button onClick={()=>change.mutate()} disabled={!current||next!==repeat||new TextEncoder().encode(next).length<12||new TextEncoder().encode(next).length>72} loading={change.isPending}>パスワードを変更</Button></Group>
    </Stack></Card>
    {user.role==='admin'&&<Card withBorder><Stack><Title order={4}>ユーザー管理</Title>
      {users.error&&<Alert color="red">{users.error.message}</Alert>}{add.error&&<Alert color="red">{add.error.message}</Alert>}
      {users.data?.truncated&&<Alert color="orange">先頭 1000 件を表示しています。</Alert>}
      <Table><Table.Thead><Table.Tr><Table.Th>ユーザー</Table.Th><Table.Th>権限</Table.Th></Table.Tr></Table.Thead><Table.Tbody>{users.data?.users.map(u=><Table.Tr key={u.name}><Table.Td>{u.name}</Table.Td><Table.Td>{u.role}</Table.Td></Table.Tr>)}</Table.Tbody></Table>
      <Text fw={600}>閲覧者を追加</Text><TextInput label="ユーザー名" description="英数字、_、.、- の 1～64 文字" value={name} onChange={e=>setName(e.currentTarget.value)} autoComplete="off"/>
      <PasswordInput label="初期パスワード" value={password} onChange={e=>setPassword(e.currentTarget.value)} autoComplete="new-password"/>
      <Group><Button onClick={()=>add.mutate()} disabled={!/^[A-Za-z0-9_.-]{1,64}$/.test(name)||new TextEncoder().encode(password).length<12||new TextEncoder().encode(password).length>72} loading={add.isPending}>閲覧者を追加</Button></Group>
    </Stack></Card>}
  </Stack>;
}
