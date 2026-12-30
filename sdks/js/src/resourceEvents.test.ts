import { beforeEach, describe, expect, it, vi } from 'vitest';

const getMock = vi.hoisted(() => vi.fn());

vi.mock('./client', () => ({
  client: { get: getMock },
}));

import { listResourceEvents } from './resourceEvents';

describe('listResourceEvents', () => {
  beforeEach(() => getMock.mockReset());

  it('sends filters as repeated parameters and forwards request configuration', () => {
    const controller = new AbortController();
    const params = {
      before: 'latest',
      kind: ['Connection' as const, 'Key' as const],
      resourceId: ['cxn_1', 'key_1'],
      limit: 20,
    };
    listResourceEvents(params, { signal: controller.signal });

    // indexes: null is what makes axios repeat the name without brackets.
    expect(getMock).toHaveBeenCalledWith('/api/v1/resource-events', {
      signal: controller.signal,
      params,
      paramsSerializer: { indexes: null },
    });
  });
});
