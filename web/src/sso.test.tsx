import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryHistory, RouterProvider } from '@tanstack/react-router'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { setCsrfToken } from '@/api/client'
import { leaveFor } from '@/lib/leave'
import { createAppRouter } from '@/router'
import { installFakeEventSource } from '@/test/fakeEventSource'
import { adminSession, error, fakeSidecar, json } from '@/test/fakeSidecar'

vi.mock('@/lib/leave', () => ({ leaveFor: vi.fn() }))

function renderApp(path: string) {
  setCsrfToken('')
  installFakeEventSource()
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createAppRouter(queryClient, createMemoryHistory({ initialEntries: [path] }))
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
  return router
}

beforeEach(() => {
  vi.mocked(leaveFor).mockClear()
})

describe('single sign-on', () => {
  it('is not offered while the server has it off', async () => {
    fakeSidecar()
    renderApp('/')
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /SSO/ })).not.toBeInTheDocument()
  })

  it('shows the button text the admin set', async () => {
    fakeSidecar(
      {},
      {
        'GET /api/v1/setup': () =>
          json(200, { required: false, sso: true, ssoButton: 'Login with example.com' }),
      },
    )
    renderApp('/')
    expect(
      await screen.findByRole('button', { name: 'Login with example.com' }),
    ).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Sign in with SSO' })).not.toBeInTheDocument()
  })

  it('leaves for the provider, to come back to the page that was asked for', async () => {
    const { calls } = fakeSidecar(
      {},
      {
        'GET /api/v1/setup': () => json(200, { required: false, sso: true }),
        'POST /api/v1/auth/sso/begin': () =>
          json(200, { url: 'https://id.example.com/authorize?state=s' }),
      },
    )
    renderApp('/paths')
    await userEvent.setup().click(await screen.findByRole('button', { name: 'Sign in with SSO' }))
    await waitFor(() => {
      expect(leaveFor).toHaveBeenCalledWith('https://id.example.com/authorize?state=s')
    })
    expect(calls.find((c) => c.path === '/api/v1/auth/sso/begin')?.body).toEqual({
      returnTo: '/paths',
    })
  })

  it('hands the code and state to the sidecar, takes them out of the address bar, and goes on signed in', async () => {
    window.history.replaceState(null, '', '/sso/callback?code=c1&state=s1')
    const fake = fakeSidecar(
      {},
      {
        'POST /api/v1/auth/sso/finish': () => {
          fake.state.session = { ...adminSession, authMethod: 'sso' }
          return json(200, {
            purpose: 'login',
            returnTo: '/paths',
            session: { ...adminSession, authMethod: 'sso' },
          })
        },
      },
    )
    const router = renderApp('/sso/callback')
    expect(await screen.findByRole('heading', { name: 'Paths' })).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/paths')
    const finish = fake.calls.filter((c) => c.path === '/api/v1/auth/sso/finish')
    expect(finish).toHaveLength(1)
    expect(finish[0]?.body).toEqual({ code: 'c1', state: 's1', error: '' })
    expect(window.location.search).toBe('')
  })

  it("shows the sidecar's refusal", async () => {
    window.history.replaceState(null, '', '/sso/callback?code=c1&state=old')
    fakeSidecar(
      {},
      {
        'POST /api/v1/auth/sso/finish': () =>
          error(
            400,
            'sso_state',
            'This sign-in expired or was started in another browser. Start again.',
          ),
      },
    )
    renderApp('/sso/callback')
    expect(await screen.findByRole('alert')).toHaveTextContent('started in another browser')
  })
})
