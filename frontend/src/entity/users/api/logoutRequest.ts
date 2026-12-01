// keepalive lets the revocation finish although every caller reloads the page right
// away; without it the browser may cancel it and the token stays valid.
export const logoutRequest = (token: string): RequestInit => ({
  method: 'POST',
  headers: { Authorization: token },
  keepalive: true,
  redirect: 'error',
});
