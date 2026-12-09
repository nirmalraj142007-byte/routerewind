export type Readiness = {
  ready: boolean
  degraded: boolean
  generation: number
}

export type ReadinessResult =
  | { kind: 'ready'; body: Readiness }
  | { kind: 'starting'; body: Readiness | null }

export type LookupPayload = {
  ip: string
  t: string
  dataset: string
  prefix: string | null
  origins: number[]
  since: string
  until: string
  gap: boolean
  stale: boolean
  // null only for a miss (prefix === null); 1..peers_total for a hit
  peers_seen: number | null
  peers_total: number
  collector: string
  generation: number
  time_basis: string
  semantics: string
}

export type LookupResult = LookupPayload & {
  server_ms: number | null
}

type ErrorEnvelope = {
  error?: {
    code?: string
    message?: string
    field?: string
  }
}

export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly field: string | undefined
  readonly serverMs: number | null

  constructor(
    status: number,
    code: string,
    message: string,
    field?: string,
    serverMs: number | null = null,
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.field = field
    this.serverMs = serverMs
  }
}

/**
 * Parses `Server-Timing: app;dur=<ms>` and returns the duration in ms, or null.
 */
export function parseServerTiming(header: string | null): number | null {
  if (!header) return null
  const entries = header.split(',')
  for (const entry of entries) {
    const trimmed = entry.trim()
    if (!/^app\s*;/i.test(trimmed)) continue
    const match = /(?:^|;)\s*dur=([0-9]+(?:\.[0-9]+)?)/i.exec(trimmed)
    if (match) {
      const value = Number(match[1])
      return Number.isFinite(value) ? value : null
    }
  }
  return null
}

export async function fetchReady(signal?: AbortSignal): Promise<ReadinessResult> {
  const res = await fetch('/readyz', { signal, cache: 'no-store' })
  if (res.status === 503) {
    try {
      const body = (await res.json()) as Readiness
      return { kind: 'starting', body }
    } catch {
      return { kind: 'starting', body: null }
    }
  }
  if (!res.ok) {
    throw new ApiError(res.status, 'readyz_error', `HTTP ${res.status} from /readyz`)
  }
  const body = (await res.json()) as Readiness
  return { kind: 'ready', body }
}

export async function fetchLookup(
  params: { ip: string; t: string; dataset?: string },
  signal?: AbortSignal,
): Promise<LookupResult> {
  const qs = new URLSearchParams({
    ip: params.ip,
    t: params.t,
  })
  if (params.dataset) {
    qs.set('dataset', params.dataset)
  }

  const res = await fetch(`/v1/lookup?${qs.toString()}`, {
    signal,
    cache: 'no-store',
  })
  const serverMs = parseServerTiming(res.headers.get('Server-Timing'))

  if (!res.ok) {
    let code = 'http_error'
    let message = `Request failed with HTTP ${res.status}`
    let field: string | undefined
    try {
      const parsed = (await res.json()) as ErrorEnvelope
      if (parsed.error) {
        if (typeof parsed.error.code === 'string' && parsed.error.code !== '') {
          code = parsed.error.code
        }
        if (typeof parsed.error.message === 'string' && parsed.error.message !== '') {
          message = parsed.error.message
        }
        if (typeof parsed.error.field === 'string' && parsed.error.field !== '') {
          field = parsed.error.field
        }
      }
    } catch {
      // Non-JSON error body; keep generic message.
    }
    throw new ApiError(res.status, code, message, field, serverMs)
  }

  const payload = (await res.json()) as LookupPayload
  return {
    ...payload,
    server_ms: serverMs,
  }
}

export function isValidIPv4(raw: string): boolean {
  const parts = raw.split('.')
  if (parts.length !== 4) return false
  for (const part of parts) {
    if (!/^(0|[1-9]\d{0,2})$/.test(part)) return false
    if (Number(part) > 255) return false
  }
  return true
}
