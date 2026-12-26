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

import { useEffect, type RefObject } from 'react';

/**
 * Lights the one directory card under the pointer. A single listener on the list serves every card, and
 * the position is written at most once a frame without going through React.
 */
export function useRosterGlow(list: RefObject<HTMLElement | null>, on: boolean) {
  useEffect(() => {
    const root = list.current;
    if (!on || !root || !window.matchMedia('(hover: hover) and (pointer: fine)').matches) return;
    let card: HTMLElement | null = null;
    let frame = 0;
    let [x, y] = [0, 0];
    const leave = () => {
      card?.removeAttribute('data-lit');
      card = null;
    };
    const paint = () => {
      frame = 0;
      if (!card) return;
      const box = card.getBoundingClientRect();
      card.style.setProperty('--glow-x', `${(x - box.left).toFixed(0)}px`);
      card.style.setProperty('--glow-y', `${(y - box.top).toFixed(0)}px`);
      card.setAttribute('data-lit', '');
    };
    const move = (event: PointerEvent) => {
      if (event.pointerType !== 'mouse') return;
      const next = (event.target as Element).closest<HTMLElement>('article');
      if (next !== card) {
        leave();
        card = next;
      }
      [x, y] = [event.clientX, event.clientY];
      if (card && !frame) frame = requestAnimationFrame(paint);
    };
    root.addEventListener('pointermove', move, { passive: true });
    root.addEventListener('pointerleave', leave);
    return () => {
      cancelAnimationFrame(frame);
      leave();
      root.removeEventListener('pointermove', move);
      root.removeEventListener('pointerleave', leave);
    };
  }, [list, on]);
}
