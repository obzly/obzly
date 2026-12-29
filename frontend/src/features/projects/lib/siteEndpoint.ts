import { IS_CONTROL_PLANE, getCurrentSiteId } from '../../../constants';

// On a control plane, telemetry must go to the Site's own public URL, never
// window.origin; remember what was used per Site instead.
const storageKey = () => `obzly_ingest_endpoint:site:${getCurrentSiteId()}`;

/** Where senders reach Obzly: this address, or on a control plane the one last used for the Site. */
export function readSiteEndpoint(): string {
  if (!IS_CONTROL_PLANE) return window.origin;
  try {
    return localStorage.getItem(storageKey()) ?? '';
  } catch {
    return '';
  }
}

export function rememberSiteEndpoint(address: string): void {
  if (!IS_CONTROL_PLANE) return;
  try {
    localStorage.setItem(storageKey(), address.trim());
  } catch {
    /* asked again next time */
  }
}
