import { useState, useEffect, useMemo } from 'react';
import ReconnectingWebSocket from 'reconnecting-websocket';
import type { HedgePositionUpdate } from '../types';

// useHedgeStream subscribes to the live, normalized hedge-position WebSocket for a
// venue, relayed through dexMonitor from taker-controller. It uses
// reconnecting-websocket for bounded exponential backoff and only connects while
// a venue is known. Returns the latest position snapshot (or null) and the live
// socket-connected flag. Note: `position.connected` reflects the upstream
// exchange feed health, which is distinct from `connected` (this browser↔server
// socket).
export function useHedgeStream(venue: string | null | undefined): {
  position: HedgePositionUpdate | null;
  connected: boolean;
} {
  const [position, setPosition] = useState<HedgePositionUpdate | null>(null);
  const [connected, setConnected] = useState(false);

  useEffect(() => {
    if (!venue) {
      return;
    }

    let active = true;
    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = new ReconnectingWebSocket(
      `${protocol}//${window.location.host}/ws/cex/hedge-stream?venue=${encodeURIComponent(venue)}`,
      [],
      {
        minReconnectionDelay: 1_000,
        maxReconnectionDelay: 10_000,
        reconnectionDelayGrowFactor: 1.5,
        minUptime: 5_000,
      },
    );

    ws.onopen = () => {
      if (active) setConnected(true);
    };

    ws.onmessage = (e) => {
      try {
        const update = JSON.parse(e.data) as HedgePositionUpdate;
        if (active) setPosition(update);
      } catch (err) {
        console.error('[HedgeStream] parse error', err);
      }
    };

    ws.onclose = () => {
      if (active) setConnected(false);
    };

    return () => {
      active = false;
      ws.close();
    };
  }, [venue]);

  return useMemo(() => {
    if (!venue) return { position: null, connected: false };
    return { position, connected };
  }, [venue, position, connected]);
}
