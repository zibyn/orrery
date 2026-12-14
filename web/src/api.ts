// The console talks only to the public REST API, authenticated by the Session
// cookie (api.md §8).

export class ApiError extends Error {
  readonly status: number
  readonly code: string

  constructor(status: number, code: string, detail: string) {
    super(detail || code)
    this.status = status
    this.code = code
  }
}

export type Quota = {
  gpus: number
  sandboxes: number
}

export type User = {
  id: string
  name: string
  email: string | null
  is_admin: boolean
  machine: boolean
  quota: Quota
  created_at: string
  deleted_at: string | null
}

export type QuotaUsage = {
  gpus: { limit: number; used: number }
  sandboxes: { limit: number; used: number }
}

export type Token = {
  id: string
  kind: 'token' | 'session'
  name: string
  scope: 'read_only' | 'user' | 'admin'
  expires_at: string | null
  last_used_at: string | null
  created_at: string
  // Set in the caller's token list on the credential in use (api.md §8).
  current?: boolean
}

// The plaintext `token` is present only on creation (api.md §8).
export type CreatedToken = Token & { token: string }

export type Secret = {
  name: string
  updated_at: string
}

export type ListResponse<T> = {
  items: T[]
  next_cursor: string | null
}

export type SandboxState =
  | 'pending'
  | 'provisioning'
  | 'ready'
  | 'stopping'
  | 'stopped'
  | 'deleting'
  | 'deleted'
  | 'failed'

export type Sandbox = {
  id: string
  name: string
  labels: Record<string, string>
  runtime: 'container' | 'local'
  state: SandboxState
  cause: string | null
  // Safe startup diagnostics (api.md §3); absent on old records and servers.
  stage?: string | null
  reason?: string | null
  node_id: string | null
  snapshot: string
  cpu: number
  memory: number
  // Effective immutable disk hard ceiling in bytes; 0 is unlimited. Older
  // servers omit the field, so it stays optional here.
  disk?: number
  gpu?: { count: number; model?: string }
  idle_stop: number
  volumes?: SandboxVolume[]
  conditions: string[]
  queue_position?: number
  blocked_reason?: string
  created_at: string
}

export type CreateSandboxRequest = {
  name: string
  snapshot?: string
  cpu: number
  memory: number
  // Omit for the deployment default; 0 is unlimited only when that default is
  // unlimited (api.md §3).
  disk?: number
  gpu?: { count: number; model?: string }
  volumes?: SandboxVolumeRequest[]
  idle_stop?: number
}

// `volume` is the Volume id in responses; a request may also give its name.
export type SandboxVolume = { volume: string; path: string; mode: VolumeMode }
// A create request names the Volume; its mode comes from the Volume.
export type SandboxVolumeRequest = { volume: string; path: string }

// A Volume is read-write (one holder) or read-only (many readers).
export type VolumeMode = 'rw' | 'ro'

export type Volume = {
  id: string
  name: string
  state: 'ready' | 'deleted'
  // Fixed at creation (api.md §3).
  mode: VolumeMode
  // The Generation a new mount pins; null until the first commit. A write
  // names it as base_generation_id.
  head_generation_id: string | null
  // The Sandbox holding the Volume, if any (api.md §3).
  held_by: string | null
  // From the head Generation; null until the first commit.
  committed_at: string | null
  size: number
  // Migrated from a Workspace whose directory is still on its Node: the
  // content shows up after a Sandbox mounting it starts there and commits.
  pending_migration: boolean
  created_at: string
  deleted_at: string | null
}

// One object an upload still needs, with its presigned PUT.
export type UploadPut = { sha256: string; url: string }

export type VolumeUpload = {
  upload_id: string
  expires_at: string
  puts: UploadPut[]
}

export type VolumeCommit = { generation_id: string; size: number }

export type Snapshot = {
  id: string
  owner_id: string | null
  name: string
  current_version_id: string | null
  created_at: string | null
  deleted_at?: string
}

export type CreateSnapshotVersionRequest =
  | { import: { ref: string; auth_secret?: string } }
  | {
      build: {
        dockerfile: string
        base?: string
        contexts?: Record<string, string>
        secrets?: Record<string, string>
      }
    }

export type SnapshotVersionState = 'building' | 'ready' | 'failed' | 'cancelled'

export type SnapshotVersion = {
  id: string
  snapshot_id: string
  digest: string | null
  state: SnapshotVersionState
  cause: string | null
  source: 'import' | 'build'
  build_sandbox_id?: string
  build_exec_id?: string
  provenance?: Record<string, unknown>
  // The body this version was created from; absent on older versions.
  request?: CreateSnapshotVersionRequest
  created_at: string | null
}

export type Resource = {
  id: string
  name: string
  current_version_id: string | null
  created_at: string
  deleted_at: string | null
}

export type ResourceVersionState = 'pending' | 'ready' | 'failed' | 'unavailable'

export type ResourceVersion = {
  id: string
  resource_id: string
  address: string | null
  size: number
  state: ResourceVersionState
  cause: string | null
  // {source: 'upload'}, {source: 'sandbox', sandbox: {id, path}} or
  // {source: 'volume', volume: {id, path, generation_id}}.
  provenance: Record<string, unknown>
  created_at: string
  expires_at: string | null
}

export type ManifestEntry = {
  path: string
  type: 'file' | 'dir' | 'symlink'
  size?: number
  sha256?: string
  // Block digests of a file over 4 MiB; such a file is not one object.
  blocks?: string[]
  executable?: boolean
  target?: string
}

export type ExecState = 'pending' | 'running' | 'canceling' | 'finished'

export type ExecResult = {
  cause: string
  // Safe diagnostic enums (api.md §3); absent when unconfirmed or old.
  stage?: string | null
  reason?: string | null
  exit_code?: number
  signal?: number
}

export type Exec = {
  id: string
  sandbox_id: string
  argv: string[]
  cwd: string
  timeout: number | null
  state: ExecState
  result: ExecResult | null
  log_truncated: boolean
  accepted_at: string
  started_at: string | null
  finished_at: string | null
  deadline_at: string | null
}

// GET /sandboxes/{id}/usage (api.md §3). Every measurement may be null, which
// means unknown, never zero; `freshness` is fresh, stale or unavailable.
export type SandboxGPUUsage = {
  uuid: string
  utilization_percent: number | null
  memory_used_bytes: number | null
  memory_total_bytes: number | null
}

export type SandboxUsage = {
  sampled_at: string | null
  freshness: 'fresh' | 'stale' | 'unavailable'
  cpu_cores: number | null
  memory_bytes: number | null
  memory_limit_bytes: number | null
  gpus: SandboxGPUUsage[]
  disk_bytes: number | null
  unavailable: string[]
}

export type ExecOutputFrame = {
  seq: number
  stream: 'stdout' | 'stderr' | 'truncated'
  data: string
  encoding?: 'base64'
}

export type ExecResultFrame = ExecResult & {
  type: 'result'
  log_truncated: boolean
}

export type PtyExitFrame = ExecResult & {
  type: 'exit'
}

export type CreateExecRequest = {
  argv: string[]
  env?: Record<string, string>
  cwd?: string
  timeout?: number
  stdin?: string
  pty?: { rows: number; cols: number }
}

export type CapacityGPU = {
  model: string
  total: number
  allocated: number
}

export type CapacityPool = {
  total: number
  allocated: number
}

// CPU cores or memory bytes, split as admission splits them.
// gpu_pool is null on a Node without GPUs.
export type CapacityPools = {
  gpu_pool: CapacityPool | null
  general_pool: CapacityPool
}

export type CapacityNode = {
  node_id: string
  name: string
  status: string
  gpus: CapacityGPU[]
  // null until the Node reports hardware
  cpu: CapacityPools | null
  memory: CapacityPools | null
  disk: { total: number; free: number; watermark: number } | null
}

export type Node = {
  id: string
  name: string
  status: 'ready' | 'paused' | 'unavailable' | 'outdated' | 'lost'
  status_reason: 'heartbeat_stale' | 'runtime_unhealthy' | 'capability_missing' | null
  paused: boolean
  lost_at: string | null
  agent_version: string | null
  proto_major: number | null
  proto_minor: number | null
  last_seen_at: string | null
  runtime_health: string | null
  capabilities: unknown
  hardware: unknown
  gpus: { uuid: string; model: string }[]
  created_at: string
}

export type AuditRecord = {
  id: number
  at: string
  actor_user_id: string | null
  actor_name: string | null
  actor_token_id: string | null
  action: string
  target_type: string
  target_id: string
  correlation_id: string | null
  detail: unknown
}

export type FileEntry = {
  path: string
  name: string
  type: 'file' | 'dir' | 'symlink' | 'other'
  size: number
  mode: number
  mod_time: string
  link_target?: string
}

export type PortTicket = { url: string }

type Problem = { code?: string; detail?: string }

async function problemError(res: Response): Promise<ApiError> {
  const problem: Problem = await res.json().catch(() => ({}))
  return new ApiError(res.status, problem.code ?? 'internal', problem.detail ?? res.statusText)
}

async function send(method: string, path: string, init?: RequestInit): Promise<Response> {
  const res = await fetch(`/api/v1${path}`, {
    method,
    credentials: 'include',
    ...init,
  })
  if (!res.ok) throw await problemError(res)
  return res
}

export async function api<T>(
  method: string,
  path: string,
  body?: unknown,
  headers?: Record<string, string>,
): Promise<T> {
  const res = await send(
    method,
    path,
    body === undefined
      ? { headers }
      : { headers: { 'Content-Type': 'application/json', ...headers }, body: JSON.stringify(body) },
  )
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

// listAll follows next_cursor until the server reports no more pages, so a
// list is complete however many items it holds (api.md pagination).
export async function listAll<T>(path: string): Promise<T[]> {
  const items: T[] = []
  let cursor: string | null = null
  do {
    const params = new URLSearchParams({ limit: '200' })
    if (cursor) params.set('cursor', cursor)
    const page: ListResponse<T> = await api('GET', `${path}${path.includes('?') ? '&' : '?'}${params}`)
    items.push(...page.items)
    cursor = page.next_cursor
  } while (cursor)
  return items
}

// File uploads send the File itself as the raw request body; the server
// answers 204, so the caller has no JSON to parse (api.md §5).
export async function apiRaw(method: string, path: string, body?: BodyInit): Promise<void> {
  await send(method, path, { body })
}

export function getMe(): Promise<User> {
  return api('GET', '/users/me')
}
