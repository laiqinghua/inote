// Shapes from docs/api.md (v1). Keep in sync with the backend contract.

export interface Note {
  id: string;
  title: string;
  body: string;
  folder: string;
  tags: string[];
  created_at: string;
  updated_at: string;
  revision: number;
  deleted: boolean;
}

export interface NotesResponse {
  items: Note[];
  total: number;
  limit: number;
  offset: number;
}

export interface FacetEntry {
  name: string;
  count: number;
}

export interface Facets {
  folders: FacetEntry[];
  tags: FacetEntry[];
}

export interface Limits {
  note_body_bytes: number;
  title_chars: number;
  folder_chars: number;
  tags_max: number;
  tag_chars: number;
  push_ops_max: number;
  push_body_bytes: number;
  note_request_body_bytes: number;
  pull_limit_default: number;
  pull_limit_max: number;
  list_limit_default: number;
  list_limit_max: number;
  backups_limit_default: number;
  backups_limit_max: number;
}

export interface Meta {
  version: string;
  api_version: string;
  server_time: string;
  latest_seq: number;
  features: { s3_backup: boolean };
  limits: Limits;
}

export interface SessionInfo {
  authenticated: boolean;
  expires_at: string | null;
}

export interface CreateNotePayload {
  title?: string;
  body?: string;
  folder?: string;
  tags?: string[];
}

export interface UpdateNotePayload {
  title: string;
  body: string;
  folder: string;
  tags: string[];
  base_revision: number;
}

export type BackupTrigger = 'manual' | 'scheduled' | 'startup' | 'cli';
export type BackupStatus = 'running' | 'succeeded' | 'failed';

export interface BackupRun {
  id: string;
  trigger: BackupTrigger | string;
  status: BackupStatus | string;
  object_key: string;
  size_bytes: number;
  sha256: string;
  started_at: string;
  finished_at: string | null;
  deleted_objects: number;
  message: string;
}

export interface BackupRetention {
  daily: number;
  weekly: number;
  monthly: number;
}

export interface BackupsResponse {
  enabled: boolean;
  interval_seconds: number;
  retention: BackupRetention;
  items: BackupRun[];
}

export const FALLBACK_LIMITS: Limits = {
  note_body_bytes: 2097152,
  title_chars: 512,
  folder_chars: 255,
  tags_max: 32,
  tag_chars: 64,
  push_ops_max: 100,
  push_body_bytes: 16777216,
  note_request_body_bytes: 4194304,
  pull_limit_default: 100,
  pull_limit_max: 500,
  list_limit_default: 50,
  list_limit_max: 200,
  backups_limit_default: 20,
  backups_limit_max: 50,
};
