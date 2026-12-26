import type { SendEvidence } from './common';

export type ApiError = {
  error: string;
  stackTrace?: string;
  /** Proxy-only metadata. Missing evidence is unknown, including older servers. */
  sendEvidence?: SendEvidence;
};

/**
 * Returns true when a paginated list request failed with HTTP 410 Gone,
 * indicating that the continuation token is stale (for example after a
 * permission, scope, or catalog change) and the caller should restart from
 * the first page.
 */
export function isStaleContinuationError(error: unknown): boolean {
  if (typeof error !== 'object' || error === null) {
    return false;
  }

  const response = (error as { response?: { status?: unknown } }).response;
  return response?.status === 410;
}
