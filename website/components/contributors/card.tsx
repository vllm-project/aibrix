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

import { ArrowDown, Download, FlipHorizontal2, Link2 } from 'lucide-react';
import { useEffect, useRef, useState, type PointerEvent } from 'react';
import { ThemedCardFace } from './card-face';
import { useFestive } from './festive/use-festive';
import { saveCard } from './save-card';
import type { Contributor, LanguageKey } from './types';
import styles from './contributors.module.css';

type Vector = [number, number, number];
const RAD = Math.PI / 180;
const unit = ([x, y, z]: Vector): Vector => {
  const length = Math.hypot(x, y, z);
  return [x / length, y / length, z / length];
};
const clamp = (value: number, low: number, high: number) => Math.min(high, Math.max(low, value));
const dot = (a: Vector, b: Vector) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
// One light, up and to the left of the viewer, and the half vector a highlight forms around.
const LIGHT = unit([0.4, -0.5, 0.77]);
const HALF = unit([LIGHT[0], LIGHT[1], LIGHT[2] + 1]);
// The cut edge of the plate, from its shaded tone to the tone it takes facing the light.
const EDGE = {
  dark: [[24, 30, 52], [96, 114, 160]],
  light: [[154, 164, 192], [232, 236, 248]],
} as const;
const SLICES = [-0.75, -0.5, -0.25, 0, 0.25, 0.5, 0.75];
const TURN_MS = 560;

/** cubic-bezier(0.77, 0, 0.175, 1): slow to leave, quick through the middle, soft to land. */
function ease(progress: number) {
  const curve = (t: number, p1: number, p2: number) => 3 * (1 - t) ** 2 * t * p1 + 3 * (1 - t) * t ** 2 * p2 + t ** 3;
  let low = 0;
  let high = 1;
  for (let i = 0; i < 24; i++) {
    const t = (low + high) / 2;
    if (curve(t, 0.77, 0.175) < progress) low = t;
    else high = t;
  }
  return curve((low + high) / 2, 0, 1);
}

/**
 * A card on its stage. With `interactive3d` it is a plate with thickness: it lifts as it turns, leans
 * towards the pointer, and is lit by one light that also colors its edge and narrows its shadow.
 */
export function Card({
  person,
  lang,
  share = false,
  backOverride,
  onFlip,
  interactive3d = false,
  lift = 0.07,
}: {
  person: Contributor;
  lang: LanguageKey;
  share?: boolean;
  backOverride?: boolean;
  onFlip?: () => void;
  interactive3d?: boolean;
  /** How far the plate rises in mid-turn, as a share of its width. */
  lift?: number;
}) {
  const festive = useFestive();
  const [localBack, setBack] = useState(false);
  const back = backOverride ?? localBack;
  const toggle = onFlip ?? (() => setBack((value) => !value));
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState('');
  // A plate has thickness and physics only once the page knows the visitor accepts motion.
  const [solid, setSolid] = useState(false);
  const card = useRef<HTMLButtonElement>(null);
  const plate = useRef<HTMLSpanElement>(null);
  const ground = useRef<HTMLSpanElement>(null);
  const flipRef = useRef(toggle);
  flipRef.current = toggle;
  const motion = useRef({
    angle: back ? 180 : 0,
    from: 0,
    to: back ? 180 : 0,
    started: null as number | null,
    tiltX: 0,
    tiltY: 0,
    wantX: 0,
    wantY: 0,
    frame: 0,
    width: 0,
  });
  const zh = lang === 'zh';
  const flipFront = zh ? '翻面' : 'Flip card';
  const flipBack = zh ? '查看正面' : 'Show front';
  const flip = back ? flipBack : flipFront;
  // Everything that depends on how the plate is turned is written here, once per frame.
  const paint = useRef(() => {});
  paint.current = () => {
    const state = motion.current;
    const stage = card.current;
    const element = plate.current;
    if (!stage || !element) return;
    const turning = state.angle % 180 !== 0;
    const rise = solid && turning ? Math.sin(state.angle * RAD) * state.width * lift : 0;
    element.style.transform =
      `translateZ(${rise.toFixed(2)}px) rotateX(${state.tiltX.toFixed(2)}deg) rotateY(${(state.angle + state.tiltY).toFixed(2)}deg)`;
    const yaw = (state.angle + state.tiltY) * RAD;
    const pitch = state.tiltX * RAD;
    const normal: Vector = [Math.sin(yaw), -Math.cos(yaw) * Math.sin(pitch), Math.cos(yaw) * Math.cos(pitch)];
    // Past edge-on, the other face is the one in view.
    element.classList.toggle(styles.past, Math.cos(yaw) < 0);
    stage.classList.toggle(styles.turning, turning);
    stage.style.setProperty('--rx', state.tiltX.toFixed(2));
    stage.style.setProperty('--ry', state.tiltY.toFixed(2));
    if (!solid) return;
    // The edge facing the viewer brightens as it swings towards the light.
    const edge: Vector = Math.sin(yaw) > 0 ? [-Math.cos(yaw), 0, Math.sin(yaw)] : [Math.cos(yaw), 0, -Math.sin(yaw)];
    const lit = Math.max(0, edge[0] * LIGHT[0] + edge[2] * LIGHT[2]);
    const [shade, bright] = EDGE[document.documentElement.classList.contains('dark') ? 'dark' : 'light'];
    element.style.setProperty('--edge', `rgb(${shade.map((tone, i) => Math.round(tone + (bright[i] - tone) * lit)).join(' ')})`);
    for (const face of Array.from(element.querySelectorAll<HTMLElement>(`.${styles.face}`))) {
      const reverse = face.dataset.side === 'back';
      const facing: Vector = reverse ? [-normal[0], -normal[1], -normal[2]] : normal;
      // A face turned from the light dims; one turned to mirror it catches a narrow streak.
      const dx = facing[0] - HALF[0];
      const dy = facing[1] - HALF[1];
      face.style.setProperty('--dim', clamp(0.45 * (1 - Math.max(0, dot(facing, LIGHT)) / LIGHT[2]), 0, 0.45).toFixed(3));
      face.style.setProperty('--glare', (0.28 * Math.exp(-(dx * dx) / 0.045 - (dy * dy) / 0.25)).toFixed(3));
      face.style.setProperty('--gx', `${(50 + (reverse ? 1 : -1) * dx * 260).toFixed(1)}%`);
    }
    // The shadow lies on the floor, outside the turning plate: edge-on it is a line, lifted it softens.
    ground.current?.style.setProperty('--sx', Math.max(0.06, Math.abs(Math.cos(state.angle * RAD))).toFixed(3));
    ground.current?.style.setProperty('--lift', Math.abs(Math.sin(state.angle * RAD)).toFixed(3));
  };
  const run = useRef(() => {});
  run.current = () => {
    const state = motion.current;
    if (state.frame) return;
    const frame = (now: number) => {
      let moving = false;
      if (state.started !== null) {
        const progress = Math.min(1, (now - state.started) / TURN_MS);
        state.angle = state.from + (state.to - state.from) * ease(progress);
        if (progress < 1) moving = true;
        else state.started = null;
      }
      state.tiltX += (state.wantX - state.tiltX) * 0.16;
      state.tiltY += (state.wantY - state.tiltY) * 0.16;
      if (Math.abs(state.wantX - state.tiltX) > 0.01 || Math.abs(state.wantY - state.tiltY) > 0.01) moving = true;
      else [state.tiltX, state.tiltY] = [state.wantX, state.wantY];
      paint.current();
      state.frame = moving ? requestAnimationFrame(frame) : 0;
    };
    state.frame = requestAnimationFrame(frame);
  };

  useEffect(() => {
    if (!interactive3d) return;
    const query = window.matchMedia('(prefers-reduced-motion: reduce)');
    const update = () => setSolid(!query.matches);
    update();
    query.addEventListener('change', update);
    return () => query.removeEventListener('change', update);
  }, [interactive3d]);

  // Thickness follows the card's width, and the edge follows the page theme.
  useEffect(() => {
    const stage = card.current;
    if (!stage) return;
    const size = new ResizeObserver(() => {
      motion.current.width = stage.clientWidth;
      stage.style.setProperty('--t', solid ? `${(stage.clientWidth * 0.0044).toFixed(2)}px` : '0px');
      paint.current();
    });
    size.observe(stage);
    const theme = new MutationObserver(() => paint.current());
    theme.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] });
    return () => {
      size.disconnect();
      theme.disconnect();
    };
  }, [solid]);

  // Turning is a flight from one face to the other; without motion it is a plain change of face.
  useEffect(() => {
    const state = motion.current;
    const target = back ? 180 : 0;
    if (state.to === target && state.started === null && state.angle === target) return paint.current();
    state.to = target;
    if (solid) {
      state.from = state.angle;
      state.started = performance.now();
      run.current();
    } else {
      state.angle = target;
      state.started = null;
      paint.current();
    }
  }, [back, solid]);

  useEffect(() => {
    if (!interactive3d) return;
    const onKey = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement;
      if (event.metaKey || event.ctrlKey || event.altKey || event.repeat) return;
      // Space already presses a focused control, so it turns the card only from the page itself.
      const idle = target === document.body || target === document.documentElement;
      const typing = target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName);
      if ((event.key === ' ' && idle) || (event.key.toLowerCase() === 'f' && !typing)) {
        event.preventDefault();
        flipRef.current();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [interactive3d]);

  useEffect(() => {
    const state = motion.current;
    return () => cancelAnimationFrame(state.frame);
  }, []);

  function lean(event: PointerEvent<HTMLButtonElement>) {
    if (!solid || event.pointerType !== 'mouse' || !window.matchMedia('(hover: hover) and (pointer: fine)').matches) return;
    const box = event.currentTarget.getBoundingClientRect();
    const px = (event.clientX - box.left) / box.width - 0.5;
    const py = (event.clientY - box.top) / box.height - 0.5;
    motion.current.wantX = -py * 2 * 7;
    motion.current.wantY = px * 2 * 9;
    run.current();
  }
  function level() {
    motion.current.wantX = 0;
    motion.current.wantY = 0;
    run.current();
  }
  async function download() {
    if (!card.current || busy) return;
    setBusy(true);
    setMessage('');
    try {
      await saveCard(card.current, person.login);
    } catch {
      setMessage(zh ? '图片保存失败，请重试。' : 'Image download failed. Please try again.');
    } finally {
      setBusy(false);
    }
  }
  return (
    <div className={styles.plinth} data-solid={solid}>
      <span ref={ground} className={styles.ground} aria-hidden />
      <button
        className={styles.stage}
        ref={card}
        onPointerMove={lean}
        onPointerLeave={level}
        onClick={toggle}
        aria-pressed={back}
        aria-label={`${person.login} · ${flip}`}
        type="button"
      >
        <span className={styles.turn} ref={plate}>
          {solid && SLICES.map((z) => <span key={z} className={styles.edge} style={{ '--z': z } as React.CSSProperties} />)}
          {[false, true].map((reverse) => (
            <span
              className={`card-face ${styles.face}`}
              key={String(reverse)}
              data-side={reverse ? 'back' : 'front'}
              aria-hidden={back !== reverse}
            >
              <ThemedCardFace back={reverse} person={person} lang={lang} festive={festive} />
              <span className={styles.shade} />
              <span className={styles.glare} />
            </span>
          ))}
        </span>
      </button>
      {share && (
        <>
          <div className={styles.controls}>
            <button
              type="button"
              className={styles.flipButton}
              onClick={toggle}
              aria-pressed={back}
              aria-label={flip}
            >
              <span className={styles.flipFace} aria-hidden={back} data-hidden={back || undefined}>
                <FlipHorizontal2 aria-hidden size={15} strokeWidth={1.75} />
                {flipFront}
              </span>
              <span className={styles.flipFace} aria-hidden={!back} data-hidden={!back || undefined}>
                <FlipHorizontal2 aria-hidden size={15} strokeWidth={1.75} />
                {flipBack}
              </span>
            </button>
            <div className={styles.group}>
              <button
                type="button"
                onClick={async () => {
                  try {
                    await navigator.clipboard.writeText(window.location.href);
                    setMessage(zh ? '链接已复制' : 'Link copied');
                  } catch {
                    setMessage(zh ? '无法复制链接' : 'Could not copy the link');
                  }
                }}
              >
                <Link2 aria-hidden size={15} strokeWidth={1.75} />
                {zh ? '复制链接' : 'Copy link'}
              </button>
              <button type="button" disabled={busy} onClick={download}>
                <Download aria-hidden size={15} strokeWidth={1.75} />
                {zh ? '保存图片' : 'Save image'}
              </button>
            </div>
            <a href="#history">
              {zh ? '贡献记录' : 'Contributions'} <ArrowDown aria-hidden size={15} strokeWidth={1.75} />
            </a>
          </div>
          <p role="status" className={styles.status}>
            {message}
          </p>
        </>
      )}
    </div>
  );
}
