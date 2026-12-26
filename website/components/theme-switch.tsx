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

'use client';

import type { ThemeSwitchProps } from 'fumadocs-ui/layouts/shared/slots/theme-switch';
import { useTheme } from 'fumadocs-ui/provider/base';
import { Moon, Sun } from 'lucide-react';
import { useI18n } from 'fumadocs-ui/contexts/i18n';
import { useEffect, useState } from 'react';
import { flushSync } from 'react-dom';

const labels = {
  en: { toDark: 'Switch to dark theme', toLight: 'Switch to light theme' },
  zh: { toDark: '切换到深色主题', toLight: '切换到浅色主题' },
} as const;

export function ThemeSwitch({ className }: ThemeSwitchProps) {
  const { locale } = useI18n();
  const copy = locale === 'zh' ? labels.zh : labels.en;
  const { resolvedTheme, setTheme } = useTheme();
  const [mounted, setMounted] = useState(false);
  const [iconKey, setIconKey] = useState(0);

  useEffect(() => setMounted(true), []);

  const isDark = mounted && resolvedTheme === 'dark';

  function toggle() {
    const next = isDark ? 'light' : 'dark';
    const reduce = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    const canReveal = !reduce && typeof document.startViewTransition === 'function';
    const apply = () => {
      flushSync(() => setTheme(next));
      setIconKey((value) => value + 1);
    };

    if (!canReveal) {
      apply();
      return;
    }

    const root = document.documentElement;
    root.dataset.siteVt = 'circle';
    const transition = document.startViewTransition(apply);
    transition.finished.finally(() => {
      delete root.dataset.siteVt;
    });
  }

  return (
    <button
      type="button"
      aria-label={isDark ? copy.toLight : copy.toDark}
      className={['site-theme-toggle', className].filter(Boolean).join(' ')}
      onClick={toggle}
    >
      <span className={iconKey ? 'site-theme-toggle-icon is-swapping' : 'site-theme-toggle-icon'} key={iconKey}>
        {mounted ? (isDark ? <Sun aria-hidden="true" /> : <Moon aria-hidden="true" />) : null}
      </span>
    </button>
  );
}
