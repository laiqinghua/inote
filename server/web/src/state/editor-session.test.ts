import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../lib/errors';
import type { CreateNotePayload, Note, UpdateNotePayload } from '../lib/types';
import { EditorSession, type SessionApi } from './editor-session';

function makeNote(over: Partial<Note> = {}): Note {
  return {
    id: 'n1',
    title: '原标题',
    body: '正文',
    folder: 'work',
    tags: ['a'],
    created_at: '2026-12-30T08:00:00.000Z',
    updated_at: '2026-12-30T08:00:00.000Z',
    revision: 3,
    deleted: false,
    ...over,
  };
}

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason?: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(): Promise<void> {
  for (let i = 0; i < 12; i++) await Promise.resolve();
}

function makeApi() {
  const updateNote = vi.fn<(id: string, payload: UpdateNotePayload) => Promise<Note>>();
  const createNote = vi.fn<(payload: CreateNotePayload) => Promise<Note>>();
  const getNote = vi.fn<(id: string) => Promise<Note>>();
  const api: SessionApi = { updateNote, createNote, getNote };
  return { api, updateNote, createNote, getNote };
}

const FIXED_NOW = new Date(2026, 11, 30, 14, 5); // local 2026-12-30 14:05

describe('EditorSession', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it('starts clean and treats a no-op flush as saved without a request', async () => {
    const { api, updateNote } = makeApi();
    const session = new EditorSession(makeNote(), { api });
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
    session.edit({ title: '原标题' });
    expect(session.dirty).toBe(false);
    await expect(session.flush()).resolves.toBe('saved');
    expect(updateNote).not.toHaveBeenCalled();
  });

  it('autosaves 800ms after the last edit with every field and base_revision', async () => {
    const { api, updateNote } = makeApi();
    const updated = makeNote({ title: '新标题', body: '新正文', revision: 4 });
    updateNote.mockResolvedValue(updated);
    const onStateChange = vi.fn();
    const onSaved = vi.fn();
    const onServerSynced = vi.fn();
    const session = new EditorSession(makeNote(), {
      api,
      now: () => FIXED_NOW,
      onStateChange,
      onSaved,
      onServerSynced,
    });

    session.edit({ title: '新标题' });
    session.edit({ body: '新正文' });
    session.edit({ folder: 'work/sub' });
    session.edit({ tags: ['a', 'b'] });
    expect(session.state).toBe('dirty');

    await vi.advanceTimersByTimeAsync(799);
    expect(updateNote).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    await flushMicrotasks();

    expect(updateNote).toHaveBeenCalledTimes(1);
    expect(updateNote).toHaveBeenCalledWith('n1', {
      title: '新标题',
      body: '新正文',
      folder: 'work/sub',
      tags: ['a', 'b'],
      base_revision: 3,
    });
    expect(session.note).toEqual(updated);
    expect(session.lastSavedAt).toEqual(FIXED_NOW);
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
    expect(onSaved).toHaveBeenCalledWith(updated);
    expect(onServerSynced).toHaveBeenCalledWith(updated);
    expect(onStateChange).toHaveBeenCalled();
  });

  it('waits while an IME composition is active, then saves on the next edit', async () => {
    const { api, updateNote } = makeApi();
    updateNote.mockResolvedValue(makeNote({ body: 'nihao', revision: 4 }));
    let composing = true;
    const session = new EditorSession(makeNote(), { api, isComposing: () => composing });
    session.edit({ body: 'nihao' });
    await vi.advanceTimersByTimeAsync(800);
    expect(updateNote).not.toHaveBeenCalled();
    composing = false;
    session.edit({ body: 'nihao!' });
    await vi.advanceTimersByTimeAsync(800);
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(1);
    expect(updateNote.mock.calls[0][1].body).toBe('nihao!');
  });

  it('serializes saves: edits during an in-flight save schedule a follow-up with the new revision', async () => {
    const { api, updateNote } = makeApi();
    const first = deferred<Note>();
    const second = deferred<Note>();
    updateNote.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);
    const session = new EditorSession(makeNote(), { api });

    session.edit({ body: 'v1' });
    await vi.advanceTimersByTimeAsync(800);
    expect(updateNote).toHaveBeenCalledTimes(1);
    expect(session.state).toBe('saving');

    // Edit while the first PUT is still in flight: no second concurrent request.
    session.edit({ body: 'v2' });
    expect(session.state).toBe('saving');
    expect(updateNote).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(5000);
    expect(updateNote).toHaveBeenCalledTimes(1);

    first.resolve(makeNote({ body: 'v1', revision: 4 }));
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(1);

    // The follow-up uses the debounce and the revision returned by the first save.
    await vi.advanceTimersByTimeAsync(800);
    expect(updateNote).toHaveBeenCalledTimes(2);
    expect(updateNote.mock.calls[1][1]).toEqual({
      title: '原标题',
      body: 'v2',
      folder: 'work',
      tags: ['a'],
      base_revision: 4,
    });

    second.resolve(makeNote({ body: 'v2', revision: 5 }));
    await flushMicrotasks();
    expect(session.note.revision).toBe(5);
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
  });

  it('keeps newer edits when the server normalizes an older in-flight snapshot', async () => {
    const { api, updateNote } = makeApi();
    const first = deferred<Note>();
    updateNote.mockReturnValueOnce(first.promise);
    const session = new EditorSession(makeNote(), { api });

    session.edit({ title: '  A  ' });
    const flushing = session.flush();
    session.edit({ title: 'B' });

    first.resolve(makeNote({ title: 'A', revision: 4 }));
    await flushMicrotasks();
    await flushing;

    // Server normalization must not overwrite the newer local edit.
    expect(session.draft.title).toBe('B');
    expect(session.note.revision).toBe(4);
    expect(session.dirty).toBe(true);

    updateNote.mockResolvedValueOnce(makeNote({ title: 'B', revision: 5 }));
    await vi.advanceTimersByTimeAsync(800);
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(2);
    expect(updateNote.mock.calls[1][1]).toMatchObject({ title: 'B', base_revision: 4 });
    expect(session.dirty).toBe(false);
  });

  it('adopts server normalization when no newer edit exists', async () => {
    const { api, updateNote } = makeApi();
    const normalized = makeNote({ title: '标题', folder: 'work/sub', tags: ['a', 'b'], revision: 4 });
    updateNote.mockResolvedValue(normalized);
    const onServerSynced = vi.fn();
    const session = new EditorSession(makeNote(), { api, onServerSynced });

    session.edit({ title: '  标题  ', folder: 'work/sub/', tags: ['a', 'b'] });
    await session.flush();
    await flushMicrotasks();

    expect(session.draft).toEqual({ title: '标题', body: '正文', folder: 'work/sub', tags: ['a', 'b'] });
    expect(session.dirty).toBe(false);
    expect(onServerSynced).toHaveBeenCalledWith(normalized);
  });

  it('flush() while in flight forces an immediate follow-up save instead of waiting for the debounce', async () => {
    const { api, updateNote } = makeApi();
    const first = deferred<Note>();
    const second = deferred<Note>();
    updateNote.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise);
    const session = new EditorSession(makeNote(), { api });

    session.edit({ body: 'v1' });
    const flush1 = session.flush();
    session.edit({ body: 'v2' });
    const flush2 = session.flush();
    expect(updateNote).toHaveBeenCalledTimes(1);

    first.resolve(makeNote({ body: 'v1', revision: 4 }));
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(2);
    expect(updateNote.mock.calls[1][1]).toMatchObject({ body: 'v2', base_revision: 4 });

    second.resolve(makeNote({ body: 'v2', revision: 5 }));
    await expect(flush1).resolves.toBe('saved');
    await expect(flush2).resolves.toBe('saved');
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
  });

  it('enters conflict on 409, preserves the local draft and stops autosaving', async () => {
    const { api, updateNote } = makeApi();
    const current = makeNote({ title: '服务器版本', body: '服务器正文', revision: 5, updated_at: '2026-12-30T09:00:00.000Z' });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current }));
    const onConflict = vi.fn();
    const session = new EditorSession(makeNote(), { api, onConflict });

    session.edit({ body: '我的版本' });
    await expect(session.flush()).resolves.toBe('conflict');
    expect(session.state).toBe('conflict');
    expect(session.conflict).toEqual({ reason: 'modified', current });
    expect(session.draft.body).toBe('我的版本');
    expect(session.dirty).toBe(true);
    expect(onConflict).toHaveBeenCalledWith({ reason: 'modified', current });

    // Further edits stay in conflict and never trigger another PUT.
    session.edit({ body: '我的版本 2' });
    expect(session.state).toBe('conflict');
    await vi.advanceTimersByTimeAsync(20_000);
    expect(updateNote).toHaveBeenCalledTimes(1);
    expect(session.draft.body).toBe('我的版本 2');
  });

  it('fetches the current note when a 409 body has no current snapshot', async () => {
    const { api, updateNote, getNote } = makeApi();
    const current = makeNote({ revision: 7 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict' }));
    getNote.mockResolvedValue(current);
    const session = new EditorSession(makeNote(), { api });
    session.edit({ body: '改' });
    await expect(session.flush()).resolves.toBe('conflict');
    expect(getNote).toHaveBeenCalledWith('n1');
    expect(session.conflict).toEqual({ reason: 'modified', current });
  });

  it('keepMineAsCopy creates a copy with the conflict title and then adopts the server version', async () => {
    const { api, updateNote, createNote } = makeApi();
    const current = makeNote({ title: '服务器版本', body: '服务器正文', revision: 5 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current }));
    const copy = makeNote({ id: 'copy1', title: '冲突副本', revision: 1 });
    createNote.mockResolvedValue(copy);
    const onReplaced = vi.fn();
    const onCopyCreated = vi.fn();
    const session = new EditorSession(makeNote(), {
      api,
      now: () => FIXED_NOW,
      onReplaced,
      onCopyCreated,
    });

    session.edit({ title: '我的标题', body: '我的正文', tags: ['a', '新标签'] });
    await session.flush();
    expect(session.state).toBe('conflict');

    const result = await session.keepMineAsCopy();
    expect(result).toEqual({ ok: true, copy, noteGone: false, current });
    expect(createNote).toHaveBeenCalledWith({
      title: '我的标题（冲突副本 2026-12-30 14:05）',
      body: '我的正文',
      folder: 'work',
      tags: ['a', '新标签'],
    });
    expect(onCopyCreated).toHaveBeenCalledWith(copy);
    expect(session.note).toEqual(current);
    expect(session.draft).toEqual({ title: '服务器版本', body: '服务器正文', folder: 'work', tags: ['a'] });
    expect(session.state).toBe('saved');
    expect(session.conflict).toBeNull();
    expect(session.dirty).toBe(false);
    expect(onReplaced).toHaveBeenCalledWith(current);
    // No further autosaves after resolving the conflict.
    await vi.advanceTimersByTimeAsync(5000);
    expect(updateNote).toHaveBeenCalledTimes(1);
  });

  it('keepMineAsCopy falls back to 未命名笔记 for an empty local title', async () => {
    const { api, updateNote, createNote } = makeApi();
    const current = makeNote({ revision: 5 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current }));
    createNote.mockResolvedValue(makeNote({ id: 'copy1', title: '未命名笔记（冲突副本 2026-12-30 14:05）', revision: 1 }));
    const session = new EditorSession(makeNote(), { api, now: () => FIXED_NOW });
    session.edit({ title: '   ', body: '空标题的正文' });
    await session.flush();
    const result = await session.keepMineAsCopy();
    expect(result.ok).toBe(true);
    expect(createNote).toHaveBeenCalledWith(
      expect.objectContaining({ title: '未命名笔记（冲突副本 2026-12-30 14:05）', body: '空标题的正文' }),
    );
  });

  it('keeps the buffer and stays in conflict when creating the copy fails', async () => {
    const { api, updateNote, createNote } = makeApi();
    const current = makeNote({ revision: 5 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current }));
    createNote.mockRejectedValue(new ApiError({ status: 500, code: 'internal_error', message: 'boom' }));
    const onReplaced = vi.fn();
    const session = new EditorSession(makeNote(), { api, onReplaced });
    session.edit({ title: '我的标题', body: '我的正文' });
    await session.flush();

    const result = await session.keepMineAsCopy();
    expect(result.ok).toBe(false);
    if (!result.ok) expect(result.error.length).toBeGreaterThan(0);
    expect(session.state).toBe('conflict');
    expect(session.conflict).toEqual({ reason: 'modified', current });
    expect(session.draft.title).toBe('我的标题');
    expect(session.draft.body).toBe('我的正文');
    expect(session.note.revision).toBe(3);
    expect(onReplaced).not.toHaveBeenCalled();

    // A later retry succeeds.
    const copy = makeNote({ id: 'copy2', revision: 1 });
    createNote.mockResolvedValueOnce(copy);
    const retry = await session.keepMineAsCopy();
    expect(retry.ok).toBe(true);
    expect(session.state).toBe('saved');
  });

  it('discardLocalChanges() loads the latest server version as clean state', async () => {
    const { api, updateNote } = makeApi();
    const current = makeNote({ title: '服务器版本', body: '服务器正文', revision: 5 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current }));
    const onReplaced = vi.fn();
    const session = new EditorSession(makeNote(), { api, onReplaced });
    session.edit({ body: '会被放弃的修改' });
    await session.flush();

    const result = session.discardLocalChanges();
    expect(result).toEqual({ noteGone: false, current });
    expect(session.draft.body).toBe('服务器正文');
    expect(session.note).toEqual(current);
    expect(session.conflict).toBeNull();
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
    expect(onReplaced).toHaveBeenCalledWith(current);
  });

  it('handles a note deleted on another device (409 with tombstone)', async () => {
    const { api, updateNote, createNote } = makeApi();
    const tombstone = makeNote({ title: '', body: '', folder: '', tags: [], revision: 6, deleted: true });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current: tombstone }));
    createNote.mockResolvedValue(makeNote({ id: 'copy3', title: '我的标题（冲突副本 2026-12-30 14:05）', revision: 1 }));
    const session = new EditorSession(makeNote(), { api, now: () => FIXED_NOW });
    session.edit({ title: '我的标题', body: '我的正文' });
    await expect(session.flush()).resolves.toBe('conflict');
    expect(session.conflict).toEqual({ reason: 'deleted', current: tombstone });

    const result = await session.keepMineAsCopy();
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.noteGone).toBe(true);
      expect(result.copy.id).toBe('copy3');
    }
    expect(createNote).toHaveBeenCalledWith(
      expect.objectContaining({ title: '我的标题（冲突副本 2026-12-30 14:05）', body: '我的正文' }),
    );
    expect(session.conflict).toBeNull();
    expect(session.state).toBe('saved');
  });

  it('discarding after remote deletion reports noteGone', async () => {
    const { api, updateNote } = makeApi();
    const tombstone = makeNote({ deleted: true, revision: 6 });
    updateNote.mockRejectedValue(new ApiError({ status: 409, code: 'conflict', message: 'conflict', current: tombstone }));
    const session = new EditorSession(makeNote(), { api });
    session.edit({ body: 'x' });
    await session.flush();
    const result = session.discardLocalChanges();
    expect(result.noteGone).toBe(true);
    expect(session.conflict).toBeNull();
    expect(session.state).toBe('saved');
  });

  it('handles 404 on PUT as a missing note conflict', async () => {
    const { api, updateNote, getNote } = makeApi();
    updateNote.mockRejectedValue(new ApiError({ status: 404, code: 'not_found', message: 'not found' }));
    const session = new EditorSession(makeNote(), { api });
    session.edit({ body: 'x' });
    await expect(session.flush()).resolves.toBe('conflict');
    expect(session.conflict).toEqual({ reason: 'missing', current: null });
    expect(getNote).not.toHaveBeenCalled();
    expect(session.discardLocalChanges()).toEqual({ noteGone: true, current: null });
    expect(session.state).toBe('saved');
  });

  it('retries retryable failures (network) automatically and keeps the buffer', async () => {
    const { api, updateNote } = makeApi();
    updateNote
      .mockRejectedValueOnce(new ApiError({ status: 0, code: 'network_error', message: 'offline' }))
      .mockResolvedValueOnce(makeNote({ body: '新正文', revision: 4 }));
    const session = new EditorSession(makeNote(), { api });

    session.edit({ body: '新正文' });
    await vi.advanceTimersByTimeAsync(800);
    await flushMicrotasks();
    expect(session.state).toBe('error');
    expect(session.dirty).toBe(true);
    expect(session.draft.body).toBe('新正文');
    expect(session.error).toBeTruthy();

    await vi.advanceTimersByTimeAsync(4999);
    expect(updateNote).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(2);
    expect(session.state).toBe('saved');
    expect(session.dirty).toBe(false);
    expect(session.note.revision).toBe(4);
  });

  it('does not auto-retry validation errors (400) and explains the field', async () => {
    const { api, updateNote } = makeApi();
    updateNote.mockRejectedValue(
      new ApiError({ status: 400, code: 'validation_failed', message: 'too long', details: { field: 'title' } }),
    );
    const session = new EditorSession(makeNote(), { api });

    session.edit({ title: '很长的标题' });
    await vi.advanceTimersByTimeAsync(800);
    await flushMicrotasks();
    expect(session.state).toBe('error');
    expect(session.error).toContain('标题过长');
    expect(session.dirty).toBe(true);

    await vi.advanceTimersByTimeAsync(60_000);
    expect(updateNote).toHaveBeenCalledTimes(1);
    // The local buffer is still intact.
    expect(session.draft.title).toBe('很长的标题');
  });

  it('notifyOnline() retries a failed save immediately when back online', async () => {
    const { api, updateNote } = makeApi();
    updateNote
      .mockRejectedValueOnce(new ApiError({ status: 0, code: 'network_error', message: 'offline' }))
      .mockResolvedValueOnce(makeNote({ body: '回来啦', revision: 4 }));
    const session = new EditorSession(makeNote(), { api });
    session.edit({ body: '回来啦' });
    await vi.advanceTimersByTimeAsync(800);
    await flushMicrotasks();
    expect(session.state).toBe('error');

    session.notifyOnline();
    await flushMicrotasks();
    expect(updateNote).toHaveBeenCalledTimes(2);
    expect(session.state).toBe('saved');
  });

  it('dispose() cancels pending timers and stops writes', async () => {
    const { api, updateNote } = makeApi();
    updateNote.mockResolvedValue(makeNote({ body: 'x', revision: 4 }));
    const session = new EditorSession(makeNote(), { api });
    session.edit({ body: 'x' });
    session.dispose();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(updateNote).not.toHaveBeenCalled();
    session.edit({ body: 'y' });
    await expect(session.flush()).resolves.toBe('noop');
    expect(session.draft.body).toBe('x');
  });
});
