import { useCallback, useEffect, useState } from 'react'
import { fetchReady, type Readiness } from './api.ts'
import { Lookup } from './Lookup.tsx'

const RETRY_INTERVAL_MS = 2000
const RETRY_MAX_DURATION_MS = 30_000

type ReadyState =
  | { kind: 'loading' }
  | { kind: 'starting'; timedOut: boolean }
  | { kind: 'ready'; body: Readiness }
  | { kind: 'error'; message: string }

function App() {
  const [readyState, setReadyState] = useState<ReadyState>({ kind: 'loading' })
  const [pollEpoch, setPollEpoch] = useState(0)

  const retryNow = useCallback(() => {
    setReadyState({ kind: 'loading' })
    setPollEpoch((n) => n + 1)
  }, [])

  useEffect(() => {
    const ctrl = new AbortController()
    const startedAt = Date.now()
    let timerId: number | undefined

    async function check() {
      try {
        const res = await fetchReady(ctrl.signal)
        if (ctrl.signal.aborted) return

        if (res.kind === 'ready') {
          setReadyState({ kind: 'ready', body: res.body })
          return
        }

        const elapsed = Date.now() - startedAt
        if (elapsed >= RETRY_MAX_DURATION_MS) {
          setReadyState({ kind: 'starting', timedOut: true })
          return
        }

        setReadyState({ kind: 'starting', timedOut: false })
        timerId = window.setTimeout(() => {
          void check()
        }, RETRY_INTERVAL_MS)
      } catch (err: unknown) {
        if (ctrl.signal.aborted) return
        setReadyState({
          kind: 'error',
          message: err instanceof Error ? err.message : String(err),
        })
      }
    }

    void check()

    return () => {
      ctrl.abort()
      if (timerId !== undefined) {
        window.clearTimeout(timerId)
      }
    }
  }, [pollEpoch])

  return (
    <div className="app-shell">
      <header className="site-header">
        <div className="header-inner">
          <div className="brand">
            <h1>RouteRewind</h1>
          </div>
          <div className="header-status" aria-live="polite">
            {readyState.kind === 'loading' && (
              <span className="status-pill status-muted">Status: checking…</span>
            )}
            {readyState.kind === 'starting' && (
              <span className="status-group">
                <span className="status-pill status-warn">
                  Status: starting… (cold start)
                  {readyState.timedOut ? ' — retry window elapsed (30 s)' : ''}
                </span>
                {readyState.timedOut && (
                  <button type="button" className="secondary-btn" onClick={retryNow}>
                    Retry
                  </button>
                )}
              </span>
            )}
            {readyState.kind === 'ready' && (
              <span className="status-group">
                <span className="status-pill status-ok">
                  Generation: {readyState.body.generation}
                </span>
                {readyState.body.degraded && (
                  <span className="status-pill status-warn">
                    Degraded: serving previous generation
                  </span>
                )}
              </span>
            )}
            {readyState.kind === 'error' && (
              <span className="status-group" role="alert">
                <span className="status-pill status-error">
                  Status error: {readyState.message}
                </span>
                <button type="button" className="secondary-btn" onClick={retryNow}>
                  Retry
                </button>
              </span>
            )}
          </div>
        </div>
      </header>

      <main className="main-content">
        <Lookup />
      </main>

      <footer className="site-footer">
        <p>RouteViews BGP routing archives (CC BY 4.0). Times shown in UTC.</p>
      </footer>
    </div>
  )
}

export default App
