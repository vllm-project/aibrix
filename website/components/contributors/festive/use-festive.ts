/*
 * Copyright (c) 2026 OceanBase.
 * Adapted from oceanbase/powercontext (ad2c76df) for AIBrix contributors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

'use client';

import { useSyncExternalStore } from 'react';
import {
  FESTIVE_CHRISTMAS_ENABLED,
  FESTIVE_STORAGE_KEY,
  resolveFestive,
  withoutFestiveParameters,
} from './settings';

// One state for every switch and decoration on the page. The server and the first client render agree
// on the default; a different choice is applied right after hydration, and until then the inline script's
// `data-xmas` attribute keeps the decoration out of sight.
let current: boolean | undefined;
const listeners = new Set<() => void>();
/** The visitor's choice where the browser refuses to store it. */
let unsaved: string | null = null;

function read() {
  let stored = unsaved;
  try {
    stored = localStorage.getItem(FESTIVE_STORAGE_KEY) ?? unsaved;
  } catch {
    // Without storage the page still follows its address, this visit's choice and the default.
  }
  return resolveFestive({ search: location.search, stored });
}

function publish(next: boolean) {
  current = next;
  for (const listener of listeners) listener();
}

/** Reads the address and the saved choice again, after either may have changed. */
export const refreshFestive = () => {
  const next = read();
  if (next !== current) publish(next);
};
const onStorage = (event: StorageEvent) => {
  if (event.key === FESTIVE_STORAGE_KEY || event.key === null) refreshFestive();
};

function subscribe(listener: () => void) {
  // Out of season nothing can turn the look on, so nothing needs watching.
  if (!FESTIVE_CHRISTMAS_ENABLED) return () => {};
  if (!listeners.size) {
    window.addEventListener('storage', onStorage);
    // Back and Forward can cross entries the router never saw, such as a followed `#history` link.
    window.addEventListener('popstate', refreshFestive);
  }
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
    if (listeners.size) return;
    window.removeEventListener('storage', onStorage);
    window.removeEventListener('popstate', refreshFestive);
    // The next contributor page starts from the address and the saved choice again.
    current = undefined;
  };
}

const snapshot = () => (current ??= read());
const serverSnapshot = () => FESTIVE_CHRISTMAS_ENABLED;

export const festiveStore = { subscribe, snapshot };
export const useFestive = () => useSyncExternalStore(subscribe, snapshot, serverSnapshot);

const never = () => () => {};

/** False while the server's HTML hydrates, when `useFestive` can only repeat the server's default. */
export const useResolved = () => useSyncExternalStore(never, () => true, () => false);

/** Turns the look on or off and remembers it, over any `?xmas=` the page was opened with. */
export function setFestive(next: boolean) {
  try {
    localStorage.setItem(FESTIVE_STORAGE_KEY, next ? 'on' : 'off');
  } catch {
    unsaved = next ? 'on' : 'off';
  }
  const address = withoutFestiveParameters(location.href);
  if (address !== location.pathname + location.search + location.hash) history.replaceState(history.state, '', address);
  publish(next);
}
