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
import { Popover, PopoverClose, PopoverContent, PopoverTrigger } from 'fumadocs-ui/components/ui/popover';
import { Check, Monitor, Moon, Sun } from 'lucide-react';
import { useI18n } from 'fumadocs-ui/contexts/i18n';
import { useEffect, useState } from 'react';
import { flushSync } from 'react-dom';

const labels = {
  en: { choose: 'Choose a theme', system: 'System', light: 'Light', dark: 'Dark' },
  zh: { choose: '选择主题', system: '跟随系统', light: '浅色', dark: '深色' },
} as const;

const modes = ['system', 'light', 'dark'] as const;
const icons = { system: Monitor, light: Sun, dark: Moon };

export function ThemeSwitch({ className }: ThemeSwitchProps) {
  const { locale } = useI18n();
  const copy = locale === 'zh' ? labels.zh : labels.en;
  const { theme, resolvedTheme, setTheme } = useTheme();
  const [mounted, setMounted] = useState(false);
  const [iconKey, setIconKey] = useState(0);

  useEffect(() => setMounted(true), []);

  const Icon = theme === 'system' ? Monitor : resolvedTheme === 'dark' ? Moon : Sun;

  function select(next: typeof modes[number]) {
    if (theme === next) return;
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
    <Popover>
      <PopoverTrigger
        aria-label={copy.choose}
        className={['site-theme-toggle', className].filter(Boolean).join(' ')}
      >
        <span className={iconKey ? 'site-theme-toggle-icon is-swapping' : 'site-theme-toggle-icon'} key={iconKey}>
          {mounted && <Icon aria-hidden/>}
        </span>
      </PopoverTrigger>
      <PopoverContent align="end" aria-label={copy.choose} className="flex min-w-[180px] flex-col gap-0.5 p-1">
        <p className="p-2 text-xs font-medium text-fd-muted-foreground">{copy.choose}</p>
        {modes.map(mode => {
          const ModeIcon = icons[mode];
          return (
            <PopoverClose
              key={mode}
              aria-pressed={theme === mode}
              onClick={() => select(mode)}
              className="flex items-center gap-2 rounded-lg px-2 py-1.5 text-sm text-fd-muted-foreground hover:bg-fd-accent aria-pressed:bg-fd-accent aria-pressed:text-fd-foreground"
            >
              <ModeIcon aria-hidden size={16}/>
              {copy[mode]}
              {theme === mode && <Check aria-hidden size={15} className="ms-auto"/>}
            </PopoverClose>
          );
        })}
      </PopoverContent>
    </Popover>
  );
}
