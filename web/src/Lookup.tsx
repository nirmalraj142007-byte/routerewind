import { useEffect, useRef, useState } from 'react'
import { ApiError, fetchLookup, isValidIPv4, type LookupPayload, type LookupResult } from './api.ts'

const MAX_BULK_IPS = 100
const BULK_CONCURRENCY = 4
const SAMPLE_DAY_NOON_UTC = '2026-11-28T12:00:00Z'

type BulkRow = {
  lineNumber: number
  ip: string
  state: 'queued' | 'loading' | 'done' | 'invalid' | 'error'
  result?: LookupResult
  error?: string
}

type ViewState =
  | { kind: 'idle' }
  | { kind: 'single_loading' }
  | { kind: 'single_result'; result: LookupResult }
  | { kind: 'bulk'; rows: BulkRow[]; totalValid: number; completedValid: number; running: boolean }

function formatUtcIsoSeconds(msSinceEpoch: number): string {
  return new Date(msSinceEpoch).toISOString().replace(/\.\d{3}Z$/, 'Z')
}

function nowMinus21DaysUtc(): string {
  return formatUtcIsoSeconds(Date.now() - 21 * 86_400_000)
}

function formatOrigins(origins: number[]): string {
  if (origins.length === 0) return '—'
  return origins.map((asn) => `AS${asn}`).join(', ')
}

// "N of M" for a hit; "—" only for a miss, where no peer saw an announcement.
function formatPeersSeen(res: LookupPayload): string {
  if (res.prefix === null || res.peers_seen === null) return '—'
  return `${res.peers_seen} of ${res.peers_total}`
}

function formatServerMs(ms: number | null): string {
  return ms === null ? '—' : `${ms.toFixed(2)} ms`
}

export function Lookup() {
  const [ipText, setIpText] = useState('')
  const [timeText, setTimeText] = useState(SAMPLE_DAY_NOON_UTC)
  const [ipError, setIpError] = useState<string | null>(null)
  const [tError, setTError] = useState<string | null>(null)
  const [formError, setFormError] = useState<string | null>(null)
  const [retryHint, setRetryHint] = useState<string | null>(null)
  const [view, setView] = useState<ViewState>({ kind: 'idle' })

  const activeAbortRef = useRef<AbortController | null>(null)

  useEffect(() => {
    return () => {
      activeAbortRef.current?.abort()
    }
  }, [])

  function clearFeedback() {
    setIpError(null)
    setTError(null)
    setFormError(null)
    setRetryHint(null)
  }

  function applySingleError(err: unknown) {
    if (err instanceof ApiError) {
      if (err.status === 400 || err.status === 422) {
        if (err.field === 'ip') {
          setIpError(err.message)
          return
        }
        if (err.field === 't') {
          setTError(err.message)
          return
        }
        setFormError(err.field ? `${err.field}: ${err.message}` : err.message)
        return
      }
      if (err.status === 503) {
        setRetryHint(
          `Service temporarily unavailable (503): ${err.message}. The index may still be loading — wait a few seconds and retry.`,
        )
        return
      }
      setFormError(`HTTP ${err.status}: ${err.message}`)
      return
    }
    setFormError(err instanceof Error ? err.message : String(err))
  }

  async function runSingle(ip: string, t: string, signal: AbortSignal) {
    setView({ kind: 'single_loading' })
    try {
      const result = await fetchLookup({ ip, t }, signal)
      if (signal.aborted) return
      setView({ kind: 'single_result', result })
    } catch (err: unknown) {
      if (signal.aborted) return
      setView({ kind: 'idle' })
      applySingleError(err)
    }
  }

  async function runBulk(lines: string[], t: string, ctrl: AbortController) {
    const initialRows: BulkRow[] = lines.map((line, idx) => {
      if (!isValidIPv4(line)) {
        return {
          lineNumber: idx + 1,
          ip: line,
          state: 'invalid',
          error: 'Invalid IPv4 address (IPv4 only)',
        }
      }
      return {
        lineNumber: idx + 1,
        ip: line,
        state: 'queued',
      }
    })

    const validIndices: number[] = []
    for (let i = 0; i < initialRows.length; i++) {
      if (initialRows[i].state === 'queued') {
        validIndices.push(i)
      }
    }

    const invalidCount = initialRows.length - validIndices.length
    if (invalidCount > 0) {
      setIpError(
        `${invalidCount} of ${initialRows.length} lines are invalid IPv4 addresses (shown as errors in the table below).`,
      )
    }

    if (validIndices.length === 0) {
      setView({
        kind: 'bulk',
        rows: initialRows,
        totalValid: 0,
        completedValid: 0,
        running: false,
      })
      return
    }

    const rowsState = [...initialRows]
    let completed = 0
    let cursor = 0
    let abortedDueToT = false

    setView({
      kind: 'bulk',
      rows: [...rowsState],
      totalValid: validIndices.length,
      completedValid: 0,
      running: true,
    })

    const updateView = (running: boolean) => {
      if (ctrl.signal.aborted && !abortedDueToT) return
      setView({
        kind: 'bulk',
        rows: [...rowsState],
        totalValid: validIndices.length,
        completedValid: completed,
        running,
      })
    }

    async function worker() {
      while (!ctrl.signal.aborted) {
        const nextPos = cursor
        if (nextPos >= validIndices.length) return
        cursor += 1
        const rowIndex = validIndices[nextPos]
        const targetIp = rowsState[rowIndex].ip

        rowsState[rowIndex] = { ...rowsState[rowIndex], state: 'loading' }
        updateView(true)

        try {
          const result = await fetchLookup({ ip: targetIp, t }, ctrl.signal)
          if (ctrl.signal.aborted) return
          rowsState[rowIndex] = {
            ...rowsState[rowIndex],
            state: 'done',
            result,
          }
          completed += 1
          updateView(true)
        } catch (err: unknown) {
          if (ctrl.signal.aborted) return
          completed += 1
          if (err instanceof ApiError) {
            if ((err.status === 400 || err.status === 422) && err.field === 't') {
              abortedDueToT = true
              setTError(err.message)
              rowsState[rowIndex] = {
                ...rowsState[rowIndex],
                state: 'error',
                error: err.message,
              }
              for (let i = 0; i < rowsState.length; i++) {
                if (rowsState[i].state === 'queued' || rowsState[i].state === 'loading') {
                  rowsState[i] = {
                    ...rowsState[i],
                    state: 'error',
                    error: err.message,
                  }
                }
              }
              ctrl.abort()
              return
            }
            if (err.status === 503) {
              setRetryHint(
                `Service temporarily unavailable (503): ${err.message}. Wait a few seconds and retry.`,
              )
            }
            rowsState[rowIndex] = {
              ...rowsState[rowIndex],
              state: 'error',
              error: err.message,
            }
          } else {
            rowsState[rowIndex] = {
              ...rowsState[rowIndex],
              state: 'error',
              error: err instanceof Error ? err.message : String(err),
            }
          }
          updateView(true)
        }
      }
    }

    const workerCount = Math.min(BULK_CONCURRENCY, validIndices.length)
    await Promise.all(Array.from({ length: workerCount }, () => worker()))

    if (!ctrl.signal.aborted || abortedDueToT) {
      setView({
        kind: 'bulk',
        rows: [...rowsState],
        totalValid: validIndices.length,
        completedValid: completed,
        running: false,
      })
    }
  }

  function submitLookup() {
    activeAbortRef.current?.abort()
    clearFeedback()

    const lines = ipText
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter((line) => line.length > 0)

    if (lines.length === 0) {
      setIpError('Enter an IPv4 address (or paste up to 100 IPv4 addresses, one per line).')
      setView({ kind: 'idle' })
      return
    }

    if (lines.length > MAX_BULK_IPS) {
      setIpError(`Too many IP addresses (${lines.length} lines). Maximum is ${MAX_BULK_IPS}.`)
      setView({ kind: 'idle' })
      return
    }

    const trimmedTime = timeText.trim()
    if (trimmedTime.length === 0) {
      setTError('Time (UTC) is required.')
      setView({ kind: 'idle' })
      return
    }

    const ctrl = new AbortController()
    activeAbortRef.current = ctrl

    if (lines.length === 1) {
      void runSingle(lines[0], trimmedTime, ctrl.signal)
    } else {
      void runBulk(lines, trimmedTime, ctrl)
    }
  }

  function handleSubmit(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault()
    submitLookup()
  }

  const isBusy = view.kind === 'single_loading' || (view.kind === 'bulk' && view.running)
  const firstBulkResult =
    view.kind === 'bulk' ? view.rows.find((row) => row.result !== undefined)?.result : undefined

  return (
    <section aria-labelledby="lookup-heading" className="lookup-section">
      <div className="section-head">
        <h2 id="lookup-heading">Origin Lookup</h2>
        <p className="muted">
          Query which origin AS announced an IPv4 address at a UTC timestamp, or paste up to 100
          IPv4 addresses (one per line).
        </p>
      </div>

      <form onSubmit={handleSubmit} className="lookup-form" noValidate>
        <div className="field">
          <label htmlFor="ip-input">IPv4 address(es)</label>
          <textarea
            id="ip-input"
            name="ip"
            rows={3}
            value={ipText}
            onChange={(e) => setIpText(e.target.value)}
            placeholder="8.8.8.8&#10;1.1.1.1"
            aria-invalid={ipError ? 'true' : 'false'}
            aria-describedby={ipError ? 'ip-error' : 'ip-hint'}
            spellCheck={false}
          />
          <p id="ip-hint" className="field-hint">
            Single IPv4 address or pasted list (one per line, max {MAX_BULK_IPS}, IPv4 only).
          </p>
          {ipError && (
            <p id="ip-error" className="field-error" role="alert">
              Error: {ipError}
            </p>
          )}
        </div>

        <div className="field">
          <label htmlFor="time-input">Time (UTC)</label>
          <input
            id="time-input"
            name="t"
            type="text"
            value={timeText}
            onChange={(e) => setTimeText(e.target.value)}
            placeholder={SAMPLE_DAY_NOON_UTC}
            aria-invalid={tError ? 'true' : 'false'}
            aria-describedby={tError ? 't-error' : 't-hint'}
            spellCheck={false}
          />
          <div className="chips" role="group" aria-label="Time presets">
            <button
              type="button"
              className="chip"
              onClick={() => {
                setTError(null)
                setTimeText(nowMinus21DaysUtc())
              }}
            >
              now - 21 days
            </button>
            <button
              type="button"
              className="chip"
              onClick={() => {
                setTError(null)
                setTimeText(SAMPLE_DAY_NOON_UTC)
              }}
            >
              sample day noon
            </button>
          </div>
          <p id="t-hint" className="field-hint">
            UTC RFC 3339 timestamp (e.g. {SAMPLE_DAY_NOON_UTC}) or Unix seconds.
          </p>
          {tError && (
            <p id="t-error" className="field-error" role="alert">
              Error: {tError}
            </p>
          )}
        </div>

        <div className="form-actions">
          <button type="submit" className="primary-btn" disabled={isBusy}>
            {isBusy ? 'Looking up…' : 'Look up'}
          </button>
        </div>
      </form>

      {formError && (
        <div className="banner banner-error" role="alert">
          <strong>Lookup error:</strong> {formError}
        </div>
      )}

      {retryHint && (
        <div className="banner banner-warn" role="alert">
          <p>{retryHint}</p>
          <button type="button" className="secondary-btn" onClick={submitLookup} disabled={isBusy}>
            Retry lookup
          </button>
        </div>
      )}

      {view.kind === 'single_loading' && (
        <div className="card" aria-live="polite">
          <p className="muted">Running lookup…</p>
        </div>
      )}

      {view.kind === 'single_result' && (
        <article className="card result-card" aria-live="polite" aria-label="Lookup result">
          <div className="card-header">
            <h3>Lookup Result</h3>
            <div className="badges">
              <span className={view.result.prefix === null ? 'badge badge-muted' : 'badge badge-ok'}>
                {view.result.prefix === null ? 'Status: Unannounced' : 'Status: Announced'}
              </span>
              {view.result.gap && (
                <span className="badge badge-warn">Gap: collector data missing</span>
              )}
              {view.result.stale && (
                <span className="badge badge-warn">Stale: data may be outdated</span>
              )}
            </div>
          </div>

          <dl className="kv-grid">
            <div className="kv-item">
              <dt>Prefix</dt>
              <dd className="mono">
                {view.result.prefix === null
                  ? 'No announced prefix covers this IP at t'
                  : view.result.prefix}
              </dd>
            </div>
            <div className="kv-item">
              <dt>Origin AS</dt>
              <dd className="mono">{formatOrigins(view.result.origins)}</dd>
            </div>
            <div className="kv-item">
              <dt>Since – Until (UTC)</dt>
              <dd className="mono">
                {view.result.prefix === null
                  ? '—'
                  : `${view.result.since} – ${view.result.until}`}
              </dd>
            </div>
            <div className="kv-item">
              <dt>Time basis</dt>
              <dd>{view.result.time_basis}</dd>
            </div>
            <div className="kv-item">
              <dt>Queried IP</dt>
              <dd className="mono">{view.result.ip}</dd>
            </div>
            <div className="kv-item">
              <dt>Queried time (UTC)</dt>
              <dd className="mono">{view.result.t}</dd>
            </div>
            <div className="kv-item">
              <dt>Peers seen</dt>
              <dd className="mono">{formatPeersSeen(view.result)}</dd>
            </div>
            <div className="kv-item">
              <dt>Semantics</dt>
              <dd>{view.result.semantics}</dd>
            </div>
            <div className="kv-item">
              <dt>Peers total</dt>
              <dd className="mono">{view.result.peers_total}</dd>
            </div>
            <div className="kv-item">
              <dt>Collector</dt>
              <dd className="mono">{view.result.collector}</dd>
            </div>
            <div className="kv-item">
              <dt>Dataset</dt>
              <dd className="mono">{view.result.dataset}</dd>
            </div>
            <div className="kv-item">
              <dt>Generation</dt>
              <dd className="mono">{view.result.generation}</dd>
            </div>
            <div className="kv-item">
              <dt>Server latency</dt>
              <dd className="mono">{formatServerMs(view.result.server_ms)}</dd>
            </div>
            <div className="kv-item">
              <dt>Coverage gap</dt>
              <dd>{view.result.gap ? 'Yes (gap in collector data)' : 'No'}</dd>
            </div>
            <div className="kv-item">
              <dt>Stale</dt>
              <dd>{view.result.stale ? 'Yes' : 'No'}</dd>
            </div>
          </dl>
        </article>
      )}

      {view.kind === 'bulk' && (
        <section className="card bulk-card" aria-live="polite" aria-label="Bulk lookup results">
          <div className="card-header">
            <h3>
              Bulk Lookup ({view.rows.length} {view.rows.length === 1 ? 'line' : 'lines'})
            </h3>
            <p className="muted">
              {view.running
                ? `Completed ${view.completedValid} of ${view.totalValid} valid IPv4 lookups (max ${BULK_CONCURRENCY} in flight)…`
                : `Completed ${view.completedValid} of ${view.totalValid} valid IPv4 lookups.`}
            </p>
          </div>

          {firstBulkResult && (
            <dl className="bulk-meta">
              <div>
                <dt>Queried time (UTC)</dt>
                <dd className="mono">{firstBulkResult.t}</dd>
              </div>
              <div>
                <dt>Time basis</dt>
                <dd>{firstBulkResult.time_basis}</dd>
              </div>
              <div>
                <dt>Collector</dt>
                <dd className="mono">{firstBulkResult.collector}</dd>
              </div>
              <div>
                <dt>Dataset</dt>
                <dd className="mono">{firstBulkResult.dataset}</dd>
              </div>
            </dl>
          )}

          <div className="table-wrap">
            <table className="results-table">
              <thead>
                <tr>
                  <th scope="col">Line</th>
                  <th scope="col">IP</th>
                  <th scope="col">Status</th>
                  <th scope="col">Prefix / Detail</th>
                  <th scope="col">Origin AS</th>
                  <th scope="col">Since – Until (UTC)</th>
                  <th scope="col">Peers seen</th>
                  <th scope="col">Gen</th>
                  <th scope="col">Server ms</th>
                </tr>
              </thead>
              <tbody>
                {view.rows.map((row) => {
                  const res = row.result
                  let statusLabel = 'Queued'
                  let detailText = '—'
                  if (row.state === 'loading') {
                    statusLabel = 'Looking up…'
                  } else if (row.state === 'invalid') {
                    statusLabel = 'Invalid IP'
                    detailText = row.error ?? 'Invalid IPv4 address'
                  } else if (row.state === 'error') {
                    statusLabel = 'Error'
                    detailText = row.error ?? 'Lookup failed'
                  } else if (row.state === 'done' && res) {
                    statusLabel = res.prefix === null ? 'No prefix' : 'Announced'
                    if (res.gap) statusLabel += ' (gap)'
                    if (res.stale) statusLabel += ' (stale)'
                    detailText =
                      res.prefix === null ? 'No announced prefix covers this IP at t' : res.prefix
                  }

                  return (
                    <tr key={`${row.lineNumber}-${row.ip}`}>
                      <td className="mono">{row.lineNumber}</td>
                      <td className="mono">{row.ip}</td>
                      <td>{statusLabel}</td>
                      <td className={res?.prefix ? 'mono' : undefined}>{detailText}</td>
                      <td className="mono">{res ? formatOrigins(res.origins) : '—'}</td>
                      <td className="mono">
                        {res && res.prefix !== null ? `${res.since} – ${res.until}` : '—'}
                      </td>
                      <td className="mono">
                        {res ? formatPeersSeen(res) : '—'}
                      </td>
                      <td className="mono">{res ? res.generation : '—'}</td>
                      <td className="mono">{res ? formatServerMs(res.server_ms) : '—'}</td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        </section>
      )}
    </section>
  )
}
