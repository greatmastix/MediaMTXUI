import AxeBuilder from '@axe-core/playwright'
import type { Page } from '@playwright/test'

import {
  baseURL,
  expect,
  newPerson,
  sameOrigin,
  signIn,
  signInAs,
  signInPage,
  signOut,
  test,
} from './fixtures'

// Single sign-on against a real OpenID Connect provider: Dex on a network of its own (deploy/dev/dex.yaml), where
// "Log in with Alice" and "Log in with Mallory" are two identities. An admin sets it up on People; a person of the
// spec's own links on their Account page; from then on SSO is their only way in (the password is refused), an
// unlinked identity is refused, and an admin's unlink gives the password back. With automatic registration on, the
// unknown identity gets a streamer account of its own instead (removed again at the end). Serial: while SSO is on, the sign-in
// page has a button more, which the other specs do not expect. It switches SSO off again at the end.

const issuer = 'http://idp.mtxe2e.test:5556/dex'

async function axe(page: Page, what: string) {
  const { violations } = await new AxeBuilder({ page }).analyze()
  const serious = violations
    .filter((v) => v.impact === 'serious' || v.impact === 'critical')
    .map((v) => `${v.id}: ${v.help} (${v.nodes.map((n) => n.target.join(' ')).join(', ')})`)
  expect(serious, what).toEqual([])
}

async function ssoSettings(page: Page) {
  await page.goto('/people')
  const panel = page.getByTestId('sso-settings')
  if (!(await panel.evaluate((d) => (d as HTMLDetailsElement).open))) {
    await panel.locator('summary').click()
  }
  return panel.getByRole('form', { name: 'Single sign-on' })
}

/** At Dex: pick the identity; Dex sends the browser back to the UI's callback. */
async function atProvider(page: Page, who: 'Alice' | 'Mallory') {
  await page.waitForURL(/idp\.mtxe2e\.test/)
  await page.getByText(`Log in with ${who}`).click()
  await page.waitForURL((u) => u.origin === baseURL)
}

test('sign in with SSO: link, SSO only, an unknown identity refused, unlink, automatic registration', async ({
  page,
  playwright,
  browser,
}) => {
  const admin = await playwright.request.newContext({ baseURL })
  const adminCSRF = await signIn(admin)
  const me = await newPerson(
    admin,
    adminCSRF,
    'e2e-sso',
    'viewer',
    await playwright.request.newContext({ baseURL }),
  )

  // The admin sets it up: off until now, so the sign-in page had no SSO button.
  await signInPage(page, '/people')
  let form = await ssoSettings(page)
  await expect(form.getByTestId('sso-redirect')).toHaveText(`${baseURL}/sso/callback`)
  await form.getByLabel('Issuer URL').fill(issuer)
  await form.getByLabel('Client ID').fill('mtxui')
  await form.getByLabel('Button text (optional)').fill('Login with Dex')
  await form.getByLabel('Offer "Login with Dex"').check()
  await form.getByRole('button', { name: 'Save' }).click()
  await expect(form.getByRole('status')).toHaveText('Saved.')
  await expect(page.getByTestId('sso-settings')).toContainText('(on, 0 linked)')
  await axe(page, 'People with the SSO settings')

  // The person links their account: to Dex and back, signed in with SSO from now on.
  const ctx = await browser.newContext()
  const user = await ctx.newPage()
  await signInAs(user, 'e2e-sso', me.password, '/account')
  const section = user.getByRole('region', { name: 'Single sign-on' })
  await section.getByRole('button', { name: 'Link with SSO' }).click()
  await atProvider(user, 'Alice')
  await expect(user).toHaveURL(`${baseURL}/account`) // code and state are gone from the address bar
  await expect(user.getByTestId('sso-state')).toContainText('You sign in with SSO.')
  await axe(user, 'Account, linked')

  // The password no longer signs them in; SSO does.
  await signOut(user)
  await user.getByLabel('Username').fill('e2e-sso')
  await user.getByLabel('Password').fill(me.password)
  await user.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(user.getByRole('alert')).toContainText('This account signs in with SSO')
  await axe(user, 'sign-in with SSO on')
  await user.getByRole('button', { name: 'Login with Dex' }).click()
  await atProvider(user, 'Alice')
  await expect(user.getByTestId('signed-in-as')).toBeAttached()

  // An identity nobody linked is refused; SSO creates nobody.
  await signOut(user)
  await user.getByRole('button', { name: 'Login with Dex' }).click()
  await atProvider(user, 'Mallory')
  await expect(user.getByRole('alert')).toContainText('not linked to anyone here')
  await expect(user).toHaveURL(`${baseURL}/sso/callback`)

  // The admin sees who signs in with SSO and unlinks them: their password works again.
  await page.goto('/people')
  const row = page.getByTestId('person-e2e-sso')
  await expect(row.getByTestId('sso')).toHaveText('SSO')
  await row.getByRole('button', { name: 'Edit' }).click()
  const access = page.getByRole('group', { name: "e2e-sso's sign-in" })
  await expect(access).toContainText('signs in with SSO only')
  await access.getByRole('button', { name: 'Unlink SSO' }).click()
  await expect(access.getByRole('status')).toContainText('Unlinked')
  await signInAs(user, 'e2e-sso', me.password)
  await expect(user.getByTestId('signed-in-as')).toBeAttached()
  await ctx.close()

  // Automatic registration: the identity nobody linked now gets an account of its own on its first sign-in, with
  // the lowest role; it never takes over anyone's account.
  form = await ssoSettings(page)
  await form.getByLabel(/Create an account on someone's first sign-in/).check()
  await expect(form.getByLabel("New accounts' role")).toHaveValue('streamer')
  await axe(page, 'People with automatic registration')
  await form.getByRole('button', { name: 'Save' }).click()
  await expect(form.getByRole('status')).toHaveText('Saved.')
  const fresh = await browser.newContext()
  const newcomer = await fresh.newPage()
  await newcomer.goto('/login')
  await newcomer.getByRole('button', { name: 'Login with Dex' }).click()
  await atProvider(newcomer, 'Mallory')
  await expect(newcomer.getByTestId('signed-in-as')).toBeAttached()
  await fresh.close()
  const list = await admin.get('/api/v1/users')
  const created = (
    (await list.json()) as { id: number; username: string; role: string; sso?: string }[]
  ).filter((p) => p.sso === 'active')
  expect(created).toHaveLength(1)
  expect(created[0]?.role).toBe('streamer')
  expect(created[0]?.username).not.toBe('e2e-sso')
  const del = await admin.delete(`/api/v1/users/${String(created[0]?.id)}`, {
    headers: { ...sameOrigin, 'X-CSRF-Token': adminCSRF },
  })
  expect(del.status(), await del.text()).toBe(204)

  // Off again: the sign-in page is as before.
  form = await ssoSettings(page)
  await form.getByLabel(/Create an account on someone's first sign-in/).uncheck()
  await form.getByLabel('Offer "Login with Dex"').uncheck()
  await form.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByTestId('sso-settings')).toContainText('(off)')
  const anon = await browser.newContext()
  const login = await anon.newPage()
  await login.goto('/login')
  await expect(login.getByRole('button', { name: 'Sign in', exact: true })).toBeVisible()
  await expect(login.getByRole('button', { name: 'Login with Dex' })).toHaveCount(0)
  await anon.close()
})
