import type { Limits, Note } from './types';

export interface ApiErrorInit {
  status: number;
  code: string;
  message: string;
  details?: unknown;
  retryAfter?: number | null;
  current?: Note | null;
  body?: unknown;
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly details?: unknown;
  readonly retryAfter: number | null;
  readonly current: Note | null;
  readonly body: unknown;

  constructor(init: ApiErrorInit) {
    super(init.message);
    this.name = 'ApiError';
    this.status = init.status;
    this.code = init.code;
    this.details = init.details;
    this.retryAfter = init.retryAfter ?? null;
    this.current = init.current ?? null;
    this.body = init.body;
  }

  get isNetwork(): boolean {
    return this.status === 0;
  }
}

export function isAbortError(err: unknown): boolean {
  return (
    (err instanceof DOMException && err.name === 'AbortError') ||
    (typeof err === 'object' && err !== null && (err as { name?: string }).name === 'AbortError')
  );
}

/** Parses a Retry-After header (delta-seconds or HTTP-date) into whole seconds. */
export function parseRetryAfter(value: string | null | undefined, now: Date = new Date()): number | null {
  if (!value) return null;
  const trimmed = String(value).trim();
  if (trimmed === '') return null;
  if (/^\d+$/.test(trimmed)) return Math.max(0, parseInt(trimmed, 10));
  const at = Date.parse(trimmed);
  if (Number.isNaN(at)) return null;
  return Math.max(0, Math.ceil((at - now.getTime()) / 1000));
}

function fallbackCodeForStatus(status: number): string {
  switch (status) {
    case 400:
      return 'invalid_request';
    case 401:
      return 'unauthorized';
    case 403:
      return 'forbidden';
    case 404:
      return 'not_found';
    case 409:
      return 'conflict';
    case 413:
      return 'payload_too_large';
    case 429:
      return 'rate_limited';
    case 500:
      return 'internal_error';
    case 503:
      return 'service_unavailable';
    default:
      return 'http_error';
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

export interface ParsedErrorEnvelope {
  code: string;
  message: string;
  details?: unknown;
  current?: Note | null;
}

/** Extracts the `{error:{code,message,details}}` envelope (and optional `current` for 409) from an error body. */
export function parseErrorEnvelope(body: unknown, status: number): ParsedErrorEnvelope {
  const fallbackCode = fallbackCodeForStatus(status);
  if (!isRecord(body)) {
    return { code: fallbackCode, message: `HTTP ${status}` };
  }
  const err = isRecord(body.error) ? body.error : null;
  if (!err) {
    return { code: fallbackCode, message: `HTTP ${status}` };
  }
  const code = typeof err.code === 'string' && err.code !== '' ? err.code : fallbackCode;
  const message = typeof err.message === 'string' ? err.message : `HTTP ${status}`;
  const result: ParsedErrorEnvelope = { code, message };
  if ('details' in err) result.details = err.details;
  if ('current' in body) {
    const current = body.current;
    if (current === null) result.current = null;
    else if (isRecord(current)) result.current = current as unknown as Note;
  }
  return result;
}

function fieldMessage(details: unknown): string | null {
  if (!isRecord(details)) return null;
  const field = typeof details.field === 'string' ? details.field : '';
  if (!field) return null;
  const base = field.replace(/^ops\[\d+\]\./, '');
  if (base === 'title') return '标题过长，最多允许 512 个字符。';
  if (base === 'body') return '正文过大，超出了服务端允许的大小限制。';
  if (base === 'folder') return '文件夹路径过长，最多允许 255 个字符。';
  if (base === 'tags' || base.startsWith('tags[')) return '标签不符合要求：最多 32 个，每个不超过 64 个字符。';
  if (base === 'base_revision') return '笔记版本信息缺失，请刷新后重试。';
  if (base === 'token') return '访问令牌不能为空。';
  return null;
}

/** Turns any thrown value into a concise, human-friendly Chinese message. */
export function friendlyError(err: unknown, opts: { limits?: Limits | null } = {}): string {
  if (err instanceof ApiError) {
    if (err.status === 0) return '无法连接到服务器，请检查网络或确认服务正在运行。';
    switch (err.code) {
      case 'unauthorized':
        return '登录已过期，请重新登录。';
      case 'forbidden':
        return '请求被拒绝，请刷新页面后重试。';
      case 'not_found':
        return '内容不存在或已被删除。';
      case 'conflict':
        return '内容已在其他设备上被修改，请刷新后重试。';
      case 'backup_in_progress':
        return '已有备份任务正在进行，请稍候。';
      case 'backup_disabled':
        return '尚未配置 S3，备份功能不可用。';
      case 'payload_too_large':
        return '内容过大，超出了服务器允许的大小。';
      case 'rate_limited': {
        const seconds = err.retryAfter;
        return seconds && seconds > 0 ? `尝试次数过多，请在 ${seconds} 秒后重试。` : '尝试次数过多，请稍后再试。';
      }
      case 'validation_failed': {
        const specific = fieldMessage(err.details);
        if (specific) {
          if (opts.limits && isRecord(err.details) && err.details.field === 'title') {
            return `标题过长，最多允许 ${opts.limits.title_chars} 个字符。`;
          }
          return specific;
        }
        return '提交的内容不符合要求，请检查后重试。';
      }
      case 'invalid_request':
        return '请求格式有误，请刷新页面后重试。';
      case 'internal_error':
        return '服务器出现了一点问题，请稍后重试。';
      case 'service_unavailable':
        return '服务暂时不可用，请稍后重试。';
      default:
        break;
    }
    if (err.status === 401) return '登录已过期，请重新登录。';
    if (err.status === 403) return '请求被拒绝，请刷新页面后重试。';
    if (err.status === 413) return '内容过大，超出了服务器允许的大小。';
    if (err.status === 429) {
      const seconds = err.retryAfter;
      return seconds && seconds > 0 ? `操作过于频繁，请在 ${seconds} 秒后重试。` : '操作过于频繁，请稍后再试。';
    }
    if (err.status >= 500) return '服务器暂时无法处理请求，请稍后重试。';
    return `请求失败（${err.status}），请稍后重试。`;
  }
  return '操作失败，请稍后重试。';
}
