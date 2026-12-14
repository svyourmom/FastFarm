/**
 * Live PXE Activity Feed stream (GET /api/v1/events, SSE).
 *
 * Singleton store consumed via useEventStream(). Real mode reconnects with
 * 1s→30s exponential backoff; mock mode seeds 210 replay events (exercising
 * the 200-event ring cap) and emits timer-generated events every 2.5–6s.
 * start() is idempotent (React StrictMode-safe) and the stream lives for the
 * app's lifetime (matches the server ring's replay semantics).
 *
 * Mutations go through commit(), which publishes a fresh immutable snapshot:
 * useSyncExternalStore compares snapshots with Object.is, so handing out the
 * mutable store object would make every notification look unchanged and
 * subscribers would never re-render.
 */

import { useSyncExternalStore } from 'react';
import { USE_MOCKS } from './client';
import { subscribeMockEvents } from './mocks';
import type { EventDTO } from './types';

/** Ring buffer cap mirroring internal/events/bus.go (200-event replay window). */
const RING_CAP = 200;

export type StreamStatus = 'connecting' | 'open' | 'reconnecting';

interface EventStore {
  events: EventDTO[]; // newest last; ActivityFeed renders newest-first
  status: StreamStatus;
  started: boolean;
}

// Mutable internal state. Every change is followed by commit(), which
// republishes `published` as a fresh object: useSyncExternalStore compares
// snapshots with Object.is, and consumers must never observe in-place
// mutations of a snapshot they already rendered.
const store: EventStore = { events: [], status: 'connecting', started: false };
let published: EventStore = { ...store };
const listeners = new Set<() => void>();

function commit() {
  published = { ...store };
  for (const l of listeners) l();
}

function push(e: EventDTO) {
  // Dedupe by event id (SSE replay can re-deliver boundary events).
  if (store.events.some((x) => x.id === e.id)) return;
  store.events = [...store.events, e];
  if (store.events.length > RING_CAP) store.events = store.events.slice(-RING_CAP);
  commit();
}

// --- Real SSE mode ------------------------------------------------------------

let es: EventSource | null = null;
let backoffMs = 1000;

function openSSE() {
  es = new EventSource('/api/v1/events');
  es.onopen = () => {
    backoffMs = 1000;
    store.status = 'open';
    commit();
  };
  es.onmessage = (ev) => {
    try {
      push(JSON.parse(ev.data) as EventDTO);
    } catch {
      /* skip malformed frames */
    }
  };
  es.onerror = () => {
    es?.close();
    es = null;
    store.status = 'reconnecting';
    commit();
    // Fire-and-forget retry (app-lifetime stream; no cancellation needed).
    setTimeout(openSSE, backoffMs);
    backoffMs = Math.min(backoffMs * 2, 30_000);
  };
}

// --- Public API ------------------------------------------------------------------

/** Idempotent: first call opens the stream, later calls are no-ops. */
export function startEventStream() {
  if (store.started) return;
  store.started = true;
  if (USE_MOCKS) {
    store.status = 'open';
    commit();
    subscribeMockEvents(push);
  } else {
    openSSE();
  }
}

/** Latest published snapshot (immutable; safe to read outside React). */
export function getEventStream(): EventStore {
  return published;
}

/** React hook: returns { events (newest-last), status }. */
export function useEventStream() {
  startEventStream();
  const snap = useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    () => published,
    () => published,
  );
  return { events: snap.events, status: snap.status };
}