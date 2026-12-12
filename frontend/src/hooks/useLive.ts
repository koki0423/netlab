import { useEffect, useState } from 'react';
import type { Snapshot } from '../api/client';

type State = {connected: boolean; snapshots: Snapshot[]; receivedAt: number};
export function useLive(enabled: boolean): State {
  const [state, setState] = useState<State>({connected: false, snapshots: [], receivedAt: 0});
  useEffect(() => {
    if (!enabled) {setState({connected: false, snapshots: [], receivedAt: 0}); return;}
    let stopped = false, retry = 0, timer: ReturnType<typeof setTimeout> | undefined, socket: WebSocket | undefined;
    const connect = () => {
      if (stopped) return;
      const scheme = location.protocol === 'https:' ? 'wss:' : 'ws:';
      socket = new WebSocket(`${scheme}//${location.host}/api/v1/stream`);
      socket.onopen = () => {retry = 0;};
      socket.onmessage = (event: MessageEvent<string>) => {
        try {
          const message: unknown = JSON.parse(event.data);
          if (typeof message !== 'object' || message === null || !('type' in message) || !('payload' in message) || !('schema_version' in message) || message.schema_version !== 1) return;
          if (message.type !== 'snapshot' && message.type !== 'metrics') return;
          const payload = message.payload as Snapshot;
          if (!payload || !Array.isArray(payload.samples) || typeof payload.available !== 'boolean' || typeof payload.sequence !== 'number') return;
          setState((s) => ({connected: true, snapshots: [...(message.type === 'snapshot' ? [] : s.snapshots), payload].slice(-300), receivedAt: Date.now()}));
        } catch { socket?.close(); }
      };
      socket.onclose = () => {if (stopped) return; setState((s) => ({...s, connected: false})); timer = setTimeout(connect, Math.min(30000, 1000 * 2 ** Math.min(retry++, 5)));};
      socket.onerror = () => socket?.close();
    };
    connect();
    return () => {stopped = true; if (timer) clearTimeout(timer); socket?.close();};
  }, [enabled]);
  return state;
}
