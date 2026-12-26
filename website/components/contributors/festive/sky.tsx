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

import { useEffect, useId, useRef } from 'react';
import { IRIS_CURTAINS, paintCurtain } from './aurora';
import styles from './sky.module.css';

/** The sky behind a contributor page: polar night in the dark theme, glaciers under a low sun in the light one. */
export function Sky({ className }: { className: string }) {
  return (
    <div className={`${styles.sky} ${className}`}>
      <Night />
      <Day />
    </div>
  );
}

function Night() {
  const night = useRef<HTMLDivElement>(null);
  // The curtains are painted the first time the dark theme shows. The observer runs before the theme's
  // circular reveal takes its picture, so the reveal already opens onto the finished sky.
  useEffect(() => {
    const root = document.documentElement;
    const paint = () => {
      if (!root.classList.contains('dark')) return;
      theme.disconnect();
      const width = window.innerWidth < 760 ? 800 : 1400;
      night.current?.querySelectorAll('canvas').forEach((canvas, i) => {
        canvas.width = width;
        canvas.height = Math.round(width * 0.42);
        paintCurtain(canvas, IRIS_CURTAINS[i]);
      });
    };
    const theme = new MutationObserver(paint);
    theme.observe(root, { attributes: true, attributeFilter: ['class'] });
    paint();
    return () => theme.disconnect();
  }, []);
  return (
    <div ref={night} className={styles.night}>
      <span className={styles.bandNear} />
      <span className={styles.bandFar} />
      <span className={styles.veil} />
      {IRIS_CURTAINS.map(({ seed }) => (
        <canvas key={seed} className={styles.rays} />
      ))}
      <span className={styles.horizon} />
      <span className={styles.grain} />
    </div>
  );
}

// Position in percent and size of each glint. They keep to the sky beside and above the text.
const GLINTS = [
  [1.4, 12, 1.2], [2.6, 27, 0.8], [46, 15, 0.75], [55, 9, 0.95], [63, 20, 0.7], [88, 10, 1.3], [92.5, 22, 0.95], [96.5, 13, 1.6], [97.6, 30, 0.9],
] as const;

function Day() {
  return (
    <div className={styles.day}>
      {GLINTS.map(([x, y, size], i) => (
        <svg
          key={x}
          className={styles.glint}
          viewBox="-7 -7 14 14"
          style={{ left: `${x}%`, top: `${y}%`, width: 17 * size, height: 17 * size, animationDuration: `${5 + (i % 4) * 0.9}s`, animationDelay: `${-1.3 * i}s` }}
        >
          <path d="M0-6Q0 0 6 0Q0 0 0 6Q0 0-6 0Q0 0 0-6Z" fill="#fff" stroke="#4d9bf0" strokeWidth=".7" />
        </svg>
      ))}
      <Glaciers />
    </div>
  );
}

/** Four layers of faceted ice. The peaks stand beside the text column; its middle is a low, open valley. */
function Glaciers() {
  const id = useId().replace(/:/g, '');
  const tones = [
    ['far', '#8fc1f5', 0.72, '#dcecfd', 0.12],
    ['lit', '#ffffff', 0.98, '#eaf5ff', 0.72],
    ['dim', '#6aa5e4', 0.74, '#a9cff5', 0.3],
  ] as const;
  const fill = (name: 'far' | 'lit' | 'dim' | 'fog') => `url(#${id}${name})`;
  return (
    <svg className={styles.glaciers} viewBox="0 0 1440 420" preserveAspectRatio="none">
      <defs>
        {tones.map(([name, top, topOpacity, foot, footOpacity]) => (
          <linearGradient key={name} id={id + name} x1="0" y1="0" x2="0" y2="1">
            <stop stopColor={top} stopOpacity={topOpacity} />
            <stop offset="1" stopColor={foot} stopOpacity={footOpacity} />
          </linearGradient>
        ))}
        <linearGradient id={id + 'fog'} x1="0" y1="0" x2="0" y2="1">
          <stop stopColor="#eaf4fe" stopOpacity="0" />
          <stop offset=".58" stopColor="#e8f3fe" stopOpacity=".5" />
          <stop offset="1" stopColor="#e2effd" stopOpacity=".9" />
        </linearGradient>
      </defs>
      {/* The distant range and the snow on its crests. */}
      <path d="M0 420V168L30 150 78 186 150 160 230 118 262 146 300 160 352 214 470 240 560 268 720 284 870 266 960 214 1010 190 1060 160 1110 150 1190 108 1230 140 1290 160 1440 112V420Z" fill={fill('far')} />
      <path d="M230 118 150 160 120 230 210 240 252 200ZM1190 108 1110 150 1060 160 1040 230 1160 240 1206 190ZM470 240 420 262 400 300 480 300 494 268ZM960 214 912 244 890 290 966 292 978 250Z" fill="#fff" fillOpacity=".56" />
      {/* The inner peaks, each split into a sunlit and a shaded face. */}
      <path d="M388 196 352 252 312 330 278 420H468L408 290Z" fill={fill('lit')} opacity=".86" />
      <path d="M388 196 440 246 500 288 548 338 590 420H468L408 290Z" fill={fill('dim')} opacity=".66" />
      <path d="M1066 176 1030 240 980 320 940 420H1142L1088 288Z" fill={fill('lit')} opacity=".88" />
      <path d="M1066 176 1120 228 1180 262 1236 330 1260 420H1142L1088 288Z" fill={fill('dim')} opacity=".68" />
      {/* The two great peaks at the edges of the window. */}
      <path d="M0 420V214L46 168 78 132 120 80 138 170 126 240 158 330 170 420Z" fill={fill('lit')} />
      <path d="M120 80 162 128 186 150 232 214 286 262 340 330 372 420H170L158 330 126 240 138 170Z" fill={fill('dim')} />
      <path d="M120 80 138 170 126 240 158 330 170 420 200 330 172 250 188 188 160 140Z" fill="#d6e9fc" fillOpacity=".78" />
      <path d="M0 214 46 168 40 240 74 300 0 350Z" fill="#8bbceb" fillOpacity=".3" />
      <path d="M1120 420 1168 318 1216 232 1262 158 1325 66 1340 180 1326 262 1356 350 1372 420Z" fill={fill('lit')} />
      <path d="M1325 66 1368 118 1394 140 1440 196V420H1372L1356 350 1326 262 1340 180Z" fill={fill('dim')} />
      <path d="M1325 66 1340 180 1326 262 1356 350 1372 420 1396 340 1366 262 1380 190 1358 128Z" fill="#d6e9fc" fillOpacity=".78" />
      <path d="M1262 158 1216 232 1168 318 1206 330 1250 262 1240 214Z" fill="#8bbceb" fillOpacity=".26" />
      {/* The snowfield the snowman stands on, and the mist over it. */}
      <path d="M0 420V338Q240 296 480 342T980 336 1440 318V420Z" fill="#cfe5fb" fillOpacity=".74" />
      <path d="M0 338Q240 296 480 342T980 336 1440 318" fill="none" stroke="#fff" strokeWidth="2" strokeOpacity=".9" />
      <rect y="210" width="1440" height="210" fill={fill('fog')} />
    </svg>
  );
}
