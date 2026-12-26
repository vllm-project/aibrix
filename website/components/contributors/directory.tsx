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

import Link from 'next/link';
import { ArrowUpRight, ChevronLeft, ChevronRight, FlipHorizontal2, Layers, Search, Shuffle, Snowflake, X } from 'lucide-react';
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type PointerEvent } from 'react';
import { Card } from './card';
import { ThemedCardFace } from './card-face';
import { AnnualBadge } from './festive/annual-badge';
import { FESTIVE_ONLY } from './festive/card-details';
import { HAT_SYMBOL, PixelHatSprite } from './festive/pixel-art';
import { useFestive } from './festive/use-festive';
import { useRosterGlow } from './festive/use-roster-glow';
import {
  CONTRIBUTOR_ROLES,
  evidenceLabel,
  evidenceUrl,
  profilePath,
  type Contributor,
  type LanguageKey,
} from './types';
import { avatar } from './types';
import styles from './contributors.module.css';

const PAGE_SIZE = 12;
// Cards this far from the one in focus stay mounted; the outermost are invisible, so a card fades in
// as it enters and out as it leaves instead of popping.
const REACH = 4;
// Three ways to lay the deck out: fanned like a gallery wall, leafed through like a book of plates,
// or filed one behind another like a card index.
const MODES = ['spread', 'leaf', 'file'] as const;
type Mode = (typeof MODES)[number];
const MODE_NAMES: Record<Mode, { en: string; zh: string }> = {
  spread: { en: 'Spread', zh: '画廊' },
  leaf: { en: 'Leaf', zh: '翻册' },
  file: { en: 'File', zh: '滚轮' },
};
// A critically damped spring carries the deck to its target: quick, and with no overshoot.
const STIFFNESS = 72;
const DAMPING = 2 * Math.sqrt(STIFFNESS);
const MODE_MS = 460;

const clamp = (value: number, low: number, high: number) => Math.min(high, Math.max(low, value));
const smooth = (t: number) => t * t * (3 - 2 * t);

type Pose = { x: number; y: number; z: number; rx: number; ry: number; rz: number; scale: number; opacity: number; scrim: number; order: number };

/** Where a card stands when it is `d` places from the one in focus, for a card `width` pixels wide. */
function pose(mode: Mode, d: number, width: number): Pose {
  const a = Math.abs(d);
  const side = Math.sign(d);
  const unit = width / 560;
  // Cards stay solid; distance is shown by a veil of the page color, and only the outermost fade.
  const veil = mode === 'file' ? [0, 0.15, 0.3, 0.45] : [0, 0.28, 0.5, 0.68];
  const at = Math.min(2.999, a);
  const result: Pose = {
    x: 0, y: 0, z: 0, rx: 0, ry: 0, rz: 0, scale: 1,
    opacity: a <= 2.4 ? 1 : Math.max(0, 1 - (a - 2.4)),
    scrim: veil[Math.floor(at)] + (veil[Math.floor(at) + 1] - veil[Math.floor(at)]) * (at % 1),
    order: 1000 - Math.round(a * 100),
  };
  if (mode === 'spread') {
    const [near, mid, far] = [Math.min(a, 1), clamp(a - 1, 0, 1), clamp(a - 2, 0, 2)];
    result.x = side * width * (0.6 * near + 0.42 * mid + 0.3 * far);
    result.z = -a * 40 * unit;
    result.ry = -side * (22 * near + 10 * mid + 6 * far);
    result.scale = 1 - 0.16 * near - 0.14 * mid - 0.1 * far;
  } else if (mode === 'leaf') {
    // The card in focus lies open in the middle. Going forward it rises towards the viewer, turns and
    // comes down on the left pile, while the next one lifts off the right pile to take its place.
    const turn = Math.min(a, 1);
    const depth = Math.max(a - 1, 0);
    const arc = Math.sin(turn * Math.PI);
    result.x = side * (width * 0.62 * smooth(turn) + depth * width * 0.035);
    result.z = arc * (d < 0 ? 135 : 60) * unit - depth * 18 * unit;
    result.ry = -side * (arc * (d < 0 ? 34 : 18) + turn * 14);
    result.rz = d < 0 ? -arc * 2.5 : 0;
    result.scale = 1 - 0.14 * turn - depth * 0.02;
    if (d < 0 && a < 1) result.order = 1000 + Math.round(arc * 100);
  } else if (d >= 0) {
    // Behind the card in focus the rest stand in a rising row, each leaning back to show its top edge.
    result.y = -d * 34 * unit;
    result.z = -d * 88 * unit;
    result.rx = -Math.min(d * 10, 26);
    result.scale = 1 - d * 0.045;
  } else {
    // A card that has been passed tips forward and down, and is gone before it reaches the controls.
    result.y = a * 70 * unit;
    result.z = a * 80 * unit;
    result.rx = Math.min(a * 78, 90);
    result.scrim = 0;
    result.opacity = clamp(1 - a * 1.7, 0, 1);
    result.order = 1000 - Math.round(a * 300);
  }
  return result;
}
const ROLES = ['All', ...CONTRIBUTOR_ROLES] as const;
type Role = (typeof ROLES)[number];

const calm = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;

/** Every word typed must be found in a person's login, focus area, card number or role. */
function matches(person: Contributor, query: string) {
  const roleName = { Maintainer: '维护者', Emeritus: '荣誉维护者', Contributor: '贡献者' }[person.role];
  const text = [person.login, person.focus, person.role, roleName, person.serial, Number(person.serial)]
    .join(' ')
    .toLowerCase();
  return query
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((word) => text.includes(word.replace(/^#/, '')));
}

/** Page numbers to show, with gaps marked by 0: 1 2 3 … 18, or 1 … 8 9 10 … 18. */
function pageList(current: number, last: number) {
  const near = new Set([1, 2, last - 1, last, current - 1, current, current + 1].filter((n) => n >= 1 && n <= last));
  const sorted = [...near].sort((a, b) => a - b);
  return sorted.flatMap((n, i) => (i && n - sorted[i - 1] > 1 ? [0, n] : [n]));
}

export function Directory({ people, lang }: { people: Contributor[]; lang: LanguageKey }) {
  const zh = lang === 'zh';
  const festive = useFestive();
  const [query, setQuery] = useState('');
  const [role, setRole] = useState<Role>('All');
  const [focus, setFocus] = useState(people[0]?.login);
  const [back, setBack] = useState(false);
  const [page, setPage] = useState(1);
  const [mode, setMode] = useState<Mode>('spread');
  // The card nearest the deck's moving position, and the one that has come to rest as a 3D plate.
  const [center, setCenter] = useState(0);
  const [armed, setArmed] = useState(0);
  const [pill, setPill] = useState({ left: 0, width: 0 });
  const search = useRef<HTMLInputElement>(null);
  const stage = useRef<HTMLElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const fan = useRef<HTMLDivElement>(null);
  const modes = useRef<HTMLDivElement>(null);
  const drag = useRef<{ x: number; y: number; from: number; moved: boolean; vertical: boolean; at: number } | null>(null);
  const wheel = useRef(0);
  // The deck's position is a real number: `at` is where it is, `to` where it is heading.
  const deck = useRef({ at: 0, to: 0, speed: 0, frame: 0, last: 0, mode: 'spread' as Mode, was: 'spread' as Mode, switched: -1e9 });

  const found = useMemo(
    () => people.filter((p) => (role === 'All' || p.role === role) && matches(p, query)),
    [people, role, query],
  );
  const count = found.length;
  const index = Math.max(0, found.findIndex((p) => p.login === focus));
  const pages = Math.max(1, Math.ceil(count / PAGE_SIZE));
  const shown = found.slice((page - 1) * PAGE_SIZE, page * PAGE_SIZE);
  useRosterGlow(list, festive && count > 0);
  const live = useRef({ count, found });
  live.current = { count, found };

  // Place every mounted card for the deck's current position, blending layouts while the mode changes.
  const arrange = useCallback(() => {
    const state = deck.current;
    // Which cards are mounted follows the deck first, so a deck that has just jumped still finds its cards.
    const nearest = clamp(Math.round(state.at), 0, Math.max(0, live.current.count - 1));
    setCenter(nearest);
    // Only the card the deck is settling on becomes a plate; the ones passing by stay light.
    const target = Math.round(state.to);
    setArmed(Math.abs(target - state.at) < 0.35 ? target : -1);
    const slots = fan.current?.querySelectorAll<HTMLElement>('[data-i]');
    if (!slots?.length) return;
    const width = slots[0].offsetWidth;
    const mix = smooth(clamp((performance.now() - state.switched) / MODE_MS, 0, 1));
    for (const slot of Array.from(slots)) {
      const d = Number(slot.dataset.i) - state.at;
      const now = pose(state.mode, d, width);
      const p = mix < 1 ? pose(state.was, d, width) : now;
      if (mix < 1) for (const key of Object.keys(now) as (keyof Pose)[]) p[key] += (now[key] - p[key]) * mix;
      slot.style.transform =
        `translate3d(${p.x.toFixed(2)}px, ${p.y.toFixed(2)}px, ${p.z.toFixed(2)}px) rotateX(${p.rx.toFixed(2)}deg) rotateY(${p.ry.toFixed(2)}deg) rotateZ(${p.rz.toFixed(2)}deg) scale(${p.scale.toFixed(4)})`;
      slot.style.opacity = p.opacity.toFixed(3);
      slot.style.zIndex = String(Math.round(p.order));
      slot.style.pointerEvents = p.opacity < 0.3 ? 'none' : '';
      slot.style.setProperty('--scrim', p.scrim.toFixed(3));
    }
  }, []);
  // Runs only while something is moving, and stops the moment the deck is at rest.
  const run = useCallback(() => {
    const state = deck.current;
    if (state.frame) return;
    state.last = performance.now();
    const frame = (now: number) => {
      const dt = Math.min(0.032, (now - state.last) / 1000);
      state.last = now;
      let moving = now - state.switched < MODE_MS;
      if (!drag.current?.moved) {
        state.speed += (STIFFNESS * (state.to - state.at) - DAMPING * state.speed) * dt;
        state.at += state.speed * dt;
        if (Math.abs(state.to - state.at) < 0.0005 && Math.abs(state.speed) < 0.002) [state.at, state.speed] = [state.to, 0];
        else moving = true;
      }
      arrange();
      state.frame = moving ? requestAnimationFrame(frame) : 0;
    };
    state.frame = requestAnimationFrame(frame);
  }, [arrange]);
  useEffect(() => {
    const state = deck.current;
    return () => cancelAnimationFrame(state.frame);
  }, []);

  /** Send the deck to a card. A long way off, it starts a few cards short and glides the rest. */
  const aim = useCallback(
    (next: number, lead = 6) => {
      const { count: total, found: all } = live.current;
      if (!total) return;
      const state = deck.current;
      const target = ((Math.round(next) % total) + total) % total;
      state.to = target;
      if (Math.abs(target - state.at) > lead) state.at = target - Math.sign(target - state.at) * lead;
      if (window.matchMedia('(prefers-reduced-motion: reduce)').matches) [state.at, state.speed] = [target, 0];
      setFocus(all[target].login);
      setBack(false);
      run();
    },
    [run],
  );
  const step = (by: number) => aim(Math.round(deck.current.to) + by);
  const draw = () => {
    if (count < 2) return;
    aim((index + 1 + Math.floor(Math.random() * (count - 1))) % count);
  };
  const refine = (change: () => void) => {
    change();
    setPage(1);
    setBack(false);
  };
  const choose = useCallback(
    (next: Mode) => {
      const state = deck.current;
      if (state.mode === next) return;
      [state.was, state.mode, state.switched] = [state.mode, next, performance.now()];
      setMode(next);
      run();
    },
    [run],
  );

  // A different card greets each visit.
  useEffect(() => {
    setFocus(people[Math.floor(Math.random() * people.length)]?.login);
  }, [people]);
  // When the focus changes from outside the deck (a filter, a search, the first visit), go there at once.
  useLayoutEffect(() => {
    const state = deck.current;
    if (Math.round(state.to) !== index || state.to > found.length - 1) [state.at, state.to, state.speed] = [index, index, 0];
  }, [index, found]);
  useLayoutEffect(arrange, [index, found, center, arrange]);

  useLayoutEffect(() => {
    const place = () => {
      const button = modes.current?.querySelector<HTMLElement>(`[data-mode="${mode}"]`);
      if (button) setPill({ left: button.offsetLeft, width: button.offsetWidth });
      arrange();
    };
    place();
    window.addEventListener('resize', place);
    return () => window.removeEventListener('resize', place);
  }, [mode, lang, count, arrange]);

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement;
      const typing = target.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName);
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (event.key === '/' && !typing) {
        event.preventDefault();
        search.current?.focus();
      } else if (!typing && (event.key === 'ArrowLeft' || event.key === 'ArrowRight')) {
        event.preventDefault();
        aim(Math.round(deck.current.to) + (event.key === 'ArrowLeft' ? -1 : 1));
      } else if (!typing && ['1', '2', '3'].includes(event.key)) {
        // A mode button clicked earlier must not keep its focus ring once another mode is chosen.
        if (modes.current?.contains(document.activeElement)) (document.activeElement as HTMLElement).blur();
        choose(MODES[Number(event.key) - 1]);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [aim, choose]);

  const scrollTo = (element: HTMLElement | null) =>
    element?.scrollIntoView({ behavior: calm() ? 'auto' : 'smooth', block: 'start' });
  const turnPage = (next: number) => {
    setPage(next);
    scrollTo(list.current);
  };
  const showInDeck = (login: string) => {
    aim(found.findIndex((p) => p.login === login));
    scrollTo(stage.current);
  };

  // Dragging carries the deck with the pointer, card for card; letting go throws it on to the nearest
  // card. A drag never also counts as a click on a card.
  const onPointerDown = (event: PointerEvent<HTMLDivElement>) => {
    if (event.pointerType === 'mouse' && event.button !== 0) return;
    drag.current = { x: event.clientX, y: event.clientY, from: deck.current.at, moved: false, vertical: false, at: performance.now() };
  };
  const onPointerMove = (event: PointerEvent<HTMLDivElement>) => {
    const started = drag.current;
    if (!started) return;
    const [dx, dy] = [event.clientX - started.x, event.clientY - started.y];
    if (!started.moved) {
      if (Math.hypot(dx, dy) < 8) return;
      // In the file the cards stand one behind another, so a mouse may also pull them up and down.
      started.vertical = mode === 'file' && event.pointerType === 'mouse' && Math.abs(dy) > Math.abs(dx);
      if (!started.vertical && Math.abs(dy) > Math.abs(dx)) return void (drag.current = null);
      started.moved = true;
      setBack(false);
    }
    const state = deck.current;
    const width = fan.current?.querySelector<HTMLElement>('[data-i]')?.offsetWidth ?? 560;
    const now = performance.now();
    const next = clamp(started.from + (started.vertical ? dy / (width * 0.16) : -dx / (width * 0.6)), -0.35, count - 0.65);
    state.speed = 0.6 * state.speed + (0.4 * (next - state.at)) / Math.max(0.008, (now - started.at) / 1000);
    started.at = now;
    state.at = next;
    arrange();
  };
  const onPointerEnd = () => {
    const started = drag.current;
    if (!started) return;
    if (started.moved) {
      const state = deck.current;
      const target = clamp(Math.round(state.at + clamp(state.speed, -9, 9) * 0.18), 0, count - 1);
      state.to = target;
      setFocus(found[target].login);
      // The click that follows this pointerup is swallowed in the capture phase below; after it the
      // spring takes over from wherever the hand let go.
      window.setTimeout(() => {
        drag.current = null;
        run();
      }, 0);
    } else {
      drag.current = null;
    }
  };

  const label = (r: Role) => (r === 'All' ? (zh ? '全部' : 'All') : r);
  const flipFront = zh ? '翻面' : 'Flip card';
  const flipBack = zh ? '查看正面' : 'Show front';
  const flipLabel = back ? flipBack : flipFront;
  const window_ = found
    .map((person, i) => ({ person, i }))
    .filter(({ i }) => Math.abs(i - center) <= REACH);
  const filtered = Boolean(query.trim()) || role !== 'All';

  return (
    <>
      <div className={styles.command} role="search">
        <label className={styles.search}>
          <Search aria-hidden size={16} strokeWidth={1.75} />
          <input
            ref={search}
            type="text"
            inputMode="search"
            autoComplete="off"
            spellCheck={false}
            aria-label={zh ? '搜索贡献者' : 'Find a contributor'}
            placeholder={zh ? '搜索用户名、职责、编号或角色' : 'Search by name, focus, number or role'}
            value={query}
            onChange={(event) => refine(() => setQuery(event.target.value))}
            onKeyDown={(event) => {
              if (event.key !== 'Escape') return;
              refine(() => setQuery(''));
              event.currentTarget.blur();
            }}
          />
          {query ? (
            <button
              type="button"
              className={styles.clear}
              aria-label={zh ? '清空搜索' : 'Clear search'}
              onClick={() => {
                refine(() => setQuery(''));
                search.current?.focus();
              }}
            >
              <X aria-hidden size={14} strokeWidth={2} />
            </button>
          ) : (
            <kbd aria-hidden>/</kbd>
          )}
        </label>
        <div className={styles.roles} role="group" aria-label={zh ? '按角色筛选' : 'Filter by role'}>
          {ROLES.map((r) => (
            <button
              key={r}
              type="button"
              data-role={r}
              aria-pressed={role === r}
              onClick={() => refine(() => setRole(r))}
            >
              {label(r)}
              <span>{r === 'All' ? people.length : people.filter((p) => p.role === r).length}</span>
            </button>
          ))}
        </div>
      </div>
      <p className={styles.srOnly} aria-live="polite">
        {zh ? `${count} 位贡献者` : `${count} contributors`}
      </p>

      {count ? (
        <section ref={stage} className={styles.deck} aria-label={zh ? '贡献者卡组' : 'Contributor deck'}>
          <div ref={modes} className={styles.modes} role="group" aria-label={zh ? '卡组排布' : 'Deck layout'}>
            <span className={styles.modePill} style={{ transform: `translateX(${pill.left}px)`, width: pill.width }} aria-hidden />
            {MODES.map((m, i) => (
              <button key={m} type="button" data-mode={m} aria-pressed={mode === m}
                onClick={(event) => {
                  // A pointer click lets go of focus; the keyboard keeps it, and its ring.
                  if (event.detail > 0) event.currentTarget.blur();
                  choose(m);
                }}
              >
                {MODE_NAMES[m][lang]}
                <kbd aria-hidden>{i + 1}</kbd>
              </button>
            ))}
          </div>
          <div
            ref={fan}
            className={styles.fan}
            data-mode={mode}
            onPointerDown={onPointerDown}
            onPointerMove={onPointerMove}
            onPointerUp={onPointerEnd}
            onPointerCancel={onPointerEnd}
            onPointerLeave={onPointerEnd}
            onClickCapture={(event) => {
              if (!drag.current?.moved) return;
              event.preventDefault();
              event.stopPropagation();
            }}
            onWheel={(event) => {
              // Only a sideways scroll moves the deck; an ordinary one is left to scroll the page.
              if (Math.abs(event.deltaX) <= Math.abs(event.deltaY) || !count) return;
              const state = deck.current;
              const width = fan.current?.querySelector<HTMLElement>('[data-i]')?.offsetWidth ?? 560;
              state.to = clamp(state.to + event.deltaX / (width * 0.9), 0, count - 1);
              setBack(false);
              run();
              window.clearTimeout(wheel.current);
              wheel.current = window.setTimeout(() => aim(Math.round(deck.current.to), Infinity), 140);
            }}
          >
            {window_.map(({ person, i }) => (
              <div
                key={person.login}
                className={styles.slot}
                data-i={i}
                data-offset={i - center}
                data-login={person.login}
                aria-hidden={Math.abs(i - center) > 2}
              >
                {i === armed ? (
                  <Card person={person} lang={lang} backOverride={back} onFlip={() => setBack(!back)} interactive3d lift={0.052} />
                ) : (
                  <button
                    type="button"
                    className={styles.neighbor}
                    tabIndex={Math.abs(i - center) > 2 ? -1 : 0}
                    aria-label={person.login}
                    onClick={() => aim(i)}
                  >
                    <ThemedCardFace person={person} lang={lang} festive={festive} />
                  </button>
                )}
                <span className={styles.depthScrim} aria-hidden />
              </div>
            ))}
          </div>

          <div className={styles.scrub}>
            <input
              type="range"
              aria-label={zh ? '浏览卡组' : 'Browse deck'}
              min="0"
              max={Math.max(0, count - 1)}
              value={index}
              disabled={count < 2}
              style={{ '--progress': count > 1 ? index / (count - 1) : 0 } as CSSProperties}
              onChange={(event) => aim(Number(event.target.value), 12)}
            />
            <output>
              {String(index + 1).padStart(3, '0')} / {String(count).padStart(3, '0')}
            </output>
          </div>

          <div className={styles.controls}>
            <div className={styles.group}>
              <button type="button" disabled={count < 2} onClick={() => step(-1)} aria-label={zh ? '上一张' : 'Previous card'}>
                <ChevronLeft aria-hidden size={16} strokeWidth={1.75} />
              </button>
              <button
                type="button"
                className={styles.flipButton}
                onClick={() => setBack(!back)}
                aria-pressed={back}
                aria-label={flipLabel}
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
              <button type="button" disabled={count < 2} onClick={() => step(1)} aria-label={zh ? '下一张' : 'Next card'}>
                <ChevronRight aria-hidden size={16} strokeWidth={1.75} />
              </button>
            </div>
            <div className={styles.controlPair}>
              <button type="button" className={styles.accent} disabled={count < 2} onClick={draw}>
                <Shuffle aria-hidden size={15} strokeWidth={1.75} />
                {zh ? '抽一张卡' : 'Draw a card'}
              </button>
              <Link prefetch={false} href={profilePath(lang, found[index].login)}>
                {zh ? '查看个人页' : 'Open profile'}
                <ArrowUpRight aria-hidden size={15} strokeWidth={1.75} />
              </Link>
            </div>
          </div>
        </section>
      ) : (
        <div className={styles.empty}>
          <p>{zh ? '没有匹配的贡献者' : 'No contributor matches'}</p>
          <button
            type="button"
            onClick={() =>
              refine(() => {
                setQuery('');
                setRole('All');
              })
            }
          >
            {zh ? '清空筛选' : 'Clear filters'}
          </button>
        </div>
      )}

      {count > 0 && (
        <>
          {festive && <PixelHatSprite />}
          <div ref={list} className={festive ? `${styles.roster} ${styles.winter}` : styles.roster}>
            {shown.map((p) => (
              <article key={p.login} data-login={p.login} data-appointed={p.role !== 'Contributor' || undefined}>
                {festive && (
                  <span className={`${styles.frost} ${FESTIVE_ONLY}`} aria-hidden>
                    <Snowflake strokeWidth={1} />
                  </span>
                )}
                <header>
                  <span className={styles.portrait}>
                    <img src={avatar(p)} alt="" loading="lazy" width="44" height="44" />
                    {festive && (
                      <svg className={`${styles.hat} ${FESTIVE_ONLY}`} viewBox="0 0 19 16" aria-hidden focusable="false">
                        <use href={`#${HAT_SYMBOL}`} />
                      </svg>
                    )}
                  </span>
                  <div>
                    <small>No. {p.serial}</small>
                    <strong>{p.login}</strong>
                  </div>
                  {p.role !== 'Contributor' && <em>{p.role}</em>}
                </header>
                {(p.focus || festive) && (
                  <div className={styles.titleRow}>
                    {p.focus && <p className={styles.title}>{p.focus}</p>}
                    {festive && <AnnualBadge annual={p.annual} lang={lang} />}
                  </div>
                )}
                <ul>
                  {p.latest.map((r) => (
                    <li key={r.id}>
                      <a href={evidenceUrl(r)} title={r.title}>
                        <code>{evidenceLabel(r)}</code>
                        <span>{r.title}</span>
                      </a>
                    </li>
                  ))}
                </ul>
                <footer>
                  <span>
                    {zh ? `${p.total} 次提交 · 自 ${p.since}` : `${p.total} ${p.total === 1 ? 'commit' : 'commits'} · since ${p.since}`}
                  </span>
                  <nav aria-label={p.login}>
                    <button type="button" onClick={() => showInDeck(p.login)}>
                      <Layers aria-hidden size={13} strokeWidth={1.75} />
                      {zh ? '在卡组查看' : 'View in deck'}
                    </button>
                    <Link prefetch={false} href={profilePath(lang, p.login)}>
                      {zh ? '详情' : 'Details'}
                      <ArrowUpRight aria-hidden size={13} strokeWidth={1.75} />
                    </Link>
                    <a href={'https://github.com/' + encodeURIComponent(p.login)}>GitHub</a>
                  </nav>
                </footer>
              </article>
            ))}
          </div>
          <nav className={styles.pager} aria-label={zh ? '名录分页' : 'Directory pages'}>
            <span>
              {zh
                ? `第 ${(page - 1) * PAGE_SIZE + 1}–${Math.min(page * PAGE_SIZE, count)} 位，共 ${count} 位${filtered ? '（已筛选）' : ''}`
                : `Showing ${(page - 1) * PAGE_SIZE + 1}–${Math.min(page * PAGE_SIZE, count)} of ${count}${filtered ? ' (filtered)' : ''}`}
            </span>
            {pages > 1 && (
              <div>
                <button type="button" disabled={page === 1} onClick={() => turnPage(page - 1)}>
                  <ChevronLeft aria-hidden size={15} strokeWidth={1.75} />
                  {zh ? '上一页' : 'Previous'}
                </button>
                {pageList(page, pages).map((n, i) =>
                  n ? (
                    <button
                      key={n}
                      type="button"
                      aria-current={n === page ? 'page' : undefined}
                      aria-label={zh ? `第 ${n} 页` : `Page ${n}`}
                      onClick={() => turnPage(n)}
                    >
                      {n}
                    </button>
                  ) : (
                    <span key={'gap' + i} aria-hidden>
                      …
                    </span>
                  ),
                )}
                <button type="button" disabled={page === pages} onClick={() => turnPage(page + 1)}>
                  {zh ? '下一页' : 'Next'}
                  <ChevronRight aria-hidden size={15} strokeWidth={1.75} />
                </button>
              </div>
            )}
          </nav>
        </>
      )}
    </>
  );
}
