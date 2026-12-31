import { formatYMDHM, UNTITLED } from './format';
import type { Note } from './types';

/** The editable fields of a note. Tags are always a copy so mutating a draft never touches the server snapshot. */
export interface Draft {
  title: string;
  body: string;
  folder: string;
  tags: string[];
}

export function draftFromNote(note: Pick<Note, 'title' | 'body' | 'folder' | 'tags'>): Draft {
  return {
    title: note.title,
    body: note.body,
    folder: note.folder,
    tags: [...note.tags],
  };
}

export function cloneDraft(draft: Draft): Draft {
  return { title: draft.title, body: draft.body, folder: draft.folder, tags: [...draft.tags] };
}

export function draftEquals(a: Draft, b: Draft): boolean {
  if (a.title !== b.title || a.body !== b.body || a.folder !== b.folder) return false;
  if (a.tags.length !== b.tags.length) return false;
  for (let i = 0; i < a.tags.length; i++) {
    if (a.tags[i] !== b.tags[i]) return false;
  }
  return true;
}

/** Character count using Unicode code points (how the server counts title/tag lengths). */
export function charLength(value: string): number {
  return Array.from(value).length;
}

/** Truncates to at most `max` Unicode code points. */
export function truncateChars(value: string, max: number): string {
  const chars = Array.from(value);
  if (chars.length <= max) return value;
  return chars.slice(0, Math.max(0, max)).join('');
}

/**
 * Builds the title for a conflict copy: `<原标题>（冲突副本 YYYY-MM-DD HH:mm）`.
 * Empty titles fall back to 未命名笔记; the result never exceeds 512 characters.
 */
export function conflictCopyTitle(title: string, date: Date, maxChars = 512): string {
  const base = title.trim() || UNTITLED;
  const suffix = `（冲突副本 ${formatYMDHM(date)}）`;
  const room = Math.max(0, maxChars - charLength(suffix));
  return `${truncateChars(base, room)}${suffix}`;
}
