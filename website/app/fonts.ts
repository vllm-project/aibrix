/*
 * Copyright (c) 2026 OceanBase.
 * Adapted from oceanbase/powercontext for AIBrix navigation and typography.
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

import localFont from 'next/font/local';

// Sunbeam type: Fraunces for page and section titles, IBM Plex Sans for
// text, JetBrains Mono for code. Vendored files keep builds independent of Google Fonts.
const display = localFont({
  src: './fonts/fraunces/fraunces.woff2',
  weight: '100 900',
  style: 'normal',
  adjustFontFallback: 'Times New Roman',
  variable: '--font-latin-display',
  display: 'swap',
});

const sans = localFont({
  src: './fonts/ibm-plex/ibm-plex-sans.woff2',
  weight: '400 600',
  style: 'normal',
  variable: '--font-latin-sans',
  display: 'swap',
});

const mono = localFont({
  src: './fonts/jetbrains-mono/jetbrains-mono.woff2',
  weight: '400 500',
  style: 'normal',
  variable: '--font-latin-mono',
  display: 'swap',
});

export const fontVariables = [display.variable, sans.variable, mono.variable].join(' ');
