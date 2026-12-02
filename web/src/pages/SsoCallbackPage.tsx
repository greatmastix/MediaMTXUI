import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate } from '@tanstack/react-router'
import { useEffect, useRef, useState } from 'react'

import { accountQuery } from '@/api/account'
import { ApiError } from '@/api/client'
import { changeSession, sessionQuery, ssoFinish } from '@/api/sidecar'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'

// Where the identity provider sends the browser back: /sso/callback?code=…&state=…. The code and state are read once,
// taken out of the address bar (and so out of the history), and handed to the sidecar, which finishes the sign-in,
// the linking or the "Confirm it's you" that this browser started.

/** Only a path in this UI, as the sidecar already ensures. */
function sameSite(to: string) {
  return to.startsWith('/') && !to.startsWith('//') && !to.startsWith('/\\') ? to : '/'
}

function takeParams() {
  const q = new URLSearchParams(window.location.search)
  const params = {
    code: q.get('code') ?? '',
    state: q.get('state') ?? '',
    error: q.get('error') ?? '',
  }
  window.history.replaceState(null, '', window.location.pathname)
  return params
}

export function SsoCallbackPage() {
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const [params] = useState(takeParams)
  const started = useRef(false)
  const finish = useMutation({
    mutationFn: async () => {
      // A fresh page load: linking and "Confirm it's you" finish inside the signed-in session, whose CSRF token
      // comes with it.
      await queryClient.query({ ...sessionQuery, staleTime: 'static' })
      return ssoFinish(params)
    },
    onSuccess: async (res) => {
      if (res.session) changeSession(queryClient, res.session)
      else await queryClient.invalidateQueries({ queryKey: accountQuery.queryKey })
      await navigate({ href: sameSite(res.returnTo), replace: true })
    },
  })
  useEffect(() => {
    if (started.current) return
    started.current = true
    finish.mutate()
  }, [finish])
  const error = finish.error
  return (
    <div className="grid min-h-dvh place-items-center p-6">
      <Card className="w-full max-w-sm">
        <CardHeader>
          <CardTitle>
            <h1 className="font-heading text-xl font-semibold">Single sign-on</h1>
          </CardTitle>
        </CardHeader>
        <CardContent className="space-y-4 text-sm">
          {error ? (
            <>
              <Alert variant="destructive" role="alert">
                <AlertDescription>
                  {error instanceof ApiError ? error.message : 'Signing in with SSO did not work.'}
                </AlertDescription>
              </Alert>
              <p>
                <Link to="/" className="underline underline-offset-4">
                  Back to the start
                </Link>
              </p>
            </>
          ) : (
            <p role="status">Signing you in…</p>
          )}
        </CardContent>
      </Card>
    </div>
  )
}
