export type User = {name: string; role: 'admin' | 'viewer'};
export type Counters = {rx_bytes: string; tx_bytes: string; rx_packets: string; tx_packets: string; rx_errors: string; tx_errors: string; rx_drops: string; tx_drops: string};
export type Interface = {id: string; ifindex: number; name: string; mac: string; kind: string; mtu: number; state: string; addresses: string[]; master_ifindex: number | null; speed_bps: number | null; counters: Counters | null; protected_reasons: string[]};
export type Rates = {rx_bps: number | null; tx_bps: number | null; rx_pps: number | null; tx_pps: number | null};
export type Sample = {interface: Interface; rates: Rates};
export type Snapshot = {sequence: number; timestamp: string; available: boolean; samples: Sample[]};

export async function session(): Promise<User | null> {const r = await fetch('/api/v1/auth/session'); if (r.status === 401) return null; if (!r.ok) throw new Error('認証サービスに接続できません。'); return r.json() as Promise<User>;}
export async function login(username: string, password: string): Promise<User> {const r = await fetch('/api/v1/auth/login', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({username, password})}); if (!r.ok) throw new Error(r.status === 429 ? '試行回数が多すぎます。しばらく待ってからお試しください。' : 'ログインできませんでした。'); return r.json() as Promise<User>;}
export async function logout(): Promise<void> {const token = document.cookie.split('; ').find((v) => v.startsWith('netlab_csrf='))?.slice('netlab_csrf='.length) ?? ''; const r = await fetch('/api/v1/auth/logout', {method: 'POST', headers: {'X-CSRF-Token': token}}); if (!r.ok) throw new Error('ログアウトできませんでした。');}
