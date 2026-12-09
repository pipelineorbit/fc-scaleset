import { StrictMode, useEffect, useState, type FormEvent } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryCache, QueryClient, QueryClientProvider, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity, ArrowRight, AudioLines, Boxes, CircleHelp, ClipboardList, LayoutDashboard, LockKeyhole,
  LogOut, Monitor, Moon, Server as ServerIcon, Sun, Workflow,
} from 'lucide-react'
import { BrowserRouter, Link, NavLink, Route, Routes, useLocation } from 'react-router-dom'
import { APIError, changeSession, dataOptions, readAPI } from './api/client'
import type { WebOverview } from './api/types'
import { PageTitle, QueryError, TextLink } from './components/ui'
import { Overview } from './pages/Overview'
import { Server, Servers } from './pages/Servers'
import { ScaleSet, ScaleSets } from './pages/ScaleSets'
import { Runner, Runners } from './pages/Runners'
import { Events, Jobs } from './pages/Activity'
import './base.css'
import styles from './shell.module.css'

const sessionKey = ['session'] as const
const queryClient = new QueryClient({
  queryCache: new QueryCache({
    onError(error, query) {
      if (query.queryKey[0] === 'api' && error instanceof APIError && error.status === 401) {
        queryClient.setQueryData(sessionKey, false)
      }
    },
  }),
  defaultOptions: { queries: {
    staleTime: 3000,
    retry: (attempt, error) => attempt < 1 && (!(error instanceof APIError) || error.status >= 500),
  } },
})

const sections = [
  { to: '/', name: 'Overview', icon: LayoutDashboard },
  { to: '/servers', name: 'Servers', icon: ServerIcon },
  { to: '/scalesets', name: 'Scale sets', icon: Boxes },
  { to: '/runners', name: 'Runners', icon: Workflow },
  { to: '/jobs', name: 'Jobs', icon: ClipboardList },
  { to: '/events', name: 'Events', icon: AudioLines },
]

type Theme = 'system' | 'light' | 'dark'

function ThemeControl() {
  const [theme, setTheme] = useState<Theme>(() => {
    const value = document.documentElement.dataset.theme
    return value === 'dark' || value === 'light' ? value : 'system'
  })
  const Icon = theme === 'system' ? Monitor : theme === 'light' ? Sun : Moon
  const next = theme === 'system' ? 'light' : theme === 'light' ? 'dark' : 'system'
  return <button className={styles.iconButton} type="button" title={`Theme: ${theme}. Switch to ${next}.`}
    aria-label={`Theme: ${theme}. Switch to ${next}.`} onClick={() => {
      document.documentElement.dataset.theme = next
      try { localStorage.setItem('fcs-theme', next) } catch { /* Storage is optional. */ }
      setTheme(next)
    }}>
    <Icon size={17} aria-hidden="true" />
  </button>
}

function Brand() {
  return <span className={styles.brand}>
    <span className={styles.mark} aria-hidden="true"><svg viewBox="0 0 32 32" fill="none">
      <path d="m16 4 11 6.3v11.4L16 28 5 21.7V10.3L16 4Z" stroke="currentColor" strokeWidth="1.55" strokeLinejoin="round" />
      <path d="m17.5 8-7.1 9h5l-1 7.1 7.3-10h-5l.8-6.1Z" fill="currentColor" />
    </svg></span>
    <span><strong>fc-scaleset</strong><small>FLEET CONSOLE</small></span>
  </span>
}

function Login() {
  const client = useQueryClient()
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => { document.title = 'Sign in · fc-scaleset' }, [])
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const form = event.currentTarget
    const password = new FormData(form).get('password')
    if (pending || typeof password !== 'string' || !password) return
    if (new TextEncoder().encode(password).length > 72) {
      setError('The password must be 72 bytes or fewer.')
      return
    }
    setError('')
    setPending(true)
    try {
      await changeSession('POST', password)
      form.reset()
      client.removeQueries({ queryKey: ['api'] })
      client.setQueryData(sessionKey, true)
    } catch (failure) {
      setError(failure instanceof APIError && failure.status === 401 ? 'That password is incorrect.'
        : failure instanceof APIError && failure.status === 429 ? 'Too many sign-in attempts. Wait a few minutes and try again.'
          : 'Could not sign in. Check the connection to the controller and try again.')
    } finally {
      setPending(false)
    }
  }
  return <main className={styles.login}>
    <div className={styles.loginTop}><Brand /><ThemeControl /></div>
    <div className={styles.loginStage}>
      <section className={styles.loginCard}>
        <span className={styles.loginIcon} aria-hidden="true"><LockKeyhole size={24} /></span>
        <p className={styles.eyebrow}>CONTROLLER ACCESS</p>
        <h1>Sign in to your fleet</h1>
        <p>Use the controller password to view servers, runners, and job activity.</p>
        <form onSubmit={submit} className={styles.loginForm}>
          <label htmlFor="password">Controller password</label>
          <input id="password" name="password" type="password" autoComplete="current-password" required
            aria-describedby={error ? 'sign-in-error' : undefined} disabled={pending} />
          {error && <p id="sign-in-error" className={styles.loginError} role="alert">{error}</p>}
          <button className={styles.primary} type="submit" disabled={pending}>{pending ? 'Signing in…' : 'Sign in'}<ArrowRight size={17} aria-hidden="true" /></button>
        </form>
      </section>
      <p className={styles.loginFooter}><Activity size={15} aria-hidden="true" /> Read-only controller dashboard</p>
    </div>
  </main>
}

function Unlisted() {
  return <><PageTitle title="Page not found" subtitle="This route isn’t part of the fleet console." /><TextLink to="/">Back to overview</TextLink></>
}

function Console() {
  const location = useLocation()
  const client = useQueryClient()
  const section = sections.find(item => item.to !== '/' && (location.pathname === item.to || location.pathname.startsWith(`${item.to}/`)))
  const [signingOut, setSigningOut] = useState(false)
  const [error, setError] = useState(false)

  useEffect(() => {
    const title = document.getElementById('page-title')
    title?.focus({ preventScroll: true })
    window.scrollTo({ top: 0 })
  }, [location.pathname])

  async function signOut() {
    setSigningOut(true)
    setError(false)
    try {
      await changeSession('DELETE')
    } catch (failure) {
      if (!(failure instanceof APIError) || failure.status !== 401) {
        setError(true)
        setSigningOut(false)
        return
      }
    }
    client.setQueryData(sessionKey, false)
  }

  return <div className={styles.layout}>
    <a href="#main" className={styles.skip}>Skip to content</a>
    <aside className={styles.sidebar}>
      <Link to="/" className={styles.home} aria-label="fc-scaleset overview"><Brand /></Link>
      <nav className={styles.navigation} aria-label="Fleet">
        <p className={styles.navLabel}>WORKSPACE</p>
        {sections.map(({ to, name, icon: Icon }) => <NavLink key={to} to={to} end={to === '/'}>
          <Icon size={18} aria-hidden="true" />{name}
        </NavLink>)}
      </nav>
      <div className={styles.sidebarBottom}><LockKeyhole size={14} aria-hidden="true" /> Read-only console</div>
    </aside>
    <div className={styles.workspace}>
      <header className={styles.topbar}>
        <p>Fleet <span aria-hidden="true">/</span> <strong>{location.pathname === '/' ? 'Overview' : section?.name ?? 'Page not found'}</strong></p>
        <div><ThemeControl /><button className={styles.signOut} type="button" disabled={signingOut} onClick={signOut}><LogOut size={16} aria-hidden="true" />{signingOut ? 'Signing out…' : 'Sign out'}</button></div>
      </header>
      <main id="main" tabIndex={-1} className={styles.main}>
        {error && <p className={styles.loginError} role="alert">Could not sign out. Try again.</p>}
        <Routes>
          <Route path="/" element={<Overview />} />
          <Route path="/servers" element={<Servers />} />
          <Route path="/servers/:name" element={<Server />} />
          <Route path="/scalesets" element={<ScaleSets />} />
          <Route path="/scalesets/:name" element={<ScaleSet />} />
          <Route path="/runners" element={<Runners />} />
          <Route path="/runners/:name" element={<Runner />} />
          <Route path="/jobs" element={<Jobs />} />
          <Route path="/events" element={<Events />} />
          <Route path="*" element={<Unlisted />} />
        </Routes>
      </main>
    </div>
  </div>
}

function App() {
  const client = useQueryClient()
  const query = useQuery({
    queryKey: sessionKey,
    queryFn: async ({ signal }) => {
      try {
        const data = await readAPI<WebOverview>('/overview', signal)
        client.setQueryData(dataOptions<WebOverview>('/overview').queryKey, data)
        return true
      } catch (error) {
        if (error instanceof APIError && error.status === 401) return false
        throw error
      }
    },
    staleTime: Infinity,
  })
  useEffect(() => {
    if (query.data === false) client.removeQueries({ queryKey: ['api'] })
  }, [client, query.data])
  if (query.data === false) return <Login />
  if (query.data === true) return <Console />
  return <main className={styles.login}>
    <div className={styles.loginTop}><Brand /><ThemeControl /></div>
    <div className={styles.loginStage}>{query.error
      ? <QueryError error={query.error} retry={query.refetch} />
      : <p className={styles.connecting} role="status"><CircleHelp size={19} aria-hidden="true" /> Connecting to the controller…</p>
    }</div>
  </main>
}

try {
  const savedTheme = localStorage.getItem('fcs-theme')
  if (savedTheme === 'system' || savedTheme === 'light' || savedTheme === 'dark') {
    document.documentElement.dataset.theme = savedTheme
  }
} catch { /* Storage is optional. */ }

createRoot(document.getElementById('root')!).render(
  <StrictMode><QueryClientProvider client={queryClient}><BrowserRouter><App /></BrowserRouter></QueryClientProvider></StrictMode>,
)
