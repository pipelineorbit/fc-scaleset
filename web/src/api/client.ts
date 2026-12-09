import { queryOptions, useQuery } from '@tanstack/react-query'
import { useSearchParams } from 'react-router-dom'

const apiRoot = '/api/v1'

export class APIError extends Error {
  constructor(readonly status: number) {
    super(`Request failed (${status})`)
  }
}

async function request(path: string, init: RequestInit = {}) {
  const response = await fetch(`${apiRoot}${path}`, {
    credentials: 'same-origin',
    ...init,
    headers: { Accept: 'application/json', ...init.headers },
  })
  if (!response.ok) throw new APIError(response.status)
  return response
}

export async function readAPI<T>(path: string, signal: AbortSignal): Promise<T> {
  const response = await request(path, { signal })
  return response.json()
}

export function changeSession(method: 'POST' | 'DELETE', password?: string) {
  return request('/session', {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: method === 'POST' ? JSON.stringify({ password }) : undefined,
  })
}

export function dataOptions<T>(path: string, interval = 5000) {
  return queryOptions({
    queryKey: ['api', path],
    queryFn: ({ signal }) => readAPI<T>(path, signal),
    refetchInterval: interval,
    refetchIntervalInBackground: false,
  })
}

export function useData<T>(path: string, interval?: number) {
  return useQuery(dataOptions<T>(path, interval))
}

export function withQuery(path: string, params: Record<string, string | undefined>) {
  const search = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value) search.set(key, value)
  }
  return search.size ? `${path}?${search}` : path
}

export const detailPath = (collection: string, name: string) => `/${collection}/${encodeURIComponent(name)}`

export function useListFilters() {
  const [params, setParams] = useSearchParams()
  const get = (key: string) => params.get(key) ?? ''
  const update = (key: string, value?: string) => {
    const next = new URLSearchParams(params)
    next.delete('before')
    if (value) next.set(key, value)
    else next.delete(key)
    setParams(next)
  }
  return { get, update }
}
