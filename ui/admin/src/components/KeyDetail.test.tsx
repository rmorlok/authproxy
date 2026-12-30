// @vitest-environment jsdom
import * as React from 'react';
import {afterEach, beforeEach, describe, expect, it, vi} from 'vitest';
import {cleanup, fireEvent, render, screen, waitFor, within} from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import {MemoryRouter} from 'react-router-dom';
import KeyDetail from './KeyDetail';
import {KeyState, keys} from '@authproxy/api';

// The history section has its own tests.
vi.mock('./ResourceHistory', () => ({default: () => null}));

vi.mock('@authproxy/api', () => {
  const apiKeys = {
    delete: vi.fn(),
    deleteAnnotation: vi.fn(),
    get: vi.fn(),
    putAnnotation: vi.fn(),
    update: vi.fn(),
  };

  return {
    API_VERSION: 'authproxy.net/v1alpha1',
    KEY_KIND: 'Key',
    KeyState: {
      ACTIVE: 'active',
      DISABLED: 'disabled',
    },
    keys: apiKeys,
  };
});

const initialKey = {
  apiVersion: 'authproxy.net/v1alpha1' as const,
  kind: 'Key' as const,
  metadata: {
    id: 'key_test',
    name: 'primary-key',
    namespace: 'root.dev',
    labels: {environment: 'dev'},
    annotations: {owner: 'platform'},
    createdAt: '2026-06-20T00:00:00.000Z',
    updatedAt: '2026-06-20T00:00:00.000Z',
  },
  spec: {
    usage: 'data_encryption',
    materialType: 'external',
    desiredState: KeyState.ACTIVE,
    keyData: {
      awsKmsKeyId: 'alias/authproxy',
      awsRegion: 'us-east-1',
      awsCredentials: {type: 'implicit'},
    },
  },
  status: {state: KeyState.ACTIVE, keyDataConfigured: true},
};

function renderKeyDetail() {
  render(
    <MemoryRouter>
      <KeyDetail keyId="key_test" />
    </MemoryRouter>,
  );
}

describe('KeyDetail', () => {
  beforeEach(() => {
    vi.mocked(keys.get).mockResolvedValue({status: 200, data: initialKey} as any);
    vi.mocked(keys.update).mockResolvedValue({
      status: 200,
      data: {
        ...initialKey,
        metadata: {
          ...initialKey.metadata,
          labels: {...initialKey.metadata.labels, tier: 'internal'},
          annotations: {...initialKey.metadata.annotations, rotation: 'manual'},
        },
        spec: {...initialKey.spec, desiredState: KeyState.DISABLED},
        status: {...initialKey.status, state: KeyState.DISABLED},
      },
    } as any);
  });

  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it('edits key state, labels, and annotations', async () => {
    const user = userEvent.setup();
    renderKeyDetail();

    await screen.findByText('key_test');
    await user.click(screen.getByRole('button', {name: 'actions'}));
    await user.click(screen.getByRole('menuitem', {name: 'Edit...'}));

    const dialog = screen.getByRole('dialog', {name: 'Edit key'});
    await user.click(within(dialog).getByRole('combobox', {name: 'State'}));
    await user.click(screen.getByRole('option', {name: KeyState.DISABLED}));

    await user.click(within(dialog).getByRole('button', {name: 'Add label'}));
    await user.click(within(dialog).getByRole('button', {name: 'Add annotation'}));

    const keyInputs = within(dialog).getAllByLabelText('Key');
    const valueInputs = within(dialog).getAllByLabelText('Value');
    fireEvent.change(keyInputs[1], {target: {value: 'tier'}});
    fireEvent.change(valueInputs[1], {target: {value: 'internal'}});
    fireEvent.change(keyInputs[3], {target: {value: 'rotation'}});
    fireEvent.change(valueInputs[3], {target: {value: 'manual'}});

    await user.click(within(dialog).getByRole('button', {name: 'Save'}));

    await waitFor(() => {
      expect(keys.update).toHaveBeenCalledWith('key_test', {
        apiVersion: 'authproxy.net/v1alpha1',
        kind: 'Key',
        metadata: {
          labels: {environment: 'dev', tier: 'internal'},
          annotations: {owner: 'platform', rotation: 'manual'},
        },
        spec: {desiredState: KeyState.DISABLED},
      });
    });
    await waitFor(() => {
      expect(screen.queryByRole('dialog', {name: 'Edit key'})).toBeNull();
    });
    expect(screen.getByText('tier: internal')).toBeTruthy();
    expect(screen.getByText('rotation: manual')).toBeTruthy();
  });

  it('edits key provider configuration', async () => {
    const user = userEvent.setup();
    renderKeyDetail();

    await screen.findByText('key_test');
    await user.click(screen.getByRole('button', {name: 'actions'}));
    await user.click(screen.getByRole('menuitem', {name: 'Edit...'}));

    const dialog = screen.getByRole('dialog', {name: 'Edit key'});
    const keyIdInput = within(dialog).getByLabelText('AWS KMS Key ID');
    fireEvent.change(keyIdInput, {target: {value: 'alias/authproxy-v2'}});

    await user.click(within(dialog).getByRole('button', {name: 'Save'}));

    await waitFor(() => {
      expect(keys.update).toHaveBeenCalledWith('key_test', {
        apiVersion: 'authproxy.net/v1alpha1',
        kind: 'Key',
        metadata: {
          labels: {environment: 'dev'},
          annotations: {owner: 'platform'},
        },
        spec: {
          desiredState: KeyState.ACTIVE,
          keyData: {
            awsKmsKeyId: 'alias/authproxy-v2',
            awsRegion: 'us-east-1',
            awsCredentials: {type: 'implicit'},
          },
        },
      });
    });
  });

  it('locks system-managed labels and omits them from update payloads', async () => {
    const user = userEvent.setup();
    vi.mocked(keys.get).mockResolvedValueOnce({
      status: 200,
      data: {
        ...initialKey,
        metadata: {
          ...initialKey.metadata,
          labels: {...initialKey.metadata.labels, 'apxy/key/-/id': 'key_test'},
        },
      },
    } as any);

    renderKeyDetail();

    await screen.findByText('key_test');
    await user.click(screen.getByRole('button', {name: 'actions'}));
    await user.click(screen.getByRole('menuitem', {name: 'Edit...'}));

    const dialog = screen.getByRole('dialog', {name: 'Edit key'});
    const systemLabelKey = within(dialog).getByDisplayValue('apxy/key/-/id') as HTMLInputElement;
    const systemLabelValue = within(dialog).getByDisplayValue('key_test') as HTMLInputElement;
    expect(systemLabelKey.disabled).toBe(true);
    expect(systemLabelValue.disabled).toBe(true);

    await user.click(within(dialog).getByRole('button', {name: 'Save'}));

    await waitFor(() => {
      expect(keys.update).toHaveBeenCalledWith('key_test', {
        apiVersion: 'authproxy.net/v1alpha1',
        kind: 'Key',
        metadata: {
          labels: {environment: 'dev'},
          annotations: {owner: 'platform'},
        },
        spec: {desiredState: KeyState.ACTIVE},
      });
    });
  });
});
