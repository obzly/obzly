import type { Session } from './Session';
import type { SignalDetail } from './SignalDetail';

export interface SessionDetail {
  session: Session;
  /** At most the first 100 and the latest 200, oldest first. */
  signals: SignalDetail[];
  /** All the stored signals; older Sites omit it. */
  signalCount?: number;
}
