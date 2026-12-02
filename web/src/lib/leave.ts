/** Leaves the UI for another site (the SSO identity provider). A module of its own so tests can stand in for it. */
export function leaveFor(url: string) {
  window.location.assign(url)
}
