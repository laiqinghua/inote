import { describe, expect, it } from 'vitest';
import { charLength, cloneDraft, conflictCopyTitle, draftEquals, draftFromNote, truncateChars, type Draft } from './draft';

describe('draft helpers', () => {
  it('copies tags so drafts never alias note arrays', () => {
    const note = { title: 't', body: 'b', folder: 'f', tags: ['a', 'b'] };
    const draft = draftFromNote(note);
    draft.tags.push('c');
    expect(note.tags).toEqual(['a', 'b']);

    const clone = cloneDraft(draft);
    clone.tags.push('d');
    expect(draft.tags).toEqual(['a', 'b', 'c']);
  });

  it('compares drafts field by field including tag order', () => {
    const base: Draft = { title: '标题', body: '正文', folder: 'work', tags: ['a', 'b'] };
    expect(draftEquals(base, cloneDraft(base))).toBe(true);
    expect(draftEquals(base, { ...base, title: '标题 ' })).toBe(false);
    expect(draftEquals(base, { ...base, body: '' })).toBe(false);
    expect(draftEquals(base, { ...base, folder: '' })).toBe(false);
    expect(draftEquals(base, { ...base, tags: ['a'] })).toBe(false);
    expect(draftEquals(base, { ...base, tags: ['b', 'a'] })).toBe(false);
  });

  it('counts and truncates by Unicode code points', () => {
    expect(charLength('你好a')).toBe(3);
    expect(charLength('😀😀')).toBe(2);
    expect(truncateChars('😀😀😀', 2)).toBe('😀😀');
    expect(truncateChars('abc', 5)).toBe('abc');
  });
});

describe('conflictCopyTitle', () => {
  const at = new Date(2026, 11, 30, 14, 5); // local time → 2026-12-30 14:05

  it('appends the copy marker to the original title', () => {
    expect(conflictCopyTitle('读书笔记', at)).toBe('读书笔记（冲突副本 2026-12-30 14:05）');
  });

  it('trims the original title before composing', () => {
    expect(conflictCopyTitle('  读书笔记  ', at)).toBe('读书笔记（冲突副本 2026-12-30 14:05）');
  });

  it('falls back to 未命名笔记 when the title is empty or whitespace', () => {
    expect(conflictCopyTitle('', at)).toBe('未命名笔记（冲突副本 2026-12-30 14:05）');
    expect(conflictCopyTitle('   \n\t ', at)).toBe('未命名笔记（冲突副本 2026-12-30 14:05）');
  });

  it('never exceeds 512 characters and keeps the suffix intact', () => {
    const long = '长'.repeat(600);
    const title = conflictCopyTitle(long, at);
    expect(charLength(title)).toBe(512);
    expect(title.endsWith('（冲突副本 2026-12-30 14:05）')).toBe(true);
    expect(title.startsWith('长'.repeat(10))).toBe(true);
  });

  it('respects a custom maximum length (e.g. server limit from /meta)', () => {
    const suffix = '（冲突副本 2026-12-30 14:05）';
    const title = conflictCopyTitle('很长的标题'.repeat(20), at, 40);
    expect(charLength(title)).toBeLessThanOrEqual(40);
    expect(title.endsWith(suffix)).toBe(true);
    expect(charLength(title)).toBe(40);
  });
});
