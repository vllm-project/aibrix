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

// What the Christmas look adds to the 690x390 metal card. It is drawn with plain attributes inside the
// card's own SVG, because a saved card leaves the page's stylesheets and symbols behind.
import type { ReactNode } from 'react';
import { commitCount, type AnnualStats, type LanguageKey } from '../types';
import { HAT_SIZE, PixelHat } from './pixel-art';

/** Hides server-rendered decoration until the page knows that a visitor turned it off. */
export const FESTIVE_ONLY = 'festive-only';

const at = (r: number, angle: number) => `${(r * Math.cos(angle)).toFixed(2)} ${(r * Math.sin(angle)).toFixed(2)}`;

/** A six-armed snow crystal of radius `r` around the origin. */
function crystal(r: number) {
  let d = '';
  for (let i = 0; i < 6; i++) {
    const angle = (Math.PI / 3) * i - Math.PI / 2;
    d += `M0 0L${at(r, angle)}`;
    for (const [from, length] of [[0.42, 0.2], [0.62, 0.26], [0.82, 0.15]]) {
      const [x, y] = [r * from * Math.cos(angle), r * from * Math.sin(angle)];
      for (const side of [-1, 1]) {
        const turned = angle + (side * Math.PI) / 3;
        d += `M${x.toFixed(2)} ${y.toFixed(2)}l${at(r * length, turned)}`;
      }
    }
    d += `M${at(r * 0.24, angle)}L${at(r * 0.24, angle + Math.PI / 3)}`;
  }
  return d;
}

type Frost = { flake: string; opacity: number };

/** One crystal is a broad, faint stroke with a fine bright one inside it, like a frosted pane. */
function Flake({ x, y, r, turn, strength = 1, frost }: { x: number; y: number; r: number; turn: number; strength?: number; frost: Frost }) {
  const d = crystal(r);
  return (
    <g transform={`translate(${x} ${y}) rotate(${turn})`} opacity={frost.opacity * strength} fill="none" stroke={frost.flake} strokeLinecap="round" strokeLinejoin="round">
      <path d={d} strokeWidth={r * 0.085} strokeOpacity=".4" />
      <path d={d} strokeWidth={Math.max(0.9, r * 0.024)} />
    </g>
  );
}

/** Translucent snowflakes in the bare parts of the metal, drawn before any type so none of it is covered. */
export function CardFrost({ frost, back = false }: { frost: Frost; back?: boolean }) {
  return (
    <g className={FESTIVE_ONLY}>
      {/* This one lies under the small print in the corner, so it is only a breath on the metal. */}
      <Flake x={664} y={366} r={88} turn={12} strength={0.5} frost={frost} />
      {!back && (
        <>
          <Flake x={312} y={142} r={60} turn={-9} frost={frost} />
          <Flake x={214} y={176} r={15} turn={14} frost={frost} />
          <Flake x={372} y={52} r={13} turn={4} frost={frost} />
        </>
      )}
    </g>
  );
}

/**
 * A ring of small crystals and twigs just outside the seal, engraved the same way. The seal itself ends
 * at radius 118, so its own lines are never touched.
 */
export function WinterRing({ color, cut }: { color: string; cut: (draw: (ink: (color: string) => string) => ReactNode) => ReactNode }) {
  const R = 124.5;
  const marks: { d: string; width: number }[] = [];
  for (let i = 0; i < 8; i++) {
    const angle = (Math.PI / 4) * i + Math.PI / 8;
    const large = i % 2 === 0;
    const r = large ? 6 : 3.4;
    const [x, y] = [R * Math.cos(angle), R * Math.sin(angle)];
    let star = '';
    for (let k = 0; k < 3; k++) {
      const arm = angle + (Math.PI / 3) * k;
      const [dx, dy] = [r * Math.cos(arm), r * Math.sin(arm)];
      star += `M${(x - dx).toFixed(2)} ${(y - dy).toFixed(2)}L${(x + dx).toFixed(2)} ${(y + dy).toFixed(2)}`;
    }
    marks.push({ d: star, width: large ? 1.1 : 0.9 });
    const from = angle + (large ? 0.085 : 0.06);
    const to = angle + Math.PI / 4 - (large ? 0.06 : 0.085);
    let arc = `M${at(R, from)}A${R} ${R} 0 0 1 ${at(R, to)}`;
    for (const t of [0.3, 0.5, 0.7]) arc += `M${at(R, from + (to - from) * t)}L${at(R + 3.6, from + (to - from) * t + 0.03)}`;
    marks.push({ d: arc, width: 0.7 });
  }
  return (
    <g className={FESTIVE_ONLY}>
      {cut((ink) => marks.map(({ d, width }, i) => <path key={i} d={d} stroke={ink(color)} strokeWidth={width} />))}
    </g>
  );
}

/** The pixel hat on the upper right corner of a portrait at (x, y). */
export function CardHat({ x, y, size }: { x: number; y: number; size: number }) {
  const unit = 2.9;
  const left = x + size - HAT_SIZE.width * unit + 15;
  const top = y - HAT_SIZE.height * unit + 21;
  return (
    <g className={FESTIVE_ONLY} transform={`translate(${left} ${top}) scale(${unit})`} shapeRendering="crispEdges">
      <PixelHat />
    </g>
  );
}

const MARKS: Record<AnnualStats['icon'], string> = {
  snowflake:
    'M7 1.3v11.4M2.06 4.15l9.88 5.7M2.06 9.85l9.88-5.7M5.5 2.6 7 4l1.5-1.4M5.5 11.4 7 10l1.5 1.4',
  pine: 'M7 1.2 3.9 5.3h1.5L2.7 8.7h1.9l-2.2 2.7h9.2L9.4 8.7h1.9L8.6 5.3h1.5ZM7 11.4v1.7',
  sparkle: 'M7 1.2c.5 3.7 1.7 5.2 5.6 5.8C8.7 7.6 7.5 9.1 7 12.8 6.5 9.1 5.3 7.6 1.4 7 5.3 6.4 6.5 4.9 7 1.2Z',
};

/** The 14x14 line mark beside a badge. */
export function BadgeMark({ icon, color = 'currentColor' }: { icon: AnnualStats['icon']; color?: string }) {
  return <path d={MARKS[icon]} fill="none" stroke={color} strokeWidth="1.2" strokeLinecap="round" strokeLinejoin="round" />;
}

// Advance widths of IBM Plex Sans Medium in thousandths of an em. The card is also drawn where text
// cannot be measured, so the plate behind the badge is sized from these.
const WIDTHS = Object.fromEntries(
  Object.entries({
    240: " '", 265: 'ij', 286: 'l,', 340: 'f·', 365: 't', 383: 'r', 401: '-', 414: 'I', 490: 'zs', 512: 'cvLy', 535: 'xJg', 550: 'kae', 562: 'o', 575: 'FT',
    580: 'hnu', 592: 'bdpqZE', 599: 'S', 625: 'YPV', 637: 'CX', 658: 'RBAK', 684: 'DU', 709: 'GOQ', 714: 'HN', 799: 'w', 815: 'M', 882: 'm', 926: 'W',
  }).flatMap(([width, letters]) => Array.from(letters, (letter) => [letter, Number(width) / 1000])),
);
const measure = (text: string, size: number) => Array.from(text).reduce((sum, letter) => sum + (WIDTHS[letter] ?? 1), 0) * size;

export type PlateInk = { face: string; faceOpacity: number; edge: string; edgeOpacity: number; year: string; word: string; marks: Record<AnnualStats['icon'], string> };

/** The badge plate, in the quiet band between the title and the lower groove. */
export function AnnualPlate({ annual, lang, ink, mono }: { annual: AnnualStats; lang: LanguageKey; ink: PlateInk; mono: { fontFamily: string } }) {
  const word = commitCount(annual.count, lang);
  return (
    <g className={FESTIVE_ONLY} transform="translate(44 282.5)">
      <rect x=".4" y=".4" width={(measure(word, 11.5) + 71).toFixed(1)} height="24" rx="7" fill={ink.face} fillOpacity={ink.faceOpacity} stroke={ink.edge} strokeOpacity={ink.edgeOpacity} strokeWidth=".8" />
      <g transform="translate(8 5.4)">
        <BadgeMark icon={annual.icon} color={ink.marks[annual.icon]} />
      </g>
      <text x="28" y="16" style={mono} fontSize="9.5" letterSpacing=".5" fill={ink.year}>
        {annual.year}
      </text>
      <text x="60" y="16.5" fontSize="11.5" fontWeight="500" fill={ink.word}>
        {word}
      </text>
    </g>
  );
}
