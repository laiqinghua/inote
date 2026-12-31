import type { IconName } from '../lib/icons';

export type ThemePref = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';

const STORAGE_KEY = 'inote.theme';
const VALID: ThemePref[] = ['system', 'light', 'dark'];
const ORDER: ThemePref[] = ['system', 'light', 'dark'];

export const THEME_LABELS: Record<ThemePref, string> = { system: '跟随系统', light: '浅色', dark: '深色' };
export const THEME_ICONS: Record<ThemePref, IconName> = { system: 'monitor', light: 'sun', dark: 'moon' };

const listeners = new Set<() => void>();
const media = typeof window !== 'undefined' && typeof window.matchMedia === 'function'
  ? window.matchMedia('(prefers-color-scheme: dark)')
  : null;

function readPref(): ThemePref {
  try {
    const stored = localStorage.getItem(STORAGE_KEY);
    if (stored && (VALID as string[]).includes(stored)) return stored as ThemePref;
  } catch {
    // Storage can be unavailable in private modes; fall back to system.
  }
  return 'system';
}

let currentPref: ThemePref = readPref();
let mediaBound = false;

export function getThemePref(): ThemePref {
  return currentPref;
}

export function getResolvedTheme(): ResolvedTheme {
  if (currentPref === 'dark') return 'dark';
  if (currentPref === 'light') return 'light';
  return media?.matches ? 'dark' : 'light';
}

export function applyTheme(): void {
  if (typeof document === 'undefined') return;
  const resolved = getResolvedTheme();
  const root = document.documentElement;
  root.dataset.theme = resolved;
  root.dataset.themePref = currentPref;
  root.style.colorScheme = resolved;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', resolved === 'dark' ? '#131210' : '#f7f4ec');
}

function notify(): void {
  for (const listener of listeners) listener();
}

export function setThemePref(pref: ThemePref): void {
  if (!VALID.includes(pref)) return;
  currentPref = pref;
  try {
    localStorage.setItem(STORAGE_KEY, pref);
  } catch {
    // Non-fatal: preference simply won't persist.
  }
  applyTheme();
  notify();
}

/** Cycles 跟随系统 → 浅色 → 深色 → 跟随系统. */
export function cycleTheme(): ThemePref {
  const next = ORDER[(ORDER.indexOf(currentPref) + 1) % ORDER.length];
  setThemePref(next);
  return next;
}

export function onThemeChange(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** Applies the stored preference and starts listening for OS theme changes. */
export function initTheme(): void {
  applyTheme();
  if (media && !mediaBound) {
    mediaBound = true;
    const handleChange = () => {
      if (currentPref !== 'system') return;
      applyTheme();
      notify();
    };
    if (typeof media.addEventListener === 'function') media.addEventListener('change', handleChange);
    else if (typeof media.addListener === 'function') media.addListener(handleChange);
  }
}
