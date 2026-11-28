import { useEffect, useState } from 'react'

type Readiness = {
  ready: boolean
  degraded: boolean
  generation: number
}

type State =
  | { kind: 'loading' }
  | { kind: 'starting' }
  | { kind: 'ok'; body: Readiness }
  | { kind: 'error'; message: string }

function App() {
  const [state, setState] = useState<State>({ kind: 'loading' })

  useEffect(() => {
    const ctrl = new AbortController()
    fetch('/readyz', { signal: ctrl.signal, cache: 'no-store' })
      .then(async (res) => {
        if (res.status === 503) {
          setState({ kind: 'starting' })
          return
        }
        if (!res.ok) throw new Error(`HTTP ${res.status}`)
        setState({ kind: 'ok', body: (await res.json()) as Readiness })
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return
        setState({ kind: 'error', message: String(err) })
      })
    return () => ctrl.abort()
  }, [])

  return (
    <main>
      <h1>RouteRewind</h1>
      {state.kind === 'loading' && <p>loading…</p>}
      {state.kind === 'starting' && <p>starting…</p>}
      {state.kind === 'ok' && <pre>{JSON.stringify(state.body, null, 2)}</pre>}
      {state.kind === 'error' && <p role="alert">error: {state.message}</p>}
    </main>
  )
}

export default App
