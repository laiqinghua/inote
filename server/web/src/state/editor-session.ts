import { ApiError, friendlyError } from '../lib/errors';
import { cloneDraft, conflictCopyTitle, draftEquals, draftFromNote, type Draft } from '../lib/draft';
import type { CreateNotePayload, Note, UpdateNotePayload } from '../lib/types';

export type SaveState = 'saved' | 'dirty' | 'saving' | 'error' | 'conflict';
export type SaveOutcome = 'saved' | 'error' | 'conflict' | 'noop';
export type ConflictReason = 'modified' | 'deleted' | 'missing';

export interface ConflictInfo {
  reason: ConflictReason;
  /** Latest server state. `null` when the note does not exist anymore. */
  current: Note | null;
}

export interface SessionApi {
  updateNote(id: string, payload: UpdateNotePayload): Promise<Note>;
  createNote(payload: CreateNotePayload): Promise<Note>;
  getNote(id: string): Promise<Note>;
}

export interface SessionOptions {
  api: SessionApi;
  now?: () => Date;
  /** Debounce after edits before an automatic save starts (default 800 ms). */
  autoSaveMs?: number;
  /** Delay before retrying a failed (network/5xx) save (default 5000 ms). */
  retryMs?: number;
  /** Returns true while an IME composition is active; auto-save waits for it to finish. */
  isComposing?: () => boolean;
  onStateChange?: () => void;
  /** Fired on every local edit to the draft. */
  onEdit?: () => void;
  /** Fired after a successful PUT (with the server-normalized note). */
  onSaved?: (note: Note) => void;
  /** Fired after a successful PUT so the UI can sync normalized title/folder/tags. */
  onServerSynced?: (note: Note) => void;
  /** Fired when the editor content must be replaced (conflict discard / load latest). */
  onReplaced?: (note: Note) => void;
  /** Fired when the conflict copy was created successfully. */
  onCopyCreated?: (copy: Note) => void;
  /** Fired when a save hits a conflict (409 / 404). */
  onConflict?: (info: ConflictInfo) => void;
}

export type KeepCopyResult =
  | { ok: true; copy: Note; noteGone: boolean; current: Note | null }
  | { ok: false; error: string };

/**
 * Owns one loaded note's edit buffer and save state machine.
 *
 * Guarantees:
 * - at most one PUT in flight; edits made while saving are coalesced into a follow-up save
 *   that uses the revision returned by the previous save (no base_revision races);
 * - a failed save never drops the buffer: dirty state stays and retry is explicit or timed;
 * - a 409/404 enters `conflict` and stops auto-save until the user resolves it;
 * - conflict copy creation uses the local draft and only loads the server version after it succeeds.
 */
export class EditorSession {
  note: Note;
  draft: Draft;
  state: SaveState = 'saved';
  error: string | null = null;
  errorCode: string | null = null;
  conflict: ConflictInfo | null = null;
  /** Local time of the last successful save in this session (else fall back to note.updated_at). */
  lastSavedAt: Date | null = null;

  private readonly api: SessionApi;
  private readonly now: () => Date;
  private readonly autoSaveMs: number;
  private readonly retryMs: number;
  private readonly opts: SessionOptions;
  private saveTimer: ReturnType<typeof setTimeout> | null = null;
  private retryTimer: ReturnType<typeof setTimeout> | null = null;
  private inFlight: Promise<SaveOutcome> | null = null;
  private again = false;
  private retryable = false;
  private disposed = false;

  constructor(note: Note, opts: SessionOptions) {
    this.note = note;
    this.draft = draftFromNote(note);
    this.opts = opts;
    this.api = opts.api;
    this.now = opts.now ?? (() => new Date());
    this.autoSaveMs = opts.autoSaveMs ?? 800;
    this.retryMs = opts.retryMs ?? 5000;
  }

  /** True when the draft differs from the last known server state. */
  get dirty(): boolean {
    return !draftEquals(this.draft, draftFromNote(this.note));
  }

  get saving(): boolean {
    return this.inFlight !== null;
  }

  /** Applies a local edit to the draft and schedules auto-save. */
  edit(patch: Partial<Draft>): void {
    if (this.disposed) return;
    const next: Draft = {
      title: patch.title !== undefined ? patch.title : this.draft.title,
      body: patch.body !== undefined ? patch.body : this.draft.body,
      folder: patch.folder !== undefined ? patch.folder : this.draft.folder,
      tags: patch.tags !== undefined ? [...patch.tags] : this.draft.tags,
    };
    if (draftEquals(next, this.draft)) return;
    this.draft = next;

    if (this.state === 'error') {
      // A new edit clears the previous error; auto-save will try again.
      this.clearRetry();
      this.error = null;
      this.errorCode = null;
      this.retryable = false;
    }
    if (this.conflict) {
      this.state = 'conflict';
    } else if (this.inFlight) {
      this.state = 'saving';
    } else {
      this.state = this.dirty ? 'dirty' : 'saved';
      if (!this.dirty) this.clearSaveTimer();
    }
    if (!this.conflict && this.dirty) this.scheduleAuto();
    this.opts.onEdit?.();
    this.emit();
  }

  /** Cancels the auto-save debounce and saves immediately. Returns once the buffer is clean or failed. */
  flush(): Promise<SaveOutcome> {
    this.clearSaveTimer();
    if (this.disposed) return Promise.resolve('noop');
    if (this.conflict) return Promise.resolve('conflict');
    if (this.inFlight) {
      this.again = true;
      return this.inFlight;
    }
    if (!this.dirty) {
      if (this.state !== 'saved') {
        this.state = 'saved';
        this.emit();
      }
      return Promise.resolve('saved');
    }
    return this.startSave();
  }

  /** Called when the browser reports it is back online: retry a retryable failed save. */
  notifyOnline(): void {
    if (this.disposed || this.conflict || this.inFlight) return;
    if (this.state === 'error' && this.retryable && this.dirty) {
      this.clearRetry();
      void this.startSave();
    }
  }

  /** Resolves the conflict by saving the local draft as a new note, then loading `current` if it still exists. */
  async keepMineAsCopy(): Promise<KeepCopyResult> {
    const conflict = this.conflict;
    if (!conflict) return { ok: false, error: '当前没有需要处理的冲突。' };
    const title = conflictCopyTitle(this.draft.title, this.now());
    let copy: Note;
    try {
      copy = await this.api.createNote({
        title,
        body: this.draft.body,
        folder: this.draft.folder,
        tags: [...this.draft.tags],
      });
    } catch (err) {
      return { ok: false, error: friendlyError(err) };
    }
    this.opts.onCopyCreated?.(copy);
    if (this.disposed) return { ok: true, copy, noteGone: true, current: conflict.current };

    const current = conflict.current && !conflict.current.deleted ? conflict.current : null;
    if (current) {
      this.adoptServerNote(current);
      return { ok: true, copy, noteGone: false, current };
    }
    this.conflict = null;
    this.error = null;
    this.errorCode = null;
    this.retryable = false;
    this.again = false;
    this.state = 'saved';
    this.clearTimers();
    this.emit();
    return { ok: true, copy, noteGone: true, current: conflict.current };
  }

  /** Resolves the conflict by discarding local edits and loading the latest server version. */
  discardLocalChanges(): { noteGone: boolean; current: Note | null } {
    const latest = this.conflict?.current ?? null;
    const current = latest && !latest.deleted ? latest : null;
    if (current) {
      this.adoptServerNote(current);
      return { noteGone: false, current };
    }
    this.conflict = null;
    this.error = null;
    this.errorCode = null;
    this.retryable = false;
    this.again = false;
    this.state = 'saved';
    this.clearTimers();
    this.emit();
    return { noteGone: true, current: latest };
  }

  /** Replaces the buffer with a server note as clean state (used to load the latest version). */
  adoptServerNote(note: Note): void {
    this.note = note;
    this.draft = draftFromNote(note);
    this.conflict = null;
    this.error = null;
    this.errorCode = null;
    this.retryable = false;
    this.again = false;
    this.lastSavedAt = null;
    this.clearTimers();
    this.state = 'saved';
    this.opts.onReplaced?.(note);
    this.emit();
  }

  dispose(): void {
    this.disposed = true;
    this.again = false;
    this.clearTimers();
  }

  // ---- internals ----

  private scheduleAuto(): void {
    if (this.disposed || this.conflict) return;
    this.clearSaveTimer();
    this.saveTimer = setTimeout(() => {
      this.saveTimer = null;
      if (this.disposed || this.conflict) return;
      if (this.opts.isComposing?.()) {
        // Wait for the IME composition to end; the compositionend handler calls edit() again.
        this.scheduleAuto();
        return;
      }
      void this.startSave();
    }, this.autoSaveMs);
  }

  private startSave(): Promise<SaveOutcome> {
    if (this.disposed) return Promise.resolve('noop');
    if (this.conflict) return Promise.resolve('conflict');
    if (this.inFlight) return this.inFlight;
    if (!this.dirty) {
      this.state = 'saved';
      this.emit();
      return Promise.resolve('saved');
    }

    this.clearSaveTimer();
    this.clearRetry();
    const snapshot = cloneDraft(this.draft);
    const baseRevision = this.note.revision;
    this.state = 'saving';
    this.error = null;
    this.errorCode = null;
    this.emit();

    const run = async (): Promise<SaveOutcome> => {
      let outcome: SaveOutcome;
      try {
        const updated = await this.api.updateNote(this.note.id, {
          title: snapshot.title,
          body: snapshot.body,
          folder: snapshot.folder,
          tags: [...snapshot.tags],
          base_revision: baseRevision,
        });
        if (this.disposed) return 'saved';
        this.note = updated;
        this.lastSavedAt = this.now();
        const unchangedSinceSnapshot = draftEquals(this.draft, snapshot);
        if (unchangedSinceSnapshot) {
          // Adopt server normalization (title trim, folder slashes, tag cleanup) when no newer edit exists.
          this.draft = draftFromNote(updated);
        }
        this.state = this.dirty ? 'dirty' : 'saved';
        outcome = 'saved';
        this.opts.onSaved?.(updated);
        if (!this.dirty) this.opts.onServerSynced?.(updated);
      } catch (err) {
        if (this.disposed) return 'error';
        outcome = await this.handleSaveFailure(err);
      }

      this.inFlight = null;
      if (this.disposed) return outcome;

      if (outcome === 'saved') {
        if (this.dirty && !this.conflict) {
          const runNow = this.again;
          this.again = false;
          if (runNow) {
            const followUp = this.startSave();
            this.emit();
            return followUp;
          }
          this.scheduleAuto();
        } else {
          this.again = false;
        }
      } else if (outcome === 'error') {
        this.again = false;
        if (this.retryable) this.scheduleRetry();
      } else if (outcome === 'conflict') {
        this.again = false;
        this.opts.onConflict?.(this.conflict!);
      }
      this.emit();
      return outcome;
    };

    this.inFlight = run();
    return this.inFlight;
  }

  private async handleSaveFailure(err: unknown): Promise<SaveOutcome> {
    if (err instanceof ApiError) {
      if (err.status === 409) {
        let current: Note | null = err.current;
        if (!current) {
          try {
            current = await this.api.getNote(this.note.id);
          } catch (fetchErr) {
            if (this.disposed) return 'error';
            if (fetchErr instanceof ApiError && fetchErr.status === 404) {
              current = null;
            } else {
              this.error = friendlyError(fetchErr);
              this.errorCode = fetchErr instanceof ApiError ? fetchErr.code : 'error';
              this.state = 'error';
              this.retryable = true;
              return 'error';
            }
          }
        }
        if (this.disposed) return 'conflict';
        const reason: ConflictReason = !current ? 'missing' : current.deleted ? 'deleted' : 'modified';
        this.conflict = { reason, current };
        this.state = 'conflict';
        this.error = null;
        this.errorCode = null;
        this.retryable = false;
        return 'conflict';
      }
      if (err.status === 404) {
        this.conflict = { reason: 'missing', current: null };
        this.state = 'conflict';
        this.error = null;
        this.errorCode = 'not_found';
        this.retryable = false;
        return 'conflict';
      }
      this.error = friendlyError(err);
      this.errorCode = err.code;
      this.retryable =
        err.status === 0 || err.status === 408 || err.status === 425 || err.status === 429 || err.status >= 500;
      this.state = 'error';
      return 'error';
    }
    this.error = friendlyError(err);
    this.errorCode = 'unknown';
    this.retryable = false;
    this.state = 'error';
    return 'error';
  }

  private scheduleRetry(delay = this.retryMs): void {
    this.clearRetry();
    if (this.disposed || this.conflict) return;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null;
      if (this.disposed || this.conflict || this.inFlight) return;
      if (!this.dirty || !this.retryable) return;
      if (typeof navigator !== 'undefined' && navigator.onLine === false) return; // wait for online event
      void this.startSave();
    }, delay);
  }

  private clearSaveTimer(): void {
    if (this.saveTimer !== null) {
      clearTimeout(this.saveTimer);
      this.saveTimer = null;
    }
  }

  private clearRetry(): void {
    if (this.retryTimer !== null) {
      clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
  }

  private clearTimers(): void {
    this.clearSaveTimer();
    this.clearRetry();
  }

  private emit(): void {
    this.opts.onStateChange?.();
  }
}
