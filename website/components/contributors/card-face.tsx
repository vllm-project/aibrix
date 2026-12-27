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

import { useId, useMemo, type ReactNode } from 'react';
import { Wordmark } from '../layout/wordmark';
import { contributorSeal, type SealInk } from './seal';
import { avatar, commitCount, evidenceLabel, type Contributor, type LanguageKey } from './types';
import { CardFrost, CardHat, AnnualPlate, WinterRing } from './festive/card-details';

// The identity block on the front: portrait, then number, name and title set close together.
const AVATAR = { x: 44, y: 98, size: 72, rx: 16 };
const SERIAL = { x: 44, y: 209, size: 15.5 };
const NAME = { x: 44, y: 248, size: 34 };
const TITLE = { x: 44, y: 272, size: 14 };

// The site's own type where the page provides it, and close relatives where the card stands alone.
const SANS = 'var(--font-sans, "IBM Plex Sans", system-ui, sans-serif)';
const MONO = 'var(--font-mono, "JetBrains Mono", ui-monospace, monospace)';

// Two castings of the same card. Light is iris porcelain over platinum; dark is obsidian with the
// iris glowing through it. On both, type and seal are cut into the metal in pewter silver rather than
// printed on it. Every color the card uses is named here.
const THEMES = {
  light: {
    metal: ['#f3f4fc', '#e5e8f7', '#f7f8fe', '#ced4ee', '#c4cce8'],
    pearl: ['#8d86e8', '#7ba6ea'],
    rim: { color: '#8492bc', opacity: 0.28 },
    cut: { shade: '#a4abcf', light: '#ffffff', lightOpacity: 0.9 },
    grid: { line: '#4c5fa8', strength: 0.34 },
    veil: { center: 0.4, middle: 0.26, saturate: 0.7 },
    glow: { color: '#ffffff', strength: 0.8 },
    engrave: { shade: '#3a4470', shadeOpacity: 0.3, lip: '#ffffff', lipOpacity: 0.95 },
    ink: { name: ['#1e2944', '#2c3858', '#1e2944'], text: '#1e2944', body: '#454f78', meta: '#58638c', faint: '#7b85a8', iris: '#4a5a9e' },
    seal: { main: ['#445382', '#6472a0'], second: '#8793b8', hash: '#4a5a9e', core: '#b59246', arcs: '#8088b8', face: '#30427a', faceOpacity: 0.04 },
    avatar: { mat: '#ffffff', matOpacity: 0.45, edge: '#263785', edgeOpacity: 0.14, shadow: '#1b2550', shadowOpacity: 0.22, blank: '#dfe3f3' },
    watermark: { color: '#263785', opacity: 0.08 },
    role: { silver: '#5d688f', gold: '#8f7744' },
    frost: { flake: '#5b7fd6', opacity: 0.34, ring: '#5f74b4' },
    badge: {
      face: '#f7fafc', faceOpacity: 0.86, edge: '#668e88', edgeOpacity: 0.46, year: '#53677c', word: '#1e2944',
      marks: { snowflake: '#3b6ea5', pine: '#2b6b5c', sparkle: '#9a7b3b' },
    },
  },
  dark: {
    metal: ['#11162a', '#18203c', '#121830', '#0d1226', '#0b0f1f'],
    pearl: ['#6f66f0', '#4f7fe0'],
    rim: { color: '#96a8d2', opacity: 0.18 },
    cut: { shade: '#05070f', light: '#3b4670', lightOpacity: 0.9 },
    grid: { line: '#8fa0ff', strength: 0.16 },
    veil: { center: 0.5, middle: 0.3, saturate: 0.85 },
    glow: { color: '#6f7fff', strength: 0.16 },
    engrave: { shade: '#03050c', shadeOpacity: 0.9, lip: '#c6d4f5', lipOpacity: 0.26 },
    ink: { name: ['#9aa5bd', '#b4bed4', '#8d99b3'], text: '#a9b3ca', body: '#7f8ba8', meta: '#6d7996', faint: '#6d7996', iris: '#7988ae' },
    seal: { main: ['#94a0bc', '#7583a3'], second: '#5e6b8c', hash: '#7988ae', core: '#b69a5e', arcs: '#465174', face: '#b0c2e8', faceOpacity: 0.055 },
    avatar: { mat: '#d2e0ff', matOpacity: 0.08, edge: '#d2e0ff', edgeOpacity: 0.22, shadow: '#000000', shadowOpacity: 0.5, blank: '#1f2947' },
    watermark: { color: '#94a0bc', opacity: 0.1 },
    role: { silver: '#8d99b3', gold: '#c9b58a' },
    frost: { flake: '#b9dcff', opacity: 0.32, ring: '#a9bdec' },
    badge: {
      face: '#182434', faceOpacity: 0.78, edge: '#94cac2', edgeOpacity: 0.34, year: '#8fa1be', word: '#dfe7f7',
      marks: { snowflake: '#8ebef5', pine: '#84d1be', sparkle: '#ddc282' },
    },
  },
} as const;

function CardFace({
  person: p,
  lang,
  back = false,
  theme,
  seal,
  festive = false,
}: {
  person: Contributor;
  lang: LanguageKey;
  back?: boolean;
  theme: keyof typeof THEMES;
  seal: ReturnType<typeof contributorSeal>;
  festive?: boolean;
}) {
  const id = useId().replace(/:/g, '');
  const zh = lang === 'zh';
  const title = commitCount(p.total, lang);
  const t = THEMES[theme];
  // Every card is cut alike. Only the label in the corner differs: pewter for a Contributor, a muted
  // champagne gold for an appointed role.
  const roleInk = p.role === 'Contributor' ? t.role.silver : t.role.gold;
  const shortSha = p.firstCommit.slice(0, 7);
  const role = p.role.toUpperCase();
  const url = (name: string) => `url(#${id}${name})`;
  const mono = { fontFamily: MONO };
  const paint: Record<SealInk, string> = {
    main: url('ink'),
    second: t.seal.second,
    hub: t.seal.second,
    hash: t.seal.hash,
    core: t.seal.core,
    aux: t.seal.arcs,
  };
  // Registration marks are scribed on the surface; everything else in the seal is cut into it.
  const scribed = seal.strokes.filter((stroke) => stroke.ink === 'aux');
  const engraved = seal.strokes.filter((stroke) => stroke.ink !== 'aux');
  // Engraving, lit from the upper left, drawn as three vector layers so every edge stays sharp at any
  // size: the shadowed upper wall of the cut, the lower lip that catches the light, then the cut itself.
  const cut = (draw: (ink: (color: string) => string, body: boolean) => ReactNode) => (
    <>
      <g transform="translate(-.2 -.85)" opacity={t.engrave.shadeOpacity}>
        {draw(() => t.engrave.shade, false)}
      </g>
      <g transform="translate(.2 .75)" opacity={t.engrave.lipOpacity}>
        {draw(() => t.engrave.lip, false)}
      </g>
      {draw((color) => color, true)}
    </>
  );
  // A groove cut into the metal: a dark line with the light catching its lower edge.
  const groove = (y: number) => (
    <>
      <path d={`M44 ${y}H646`} stroke={t.cut.shade} />
      <path d={`M44 ${y + 1}H646`} stroke={t.cut.light} strokeOpacity={t.cut.lightOpacity} />
    </>
  );
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 690 390"
      width="690"
      height="390"
      role="img"
      aria-label={
        back ? (zh ? '代表贡献' : 'Contribution highlights') : `${p.login} · ${title} · No. ${p.serial}`
      }
      style={{ display: 'block', width: '100%', height: '100%', fontFamily: SANS }}
      // Hinted glyph positions pile letters on top of each other where a card is scaled down in the deck.
      textRendering="geometricPrecision"
      fill={t.ink.text}
    >
      <defs>
        <clipPath id={id + 'card'}>
          <rect width="690" height="390" rx="17" />
        </clipPath>
        {/* Brushed metal: the tones run corner to corner. */}
        <linearGradient id={id + 'metal'} x1="0" y1="0" x2="1" y2="1">
          {[0, 0.28, 0.5, 0.78, 1].map((offset, i) => (
            <stop key={offset} offset={offset} stopColor={t.metal[i]} />
          ))}
        </linearGradient>
        {/* The iris painting lies under the metal like flowers under frosted glass: muted, and only where the mask lets it through. */}
        <radialGradient id={id + 'bloom'} gradientUnits="userSpaceOnUse" cx="560" cy="190" r="340">
          <stop stopColor="#fff" stopOpacity={t.veil.center} />
          <stop offset=".5" stopColor="#fff" stopOpacity={t.veil.middle} />
          <stop offset="1" stopColor="#fff" stopOpacity="0" />
        </radialGradient>
        <mask id={id + 'veil'}>
          <rect width="690" height="390" fill={url('bloom')} />
        </mask>
        {/* Muted, and turned a little towards blue so the leaves read as cool rather than yellow-green.
            Working in sRGB keeps the tint the same in the browser, the saved PNG and the share image. */}
        <filter id={id + 'mist'} colorInterpolationFilters="sRGB">
          <feColorMatrix type="saturate" values={String(t.veil.saturate)} />
          <feColorMatrix type="hueRotate" values="12" />
        </filter>
        {/* The name and number are brushed silver, a shade lighter through the middle of the letters. */}
        <linearGradient id={id + 'name'} x1="0" y1="0" x2="0" y2="1">
          <stop stopColor={t.ink.name[0]} />
          <stop offset=".5" stopColor={t.ink.name[1]} />
          <stop offset="1" stopColor={t.ink.name[2]} />
        </linearGradient>
        {!back && (
          <>
            <clipPath id={id + 'avatar'}>
              <rect x={AVATAR.x} y={AVATAR.y} width={AVATAR.size} height={AVATAR.size} rx={AVATAR.rx} />
            </clipPath>
            {/* A breath of iris: the pearl tint a cold metal takes on where the light turns. */}
            <radialGradient id={id + 'pearl'} cx=".8" cy=".42" r=".55">
              <stop stopColor={t.pearl[0]} stopOpacity=".2" />
              <stop offset=".45" stopColor={t.pearl[1]} stopOpacity=".1" />
              <stop offset="1" stopColor={t.pearl[1]} stopOpacity="0" />
            </radialGradient>
            <pattern id={id + 'grid'} width="26" height="26" patternUnits="userSpaceOnUse" x="13" y="13">
              <path d="M26 0H0V26" fill="none" stroke={t.grid.line} strokeWidth=".5" />
            </pattern>
            <radialGradient id={id + 'fade'} gradientUnits="userSpaceOnUse" cx="512" cy="190" r="250">
              <stop offset=".3" stopColor="#fff" stopOpacity={t.grid.strength} />
              <stop offset="1" stopColor="#fff" stopOpacity="0" />
            </radialGradient>
            <mask id={id + 'local'}>
              <rect width="690" height="390" fill={url('fade')} />
            </mask>
            <radialGradient id={id + 'glow'}>
              <stop offset=".2" stopColor={t.glow.color} stopOpacity={t.glow.strength} />
              <stop offset="1" stopColor={t.glow.color} stopOpacity="0" />
            </radialGradient>
            {/* The seal's main figure runs from deep to bright across its width. */}
            <linearGradient id={id + 'ink'} gradientUnits="userSpaceOnUse" x1="-106" y1="-106" x2="106" y2="106">
              <stop stopColor={t.seal.main[0]} />
              <stop offset="1" stopColor={t.seal.main[1]} />
            </linearGradient>
            <filter id={id + 'soft'} x="-30%" y="-30%" width="160%" height="170%">
              <feGaussianBlur stdDeviation="4" />
            </filter>
            {engraved.map((stroke, i) => (
              <path key={i} id={id + 'stroke' + i} d={stroke.d} />
            ))}
          </>
        )}
      </defs>
      <g clipPath={url('card')}>
        <rect width="690" height="390" fill={url('metal')} />
        <image
          href="/images/card-texture.webp"
          width="690"
          height="390"
          preserveAspectRatio="xMidYMid slice"
          mask={url('veil')}
          filter={url('mist')}
          opacity={back ? 0.45 : 1}
        />
        {!back && <rect width="690" height="390" fill={url('pearl')} />}
        {!back && <rect x="14" y="14" width="662" height="362" fill={url('grid')} mask={url('local')} />}
        {/* Inner hairline: a fine cut with its highlight, set in from the rim. */}
        <rect x="13.5" y="13.5" width="663" height="363" rx="9" fill="none" stroke={t.cut.shade} strokeWidth=".75" />
        <rect
          x="14.5"
          y="14.5"
          width="661"
          height="361"
          rx="8"
          fill="none"
          stroke={t.cut.light}
          strokeWidth=".75"
          strokeOpacity={t.cut.lightOpacity}
        />
        {festive && <CardFrost frost={t.frost} back={back} />}
        <Wordmark x="44" y="24" width="124" height="33" aria-hidden="true"
          fill={theme === 'dark' ? '#f7faff' : '#0a1730'}
          accent={theme === 'dark' ? '#158aff' : '#085ef2'} />
        {back && (
          // The contributor's own seal shows through from the front, mirrored and barely there. It fits
          // between the two grooves, so the header and footer stay clear.
          <g
            transform="translate(546 224.5) scale(-0.85 0.85)"
            fill="none"
            strokeLinejoin="round"
            strokeLinecap="round"
            stroke={t.watermark.color}
            opacity={t.watermark.opacity}
          >
            {engraved.map((stroke, i) => (
              <path key={i} d={stroke.d} strokeWidth={stroke.width} />
            ))}
          </g>
        )}
        {back ? (
          <>
            {groove(131)}
            {groove(318)}
            {cut((ink) => (
              <>
            <text x="646" y="50" textAnchor="end" fontSize="13.5" fill={ink(t.ink.faint)}>
              No.
              <tspan dx="3" fontWeight="600" letterSpacing="1" fill={ink(url('name'))} style={{ fontVariantNumeric: 'tabular-nums' }}>
                {p.serial}
              </tspan>
            </text>
            <rect x="44" y="108.5" width="13" height="3.5" rx="1" fill={ink(t.ink.iris)} />
            <text x="65" y="116" fontSize="16" fontWeight="600" letterSpacing="-.2" fill={ink(t.ink.text)}>
              {zh ? '贡献记录' : 'Contributions'}
            </text>
            {p.highlights.map((r, i) => (
              <g key={r.id}>
                <text x="44" y={163 + 36 * i} style={mono} fontSize="12" fill={ink(t.ink.meta)}>
                  {evidenceLabel(r)}
                </text>
                <svg x="143" y={141 + 36 * i} width="503" height="34" overflow="hidden">
                  <text y="22" fontSize="14" fill={ink(t.ink.text)}>
                    {r.title.length > 66 ? r.title.slice(0, 65) + '…' : r.title}
                  </text>
                </svg>
              </g>
            ))}
            {p.total > p.highlights.length && (
              <text x="44" y="304" fontSize="13" fill={ink(t.ink.body)}>
                {zh ? `还有 ${p.total - p.highlights.length} 次提交` : `${p.total - p.highlights.length} more`}
              </text>
            )}
            <text x="44" y="348" fontSize="11" style={mono} letterSpacing=".3" fill={ink(t.ink.meta)}>
              github.com/vllm-project/aibrix · @{p.login}
            </text>
            <text x="646" y="348" textAnchor="end" style={mono} letterSpacing="1" fontSize="11" fill={ink(t.ink.meta)}>
              AIBRIX / 2026
            </text>
            </>
            ))}
          </>
        ) : (
          <>
            {groove(318)}
            {cut((ink) => (
              <>
              {/* The color bar closes the line at the right margin, so its gap to the role never depends on the font. */}
              <rect x="633" y="43.5" width="13" height="3.5" rx="1" fill={ink(roleInk)} />
              <text x="624" y="49.5" textAnchor="end" style={mono} fontWeight="500" fontSize="10.5" fill={ink(roleInk)}>
                {role}
              </text>
              {/* The number is set in the text face, whose plain zero reads as a nameplate rather than as code. */}
              <text x={SERIAL.x} y={SERIAL.y} fontSize={SERIAL.size} fill={ink(t.ink.faint)}>
                No.
                <tspan dx="3" fontWeight="600" letterSpacing="1.2" fill={ink(url('name'))} style={{ fontVariantNumeric: 'tabular-nums' }}>
                  {p.serial}
                </tspan>
              </text>
              {/* The name shrinks to stay left of the seal. */}
              <text
                x={NAME.x}
                y={NAME.y}
                fontWeight="600"
                letterSpacing="-.018em"
                fontSize={Math.min(NAME.size, 540 / p.login.length)}
                fill={ink(url('name'))}
              >
                {p.login}
              </text>
              <text x={TITLE.x} y={TITLE.y} fontSize={TITLE.size} letterSpacing=".1" fill={ink(t.ink.body)}>
                {title}
              </text>
              <text x="44" y="348" style={mono} fontSize="11" letterSpacing=".3" fill={ink(t.ink.meta)}>
                {zh ? '首次提交' : 'Since'} {p.since}
              </text>
              <text x="646" y="348" textAnchor="end" fill={ink(t.ink.meta)} style={mono} letterSpacing="1" fontSize="11">
                {`${shortSha} · AIBRIX / 2026`}
              </text>
              </>
            ))}
            {festive && <AnnualPlate annual={p.annual} lang={lang} ink={t.badge} mono={mono} />}
            {/* The portrait is set into the card: a soft shadow beneath it, a translucent mat around it and a faint inner edge. */}
            <rect
              x={AVATAR.x}
              y={AVATAR.y + 3}
              width={AVATAR.size}
              height={AVATAR.size}
              rx={AVATAR.rx}
              fill={t.avatar.shadow}
              opacity={t.avatar.shadowOpacity}
              filter={url('soft')}
            />
            <rect
              x={AVATAR.x - 2.5}
              y={AVATAR.y - 2.5}
              width={AVATAR.size + 5}
              height={AVATAR.size + 5}
              rx={AVATAR.rx + 2.5}
              fill={t.avatar.mat}
              fillOpacity={t.avatar.matOpacity}
            />
            <rect x={AVATAR.x} y={AVATAR.y} width={AVATAR.size} height={AVATAR.size} rx={AVATAR.rx} fill={t.avatar.blank} />
            <image
              href={avatar(p)}
              x={AVATAR.x}
              y={AVATAR.y}
              width={AVATAR.size}
              height={AVATAR.size}
              clipPath={url('avatar')}
            />
            <rect
              x={AVATAR.x + 0.375}
              y={AVATAR.y + 0.375}
              width={AVATAR.size - 0.75}
              height={AVATAR.size - 0.75}
              rx={AVATAR.rx - 0.375}
              fill="none"
              stroke={t.avatar.edge}
              strokeOpacity={t.avatar.edgeOpacity}
              strokeWidth=".75"
            />
            {festive && <CardHat x={AVATAR.x} y={AVATAR.y} size={AVATAR.size} />}
            <g transform="translate(512 190)" fill="none" strokeLinejoin="round" strokeLinecap="round">
              <title>{shortSha}</title>
              {/* The seal rests in a pool of light. */}
              <circle r="132" fill={url('glow')} />
              {festive && <WinterRing color={t.frost.ring} cut={cut} />}
              {scribed.map((stroke, i) => (
                <path key={i} d={stroke.d} stroke={paint.aux} strokeWidth={stroke.width} />
              ))}
              {/* One cut for the whole seal. Closed faces are frosted, so the figure reads as a relief
                  etched into the metal rather than as an outline drawn on it. */}
              {cut((ink, body) => (
                <>
                  {body &&
                    engraved.map(
                      (stroke, i) =>
                        stroke.face && (
                          <use key={i} href={'#' + id + 'stroke' + i} fill={t.seal.face} fillOpacity={t.seal.faceOpacity} fillRule="evenodd" />
                        ),
                    )}
                  {engraved.map((stroke, i) => (
                    <use key={i} href={'#' + id + 'stroke' + i} stroke={ink(paint[stroke.ink])} strokeWidth={stroke.width} />
                  ))}
                  {seal.dots.map((dot, i) => (
                    <circle key={i} cx={dot.x} cy={dot.y} r={dot.r} fill={ink(paint[dot.ink])} />
                  ))}
                </>
              ))}
            </g>
          </>
        )}
      </g>
      {/* The edge is one even hairline all the way round, with no bright corner. */}
      <rect
        x=".5"
        y=".5"
        width="689"
        height="389"
        rx="16.5"
        fill="none"
        stroke={t.rim.color}
        strokeOpacity={t.rim.opacity}
      />
    </svg>
  );
}

/** Both castings of a face; the page's theme decides which one shows. */
export function ThemedCardFace(props: { person: Contributor; lang: LanguageKey; back?: boolean; festive?: boolean }) {
  const sha = props.person.firstCommit;
  const seal = useMemo(() => contributorSeal(sha), [sha]);
  return (
    <>
      {(['light', 'dark'] as const).map((theme) => (
        <span key={theme} className={`contributor-card-${theme}`}>
          <CardFace {...props} seal={seal} theme={theme} />
        </span>
      ))}
    </>
  );
}
