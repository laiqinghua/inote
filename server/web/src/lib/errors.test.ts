import { describe, expect, it } from 'vitest';
import { ApiError, friendlyError, isAbortError, parseErrorEnvelope, parseRetryAfter } from './errors';
import type { Note } from './types';

describe('parseErrorEnvelope', () => {
  it('extracts code, message and details from the error envelope', () => {
    const parsed = parseErrorEnvelope(
      { error: { code: 'validation_failed', message: 'title too long', details: { field: 'title' } } },
      400,
    );
    expect(parsed).toEqual({ code: 'validation_failed', message: 'title too long', details: { field: 'title' } });
  });

  it('extracts the current note from a 409 conflict body', () => {
    const current = { id: 'n1', revision: 4 } as Note;
    const parsed = parseErrorEnvelope(
      { error: { code: 'conflict', message: 'note has been modified on the server' }, current },
      409,
    );
    expect(parsed.code).toBe('conflict');
    expect(parsed.current).toEqual(current);
  });

  it('falls back to status-derived codes when the body is missing or malformed', () => {
    expect(parseErrorEnvelope(null, 404)).toEqual({ code: 'not_found', message: 'HTTP 404' });
    expect(parseErrorEnvelope('oops', 503)).toEqual({ code: 'service_unavailable', message: 'HTTP 503' });
    expect(parseErrorEnvelope({ nope: true }, 401)).toEqual({ code: 'unauthorized', message: 'HTTP 401' });
    expect(parseErrorEnvelope({ error: { code: '', message: 123 } }, 429)).toEqual({
      code: 'rate_limited',
      message: 'HTTP 429',
    });
  });
});

describe('parseRetryAfter', () => {
  const now = new Date('2026-12-30T08:00:00.000Z');

  it('parses delta-seconds', () => {
    expect(parseRetryAfter('120')).toBe(120);
    expect(parseRetryAfter(' 0 ')).toBe(0);
  });

  it('parses an HTTP-date relative to now', () => {
    expect(parseRetryAfter('Wed, 30 Dec 2026 08:00:30 GMT', now)).toBe(30);
    expect(parseRetryAfter('Wed, 30 Dec 2026 07:59:00 GMT', now)).toBe(0);
  });

  it('returns null for missing or invalid values', () => {
    expect(parseRetryAfter(null)).toBeNull();
    expect(parseRetryAfter('')).toBeNull();
    expect(parseRetryAfter('soon')).toBeNull();
  });
});

describe('isAbortError', () => {
  it('recognizes aborted fetches', () => {
    expect(isAbortError(new DOMException('aborted', 'AbortError'))).toBe(true);
    expect(isAbortError({ name: 'AbortError' })).toBe(true);
    expect(isAbortError(new Error('other'))).toBe(false);
  });
});

describe('friendlyError', () => {
  it('explains network failures and session expiry', () => {
    expect(friendlyError(new ApiError({ status: 0, code: 'network_error', message: 'x' }))).toContain('无法连接到服务器');
    expect(friendlyError(new ApiError({ status: 401, code: 'unauthorized', message: 'x' }))).toContain('登录已过期');
  });

  it('maps validation fields to readable Chinese', () => {
    expect(
      friendlyError(
        new ApiError({ status: 400, code: 'validation_failed', message: 'x', details: { field: 'title' } }),
      ),
    ).toBe('标题过长，最多允许 512 个字符。');
    expect(
      friendlyError(
        new ApiError({ status: 400, code: 'validation_failed', message: 'x', details: { field: 'title' } }),
        { limits: { title_chars: 128 } as never },
      ),
    ).toBe('标题过长，最多允许 128 个字符。');
    expect(
      friendlyError(
        new ApiError({ status: 400, code: 'validation_failed', message: 'x', details: { field: 'body' } }),
      ),
    ).toContain('正文过大');
    expect(
      friendlyError(
        new ApiError({ status: 400, code: 'validation_failed', message: 'x', details: { field: 'tags[2]' } }),
      ),
    ).toContain('标签不符合要求');
    expect(
      friendlyError(
        new ApiError({ status: 400, code: 'validation_failed', message: 'x', details: { field: 'folder' } }),
      ),
    ).toContain('文件夹路径过长');
  });

  it('explains rate limits using Retry-After', () => {
    const err = new ApiError({ status: 429, code: 'rate_limited', message: 'x', retryAfter: 12 });
    expect(friendlyError(err)).toContain('12 秒');
    expect(friendlyError(new ApiError({ status: 429, code: 'rate_limited', message: 'x' }))).toContain('请稍后再试');
  });

  it('explains backup-specific errors', () => {
    expect(friendlyError(new ApiError({ status: 409, code: 'backup_in_progress', message: 'x' }))).toContain('正在进行');
    expect(friendlyError(new ApiError({ status: 503, code: 'backup_disabled', message: 'x' }))).toContain('S3');
  });

  it('never leaks raw server messages for unknown values', () => {
    expect(friendlyError(new Error('boom'))).toBe('操作失败，请稍后重试。');
    expect(friendlyError(null)).toBe('操作失败，请稍后重试。');
  });
});
