import { ApiError, isAbortError, parseErrorEnvelope, parseRetryAfter } from './errors';
import type {
  BackupsResponse,
  BackupRun,
  CreateNotePayload,
  Facets,
  Meta,
  Note,
  NotesResponse,
  SessionInfo,
  UpdateNotePayload,
} from './types';

const API_BASE = '/api/v1';

type UnauthorizedHandler = () => void;
let unauthorizedHandler: UnauthorizedHandler | null = null;

/** Registers the app-level handler invoked when any authenticated request returns 401. */
export function setUnauthorizedHandler(handler: UnauthorizedHandler | null): void {
  unauthorizedHandler = handler;
}

export interface RequestOptions {
  method?: 'GET' | 'POST' | 'PUT' | 'DELETE';
  body?: unknown;
  signal?: AbortSignal;
}

/**
 * Low-level JSON request helper.
 * - relative /api/v1 paths (same origin), HttpOnly session cookie via `credentials: same-origin`
 * - `X-Inote-Request: 1` on mutating requests (except /session, which is exempt per API docs)
 * - never touches localStorage/sessionStorage for auth
 */
export async function apiRequest<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const method = options.method ?? 'GET';
  const headers: Record<string, string> = { Accept: 'application/json' };
  const hasBody = options.body !== undefined;
  if (hasBody) headers['Content-Type'] = 'application/json; charset=utf-8';
  if (method !== 'GET' && path !== '/session') headers['X-Inote-Request'] = '1';

  let response: Response;
  try {
    response = await fetch(`${API_BASE}${path}`, {
      method,
      headers,
      credentials: 'same-origin',
      cache: 'no-store',
      body: hasBody ? JSON.stringify(options.body) : undefined,
      signal: options.signal,
    });
  } catch (err) {
    if (isAbortError(err)) throw err;
    throw new ApiError({ status: 0, code: 'network_error', message: 'network request failed' });
  }

  if (response.status === 204) return undefined as T;

  let text = '';
  try {
    text = await response.text();
  } catch {
    text = '';
  }
  let parsed: unknown = null;
  if (text.length > 0) {
    try {
      parsed = JSON.parse(text) as unknown;
    } catch {
      parsed = null;
    }
  }

  if (response.ok) return parsed as T;

  const envelope = parseErrorEnvelope(parsed, response.status);
  const retryAfter = response.status === 429 ? parseRetryAfter(response.headers.get('Retry-After')) : null;
  const error = new ApiError({
    status: response.status,
    code: envelope.code,
    message: envelope.message,
    details: envelope.details,
    retryAfter,
    current: envelope.current,
    body: parsed,
  });

  if (response.status === 401 && path !== '/session') {
    unauthorizedHandler?.();
  }
  throw error;
}

export interface ListNotesParams {
  q?: string;
  /** `null`/undefined = not filtering; `''` = uncategorized only. */
  folder?: string | null;
  tag?: string | null;
  limit?: number;
  offset?: number;
}

function notesQuery(params: ListNotesParams): string {
  const search = new URLSearchParams();
  const q = (params.q ?? '').trim();
  if (q !== '') search.set('q', q);
  if (params.folder !== null && params.folder !== undefined) search.set('folder', params.folder);
  if (params.tag !== null && params.tag !== undefined) search.set('tag', params.tag);
  if (params.limit !== undefined) search.set('limit', String(params.limit));
  if (params.offset !== undefined) search.set('offset', String(params.offset));
  const qs = search.toString();
  return qs ? `?${qs}` : '';
}

export const api = {
  getSession(signal?: AbortSignal): Promise<SessionInfo> {
    return apiRequest<SessionInfo>('/session', { signal });
  },
  login(token: string): Promise<void> {
    return apiRequest<void>('/session', { method: 'POST', body: { token } });
  },
  logout(): Promise<void> {
    return apiRequest<void>('/session', { method: 'DELETE' });
  },
  getMeta(signal?: AbortSignal): Promise<Meta> {
    return apiRequest<Meta>('/meta', { signal });
  },
  listNotes(params: ListNotesParams, signal?: AbortSignal): Promise<NotesResponse> {
    return apiRequest<NotesResponse>(`/notes${notesQuery(params)}`, { signal });
  },
  getNote(id: string, signal?: AbortSignal): Promise<Note> {
    return apiRequest<Note>(`/notes/${encodeURIComponent(id)}`, { signal });
  },
  createNote(payload: CreateNotePayload): Promise<Note> {
    return apiRequest<Note>('/notes', { method: 'POST', body: payload });
  },
  updateNote(id: string, payload: UpdateNotePayload): Promise<Note> {
    return apiRequest<Note>(`/notes/${encodeURIComponent(id)}`, { method: 'PUT', body: payload });
  },
  deleteNote(id: string, baseRevision: number): Promise<void> {
    return apiRequest<void>(`/notes/${encodeURIComponent(id)}?base_revision=${encodeURIComponent(String(baseRevision))}`, {
      method: 'DELETE',
    });
  },
  getFacets(signal?: AbortSignal): Promise<Facets> {
    return apiRequest<Facets>('/facets', { signal });
  },
  getBackups(limit = 20, signal?: AbortSignal): Promise<BackupsResponse> {
    return apiRequest<BackupsResponse>(`/backups?limit=${encodeURIComponent(String(limit))}`, { signal });
  },
  getBackup(id: string, signal?: AbortSignal): Promise<BackupRun> {
    return apiRequest<BackupRun>(`/backups/${encodeURIComponent(id)}`, { signal });
  },
  runBackup(): Promise<{ run: BackupRun }> {
    return apiRequest<{ run: BackupRun }>('/backups/run', { method: 'POST' });
  },
};
