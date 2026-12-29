// Error signals per service in a session's window, most first.
export interface ServiceImpact {
  serviceName: string;
  errorLogs: number;
  errorSpans: number;
  total: number;
}

export interface SessionImpact {
  sessionId: string;
  // The window counted: at most the last 24 h of the incident.
  windowStart: string;
  windowEnd: string;
  services: ServiceImpact[];
}
