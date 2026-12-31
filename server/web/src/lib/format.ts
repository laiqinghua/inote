import { truncateChars } from './draft';

export const UNTITLED = '未命名笔记';

export function displayTitle(title: string | null | undefined): string {
  const trimmed = (title ?? '').trim();
  return trimmed.length > 0 ? trimmed : UNTITLED;
}

function pad2(n: number): string {
  return n < 10 ? `0${n}` : String(n);
}

function parseDate(value: string | Date): Date | null {
  if (value instanceof Date) return Number.isNaN(value.getTime()) ? null : value;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? null : d;
}

export function formatClock(value: string | Date): string {
  const d = parseDate(value);
  if (!d) return '';
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

/** Local `YYYY-MM-DD HH:mm`. */
export function formatYMDHM(value: string | Date): string {
  const d = parseDate(value);
  if (!d) return '';
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

/** Friendly local timestamp for dialogs, e.g. `12月30日 14:05` (with year when different from `now`). */
export function formatDateTimeCN(value: string | Date | null | undefined, now: Date = new Date()): string {
  if (!value) return '';
  const d = parseDate(value);
  if (!d) return '';
  const md = `${d.getMonth() + 1}月${d.getDate()}日 ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  return d.getFullYear() === now.getFullYear() ? md : `${d.getFullYear()}年${md}`;
}

function startOfDay(d: Date): number {
  return new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
}

export function formatRelativeTime(value: string | Date, now: Date = new Date()): string {
  const d = parseDate(value);
  if (!d) return '';
  const diffMs = now.getTime() - d.getTime();
  if (diffMs < 0) return '刚刚';
  if (diffMs < 60_000) return '刚刚';
  if (diffMs < 3_600_000) return `${Math.floor(diffMs / 60_000)} 分钟前`;
  const dayDiff = Math.round((startOfDay(now) - startOfDay(d)) / 86_400_000);
  if (dayDiff === 0) return `今天 ${formatClock(d)}`;
  if (dayDiff === 1) return `昨天 ${formatClock(d)}`;
  if (d.getFullYear() === now.getFullYear()) return `${d.getMonth() + 1}月${d.getDate()}日`;
  return `${d.getFullYear()}年${d.getMonth() + 1}月${d.getDate()}日`;
}

/** Compact stamp for the save indicator: `HH:mm` today, otherwise `M月D日 HH:mm`. */
export function formatSavedStamp(value: string | Date, now: Date = new Date()): string {
  const d = parseDate(value);
  if (!d) return '';
  if (startOfDay(d) === startOfDay(now)) return formatClock(d);
  if (d.getFullYear() === now.getFullYear()) return `${d.getMonth() + 1}月${d.getDate()}日 ${formatClock(d)}`;
  return `${d.getFullYear()}年${d.getMonth() + 1}月${d.getDate()}日 ${formatClock(d)}`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let value = bytes;
  let i = 0;
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024;
    i++;
  }
  if (i === 0) return `${Math.round(value)} B`;
  return `${value >= 100 ? Math.round(value) : value.toFixed(1)} ${units[i]}`;
}

export function formatIntervalSeconds(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return '未设置';
  const day = 86400;
  const hour = 3600;
  const minute = 60;
  if (seconds >= day) {
    const days = Math.floor(seconds / day);
    const hours = Math.floor((seconds % day) / hour);
    return hours > 0 ? `每 ${days} 天 ${hours} 小时` : `每 ${days} 天`;
  }
  if (seconds >= hour) {
    const hours = Math.floor(seconds / hour);
    const minutes = Math.floor((seconds % hour) / minute);
    return minutes > 0 ? `每 ${hours} 小时 ${minutes} 分钟` : `每 ${hours} 小时`;
  }
  if (seconds >= minute) {
    const minutes = Math.floor(seconds / minute);
    const rest = Math.floor(seconds % minute);
    return rest > 0 ? `每 ${minutes} 分 ${rest} 秒` : `每 ${minutes} 分钟`;
  }
  return `每 ${Math.round(seconds)} 秒`;
}

export function formatDuration(startIso: string, endIso: string | null | undefined): string {
  if (!endIso) return '';
  const start = parseDate(startIso);
  const end = parseDate(endIso);
  if (!start || !end) return '';
  const ms = Math.max(0, end.getTime() - start.getTime());
  if (ms < 60_000) {
    const sec = ms / 1000;
    return `${sec >= 10 ? Math.round(sec) : sec.toFixed(1)} 秒`;
  }
  const totalSec = Math.round(ms / 1000);
  const minutes = Math.floor(totalSec / 60);
  const rest = totalSec % 60;
  return rest > 0 ? `${minutes} 分 ${rest} 秒` : `${minutes} 分钟`;
}

export function formatRetention(retention: { daily: number; weekly: number; monthly: number }): string {
  const parts: string[] = [];
  if (retention.daily > 0) parts.push(`每日 ${retention.daily} 份`);
  if (retention.weekly > 0) parts.push(`每周 ${retention.weekly} 份`);
  if (retention.monthly > 0) parts.push(`每月 ${retention.monthly} 份`);
  return parts.length > 0 ? parts.join(' · ') : '仅保留最新一份';
}

export function utf8ByteLength(value: string): number {
  if (typeof TextEncoder !== 'undefined') return new TextEncoder().encode(value).length;
  // Fallback for exotic runtimes without TextEncoder.
  let bytes = 0;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 0x80) bytes += 1;
    else if (code < 0x800) bytes += 2;
    else if (code >= 0xd800 && code <= 0xdbff) {
      bytes += 4;
      i++;
    } else bytes += 3;
  }
  return bytes;
}

/** Rough plain-text rendering of Markdown for list snippets and previews. */
export function stripMarkdown(markdown: string): string {
  let s = markdown.replace(/\r\n?/g, '\n');
  // Fenced code block markers; keep the code text but drop the fences / info string.
  s = s.replace(/^\s{0,3}(```|~~~).*$/gm, ' ');
  s = s.replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1');
  s = s.replace(/\[([^\]]*)\]\([^)]*\)/g, '$1');
  s = s.replace(/\[([^\]]*)\]\[[^\]]*\]/g, '$1');
  s = s.replace(/^\s{0,3}#{1,6}\s+/gm, '');
  s = s.replace(/^\s{0,3}>\s?/gm, '');
  s = s.replace(/^\s{0,3}([-*+]|\d{1,9}[.)])\s+(\[[ xX]\]\s+)?/gm, '');
  s = s.replace(/^\s{0,3}([-*_])(\s*\1){2,}\s*$/gm, ' ');
  s = s.replace(/^\s{0,3}\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/gm, ' ');
  s = s.replace(/\|/g, ' ');
  s = s.replace(/`{1,3}([^`]*)`{1,3}/g, '$1');
  s = s.replace(/(\*\*|__|~~)(.+?)\1/g, '$2');
  s = s.replace(/(^|[^\w*])[*_]([^*_\n]+)[*_](?=[^\w*]|$)/g, '$1$2');
  s = s.replace(/<[^>]+>/g, ' ');
  s = s.replace(/[ \t\f\v]+/g, ' ').replace(/\s*\n\s*/g, ' ').trim();
  return s;
}

export function makeSnippet(body: string, maxLen = 120): string {
  const text = stripMarkdown(body);
  if (text.length === 0) return '';
  const chars = Array.from(text);
  if (chars.length <= maxLen) return text;
  return `${chars.slice(0, maxLen).join('').trimEnd()}…`;
}

export function ellipsizeMiddle(value: string, maxLen: number): string {
  const chars = Array.from(value);
  if (chars.length <= maxLen) return value;
  const keep = Math.max(0, maxLen - 1);
  return `${truncateChars(value, keep)}…`;
}
