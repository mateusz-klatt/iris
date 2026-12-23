/** The host an assistant's callback address leads to, in its ASCII form, or null if the browser cannot read the address. */
export function callbackHost(redirectURI: string): string | null {
  try {
    return new URL(redirectURI).host;
  } catch {
    return null;
  }
}
