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

import { useSearchParams } from 'next/navigation';
import { Suspense, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { FESTIVE_CHRISTMAS_ENABLED, festiveScript } from './settings';
import styles from './festive.module.css';
import './page-climate.css';
import { PixelBank, PixelOrb, PixelSnowman } from './pixel-art';
import { Sky } from './sky';
import { startSnowfall } from './snowfall';
import { refreshFestive, useFestive, useResolved } from './use-festive';

const LEAVE_MS = 450;

/**
 * Everything the Christmas look puts around a contributor page: a polar sky and snow behind it and a
 * small snowman at the foot of the window. None of it takes part in layout or receives a click.
 */
export function FestiveBackdrop() {
  const on = useFestive();
  // Until the visitor's own choice is known, what the inline script decided stands and nothing is drawn.
  const resolved = useResolved();
  // Drawn only in the browser. On the way out it stays for the length of one fade, then unmounts.
  const [shown, setShown] = useState(false);
  // The attribute colors the header and footer too, so it leaves together with the contributor pages.
  useLayoutEffect(() => {
    if (!FESTIVE_CHRISTMAS_ENABLED || !resolved) return;
    const { dataset } = document.documentElement;
    dataset.xmas = on ? 'on' : 'off';
    return () => void delete dataset.xmas;
  }, [on, resolved]);
  useEffect(() => {
    if (!resolved) return;
    if (on) return setShown(true);
    const timer = window.setTimeout(() => setShown(false), LEAVE_MS);
    return () => window.clearTimeout(timer);
  }, [on, resolved]);
  return (
    <>
      <Suspense>
        <AddressWatch />
      </Suspense>
      {shown && (
        <div className={styles.backdrop} data-leaving={!on || undefined} aria-hidden="true">
          <Sky className={styles.sky} />
          <Snow />
          <Scene />
        </div>
      )}
    </>
  );
}

/**
 * Follows `?xmas=` through the router's own navigation while the page stays mounted; the store itself watches
 * Back and Forward. It waits in Suspense, as a static export requires.
 */
function AddressWatch() {
  const query = useSearchParams().toString();
  useEffect(refreshFestive, [query]);
  return null;
}

function Snow() {
  const canvas = useRef<HTMLCanvasElement>(null);
  useEffect(() => startSnowfall(canvas.current!), []);
  return <canvas ref={canvas} className={styles.snow} />;
}

function Scene() {
  const [away, setAway] = useState(false);
  // Keep the snow scene clear of the footer illustration.
  useEffect(() => {
    const footer = document.querySelector('.footer');
    if (!footer) return;
    const watch = new IntersectionObserver(([entry]) => setAway(entry.isIntersecting));
    watch.observe(footer);
    return () => watch.disconnect();
  }, []);
  return (
    <div className={styles.scene} data-away={away || undefined}>
      <div className={styles.side}>
        <PixelBank className={styles.bank} />
        <PixelOrb className={styles.orb} />
        <PixelOrb className={styles.orb} />
        <PixelOrb className={styles.orb} />
      </div>
      <div className={styles.side}>
        <PixelBank className={styles.bank} />
        <PixelOrb className={styles.orb} />
        <PixelSnowman className={styles.snowman} />
      </div>
    </div>
  );
}

/** Shows its children only while the look is on, for use in pages rendered on the server. */
export function FestiveOnly({ children }: { children: ReactNode }) {
  return useFestive() ? children : null;
}

/**
 * Settles `data-xmas` before the first paint. The script belongs to the server's HTML: it is there while
 * that HTML hydrates and absent from pages opened later in the browser, where it could not run anyway.
 */
export function FestiveScript() {
  const resolved = useResolved();
  if (!FESTIVE_CHRISTMAS_ENABLED || resolved) return null;
  return <script dangerouslySetInnerHTML={{ __html: festiveScript }} />;
}
