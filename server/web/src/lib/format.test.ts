import { describe, expect, it } from 'vitest';
import {
  displayTitle,
  ellipsizeMiddle,
  formatBytes,
  formatClock,
  formatDateTimeCN,
  formatDuration,
  formatIntervalSeconds,
  formatRelativeTime,
  formatRetention,
  formatSavedStamp,
  formatYMDHM,
  makeSnippet,
  stripMarkdown,
  UNTITLED,
} from './format';

describe('displayTitle', () => {
  it('falls back to 未命名笔记 for empty or blank titles', () => {
    expect(displayTitle('')).toBe(UNTITLED);
    expect(displayTitle('   ')).toBe(UNTITLED);
    expect(displayTitle(null)).toBe(UNTITLED);
    expect(displayTitle('  我的标题 ')).toBe('我的标题');
  });
});

describe('date & time formatting', () => {
  const d = new Date(2026, 11, 30, 9, 7); // 2026-12-30 09:07 local

  it('formats clock, YMDHM and CN timestamps in local time', () => {
    expect(formatClock(d)).toBe('09:07');
    expect(formatYMDHM(d)).toBe('2026-12-30 09:07');
    expect(formatDateTimeCN(d, d)).toBe('12月30日 09:07');
    expect(formatDateTimeCN(new Date(2025, 0, 2, 3, 4), d)).toBe('2025年1月2日 03:04');
    expect(formatDateTimeCN(null, d)).toBe('');
  });

  it('formats the compact save stamp relative to today', () => {
    expect(formatSavedStamp(d, new Date(2026, 11, 30, 18, 0))).toBe('09:07');
    expect(formatSavedStamp(d, new Date(2026, 11, 29, 18, 0))).toBe('12月30日 09:07');
    expect(formatSavedStamp(new Date(2025, 11, 30, 9, 7), d)).toBe('2025年12月30日 09:07');
    expect(formatSavedStamp('not a date', d)).toBe('');
  });

  it('formats relative times for lists', () => {
    const now = new Date(2026, 11, 30, 18, 0);
    expect(formatRelativeTime(new Date(now.getTime() - 20_000), now)).toBe('刚刚');
    expect(formatRelativeTime(new Date(now.getTime() - 5 * 60_000), now)).toBe('5 分钟前');
    expect(formatRelativeTime(new Date(2026, 11, 30, 9, 7), now)).toBe('今天 09:07');
    expect(formatRelativeTime(new Date(2026, 11, 29, 22, 30), now)).toBe('昨天 22:30');
    expect(formatRelativeTime(new Date(2026, 5, 1, 8, 0), now)).toBe('6月1日');
    expect(formatRelativeTime(new Date(2024, 5, 1, 8, 0), now)).toBe('2024年6月1日');
    expect(formatRelativeTime('nope', now)).toBe('');
  });
});

describe('formatBytes / intervals / retention / duration', () => {
  it('formats byte sizes', () => {
    expect(formatBytes(0)).toBe('0 B');
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(1024)).toBe('1.0 KB');
    expect(formatBytes(1536)).toBe('1.5 KB');
    expect(formatBytes(100 * 1024)).toBe('100 KB');
    expect(formatBytes(1024 * 1024)).toBe('1.0 MB');
  });

  it('formats backup intervals', () => {
    expect(formatIntervalSeconds(86400)).toBe('每 1 天');
    expect(formatIntervalSeconds(90000)).toBe('每 1 天 1 小时');
    expect(formatIntervalSeconds(3600)).toBe('每 1 小时');
    expect(formatIntervalSeconds(5400)).toBe('每 1 小时 30 分钟');
    expect(formatIntervalSeconds(90)).toBe('每 1 分 30 秒');
    expect(formatIntervalSeconds(45)).toBe('每 45 秒');
    expect(formatIntervalSeconds(0)).toBe('未设置');
  });

  it('formats retention', () => {
    expect(formatRetention({ daily: 7, weekly: 4, monthly: 6 })).toBe('每日 7 份 · 每周 4 份 · 每月 6 份');
    expect(formatRetention({ daily: 0, weekly: 0, monthly: 0 })).toBe('仅保留最新一份');
  });

  it('formats durations between ISO timestamps', () => {
    expect(formatDuration('2026-12-30T08:00:00.000Z', null)).toBe('');
    expect(formatDuration('2026-12-30T08:00:00.000Z', '2026-12-30T08:00:03.120Z')).toBe('3.1 秒');
    expect(formatDuration('2026-12-30T08:00:00.000Z', '2026-12-30T08:01:00.000Z')).toBe('1 分钟');
    expect(formatDuration('2026-12-30T08:00:00.000Z', '2026-12-30T08:01:30.000Z')).toBe('1 分 30 秒');
  });
});

describe('markdown stripping & snippets', () => {
  it('strips common Markdown syntax into readable plain text', () => {
    const md = [
      '# 标题',
      '',
      '> 引用一句',
      '',
      '- [x] 完成',
      '- 普通条目',
      '',
      '**加粗** 和 [链接](https://example.com) 与 `代码`',
      '',
      '| a | b |',
      '| --- | --- |',
      '| 1 | 2 |',
    ].join('\n');
    expect(stripMarkdown(md)).toBe('标题 引用一句 完成 普通条目 加粗 和 链接 与 代码 a b 1 2');
  });

  it('keeps fenced code text but drops the fences', () => {
    expect(stripMarkdown('```ts\nconst a = 1;\n```')).toBe('const a = 1;');
  });

  it('builds truncated snippets with an ellipsis', () => {
    expect(makeSnippet('# 标题\n\n正文内容')).toBe('标题 正文内容');
    expect(makeSnippet('   ')).toBe('');
    const long = makeSnippet('字'.repeat(200), 120);
    expect(Array.from(long)).toHaveLength(121);
    expect(long.endsWith('…')).toBe(true);
  });

  it('ellipsizes long strings in the middle-friendly way', () => {
    expect(ellipsizeMiddle('short', 10)).toBe('short');
    expect(ellipsizeMiddle('abcdefghij', 6)).toBe('abcde…');
  });
});
