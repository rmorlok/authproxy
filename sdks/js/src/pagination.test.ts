import {beforeEach, describe, expect, it, vi} from 'vitest';

const getMock = vi.hoisted(() => vi.fn());

vi.mock('./client', () => ({
  client: {get: getMock},
}));

import {listActors} from './actors';
import {listConnections} from './connections';
import {listConnectorGenerations, listConnectors} from './connectors';
import {isStaleContinuationError} from './error';
import {listKeys} from './keys';
import {listNamespaces} from './namespaces';
import {listRateLimits} from './rateLimits';
import {listRequestEvents} from './requestEvents';
import {listTasksByState} from './taskMonitoring';
import {listWorkflowInstances} from './workflowMonitoring';

describe('list pagination continue parameter', () => {
  beforeEach(() => {
    getMock.mockReset();
  });

  // Every paginated SDK list call should forward the opaque continuation token
  // under the canonical `continue` query parameter.
  it('sends continue across all paginated list helpers', () => {
    const token = 'opaque+token/=';

    listActors({continue: token});
    listConnections({continue: token});
    listConnectors({continue: token});
    listConnectorGenerations('cxr_test', {continue: token});
    listKeys({continue: token});
    listNamespaces({continue: token});
    listRateLimits({continue: token});
    listRequestEvents({continue: token});
    listTasksByState('default', 'pending', {continue: token});
    listWorkflowInstances({continue: token});

    expect(getMock).toHaveBeenNthCalledWith(1, '/api/v1/actors', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(2, '/api/v1/connections', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(3, '/api/v1/connectors', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(4, '/api/v1/connectors/cxr_test/generations', {
      params: {continue: token},
    });
    expect(getMock).toHaveBeenNthCalledWith(5, '/api/v1/keys', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(6, '/api/v1/namespaces', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(7, '/api/v1/rate-limits', {params: {continue: token}});
    expect(getMock).toHaveBeenNthCalledWith(8, '/api/v1/metrics/request-events', {
      params: {continue: token},
    });
    expect(getMock).toHaveBeenNthCalledWith(9, '/api/v1/task-monitoring/queues/default/tasks/pending', {
      params: {continue: token},
    });
    expect(getMock).toHaveBeenNthCalledWith(10, '/api/v1/workflow-monitoring/instances', {
      params: {continue: token},
    });
  });

  // Subsequent pages may override `limit` alongside `continue` without dropping either query parameter.
  it('supports per-request limit overrides alongside continue', () => {
    const token = 'opaque+token/=';

    listActors({continue: token, limit: 5});
    listConnections({continue: token, limit: 25});

    expect(getMock).toHaveBeenNthCalledWith(1, '/api/v1/actors', {
      params: {continue: token, limit: 5},
    });
    expect(getMock).toHaveBeenNthCalledWith(2, '/api/v1/connections', {
      params: {continue: token, limit: 25},
    });
  });

  // Only HTTP 410 Gone errors indicate a stale continuation token that should trigger a list restart.
  it('detects HTTP 410 stale continuation errors', () => {
    expect(isStaleContinuationError({response: {status: 410}})).toBe(true);
    expect(isStaleContinuationError({response: {status: 400}})).toBe(false);
    expect(isStaleContinuationError({response: {status: 500}})).toBe(false);
    expect(isStaleContinuationError(new Error('network error'))).toBe(false);
    expect(isStaleContinuationError(null)).toBe(false);
  });
});
