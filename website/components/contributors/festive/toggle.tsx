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

import { Snowflake } from 'lucide-react';
import type { LanguageKey as Language } from '../types';
import styles from './festive.module.css';
import { setFestive, useFestive } from './use-festive';

const labels = {
  en: { on: 'Disable Christmas mode', off: 'Enable Christmas mode' },
  zh: { on: '关闭圣诞模式', off: '开启圣诞模式' },
} as const;

/**
 * The switch for the Christmas look, the size and shape of the theme control beside it. `floating` is
 * the copy at the top of the page for narrow screens, where the header folds its controls into a menu.
 */
export function FestiveToggle({ lang, floating = false }: { lang: Language; floating?: boolean }) {
  const on = useFestive();
  const label = labels[lang][on ? 'on' : 'off'];
  return (
    <span className={floating ? `${styles.toggleWrap} ${styles.floating}` : styles.toggleWrap}>
      <button type="button" className={`site-theme-toggle ${styles.toggle}`} data-on={on} aria-label={label} onClick={() => setFestive(!on)}>
        <Snowflake aria-hidden="true" size={16} strokeWidth={1.75} />
      </button>
      <span className={styles.tooltip} aria-hidden="true">
        {label}
      </span>
    </span>
  );
}
